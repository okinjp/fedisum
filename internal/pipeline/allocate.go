package pipeline

import (
	"sort"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/norm"
)

// Allocation and time-bucket thinning (docs/LTL_DESIGN.md §2,
// docs/COMMON_COMPONENTS_DESIGN.md C7/C8).
//
// A multi-source run fetches up to max_notes per source and
// summarizes up to max_notes × sources conversation units in total
// (a conversation is its head note after MergeThreads; replies
// merged into it do not count again). Each source is guaranteed
// min(1000, max_notes) units so a dense timeline cannot push a
// quiet one out; the rest of the cap is shared.
//
// With the fetch caps as they are, included units can only pass
// the total cap when max_notes was lowered mid-run or a run was
// imported, so allocation is a guard that normally keeps
// everything. It is written (and tested) as the component group
// runs will also use, where deeper fetching may make it bite.
//
// When it does bite, selection is by time buckets, not newest
// first: the period is split into buckets (one per hour, at least
// 6, at most 48), each bucket keeps an even share, surplus from
// quiet buckets moves to busy ones, and inside a bucket notes are
// picked at an even stride. A summary then covers the whole
// period thinly instead of only its newest part. The guarantee
// share is thinned per source; the shared remainder is thinned
// over the merged pool. A conversation is placed by its latest
// reply's time (ThreadLastMs).

// sourceAlloc is one source's allocation terms.
type sourceAlloc struct {
	Key       string
	Guarantee int // conversation units guaranteed to this source
}

// allocInput is allocate's input: the included conversation heads.
type allocInput struct {
	Notes    []norm.NormNote
	Sources  []sourceAlloc
	TotalCap int // conversation units, max_notes × sources
	SinceMs  int64
	UntilMs  int64
}

// allocResult is allocate's outcome, by note Ref (source_key +
// note_id: ids collide across servers).
type allocResult struct {
	Kept    map[string]bool
	Dropped int // included units dropped (allocated_out)
	Thinned int // of those, dropped by time-bucket thinning
}

// allocate selects up to TotalCap of the included notes. Under the
// cap everything is kept and nothing is thinned.
func allocate(in allocInput) allocResult {
	res := allocResult{Kept: map[string]bool{}}
	if in.TotalCap <= 0 || len(in.Notes) <= in.TotalCap {
		for _, n := range in.Notes {
			res.Kept[n.Ref()] = true
		}
		return res
	}
	byID := map[string]norm.NormNote{}
	for _, n := range in.Notes {
		byID[n.Ref()] = n
	}
	// Guarantee shares, thinned per source. A note seen through
	// several sources counts toward each one's guarantee but is
	// kept once, so the shared remainder grows by the overlap.
	for _, src := range in.Sources {
		if src.Guarantee <= 0 {
			continue
		}
		var cand []norm.NormNote
		for _, n := range in.Notes {
			for _, k := range n.Sources {
				if k == src.Key {
					cand = append(cand, n)
					break
				}
			}
		}
		for _, n := range thin(cand, src.Guarantee, in.SinceMs, in.UntilMs) {
			res.Kept[n.Ref()] = true
		}
	}
	// Shared remainder over what is left. When the guarantees
	// alone pass the cap (more sources than the cap allows), the
	// kept set is thinned as a whole instead.
	if len(res.Kept) > in.TotalCap {
		var cand []norm.NormNote
		for id := range res.Kept {
			cand = append(cand, byID[id])
		}
		res.Kept = map[string]bool{}
		for _, n := range thin(cand, in.TotalCap, in.SinceMs, in.UntilMs) {
			res.Kept[n.Ref()] = true
		}
	} else if left := in.TotalCap - len(res.Kept); left > 0 {
		var pool []norm.NormNote
		for _, n := range in.Notes {
			if !res.Kept[n.Ref()] {
				pool = append(pool, n)
			}
		}
		for _, n := range thin(pool, left, in.SinceMs, in.UntilMs) {
			res.Kept[n.Ref()] = true
		}
	}
	res.Dropped = len(in.Notes) - len(res.Kept)
	res.Thinned = res.Dropped // every drop here is a thinning drop
	return res
}

// allocTime is the time a conversation is placed by.
func allocTime(n norm.NormNote) int64 {
	if n.ThreadLastMs > 0 {
		return n.ThreadLastMs
	}
	return n.CreatedMs
}

// bucketCount is the number of time buckets for a period: one per
// hour, at least 6, at most 48.
func bucketCount(sinceMs, untilMs int64) int {
	h := int((untilMs - sinceMs + int64(time.Hour/time.Millisecond) - 1) / int64(time.Hour/time.Millisecond))
	if h < 6 {
		return 6
	}
	if h > 48 {
		return 48
	}
	return h
}

// thin picks up to cap notes spread over [sinceMs, untilMs) by
// time buckets. Under the cap it returns the notes as they are.
func thin(notes []norm.NormNote, cap int, sinceMs, untilMs int64) []norm.NormNote {
	if cap <= 0 {
		return nil
	}
	if len(notes) <= cap {
		return notes
	}
	if untilMs <= sinceMs {
		untilMs = sinceMs + 1
	}
	nb := bucketCount(sinceMs, untilMs)
	buckets := make([][]norm.NormNote, nb)
	width := float64(untilMs-sinceMs) / float64(nb)
	for _, n := range notes {
		i := int(float64(allocTime(n)-sinceMs) / width)
		if i < 0 {
			i = 0
		}
		if i >= nb {
			i = nb - 1
		}
		buckets[i] = append(buckets[i], n)
	}
	// Water-filling: every bucket keeps up to a common level;
	// quiet buckets' surplus moves to busy ones. The level is the
	// largest whose total fits, then the remaining slots go one
	// each to the buckets with the most left over (earliest first
	// on a tie), so the cap is used in full.
	counts := make([]int, nb)
	for i, b := range buckets {
		counts[i] = len(b)
	}
	level := 0
	for {
		total := 0
		for _, c := range counts {
			total += min(c, level+1)
		}
		if total > cap {
			break
		}
		level++
	}
	keep := make([]int, nb)
	used := 0
	for i, c := range counts {
		keep[i] = min(c, level)
		used += keep[i]
	}
	order := make([]int, nb)
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool {
		return counts[order[a]]-keep[order[a]] > counts[order[b]]-keep[order[b]]
	})
	for _, i := range order {
		if used >= cap {
			break
		}
		if keep[i] < counts[i] {
			keep[i]++
			used++
		}
	}
	var out []norm.NormNote
	for i, b := range buckets {
		out = append(out, stridePick(b, keep[i])...)
	}
	return out
}

// stridePick picks k of the notes at an even stride over time
// order (the middle of each stride), deterministically.
func stridePick(notes []norm.NormNote, k int) []norm.NormNote {
	if k <= 0 {
		return nil
	}
	if len(notes) <= k {
		return notes
	}
	sorted := append([]norm.NormNote{}, notes...)
	sort.SliceStable(sorted, func(i, j int) bool {
		if allocTime(sorted[i]) != allocTime(sorted[j]) {
			return allocTime(sorted[i]) < allocTime(sorted[j])
		}
		return sorted[i].Ref() < sorted[j].Ref()
	})
	out := make([]norm.NormNote, 0, k)
	for i := 0; i < k; i++ {
		out = append(out, sorted[(2*i+1)*len(sorted)/(2*k)])
	}
	return out
}
