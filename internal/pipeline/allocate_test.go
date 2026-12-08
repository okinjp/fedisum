package pipeline

import (
	"fmt"
	"testing"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/norm"
)

func allocNotes(prefix, source string, n int, start time.Time, step time.Duration) []norm.NormNote {
	out := make([]norm.NormNote, n)
	for i := range out {
		out[i] = norm.NormNote{ID: fmt.Sprintf("%s%04d", prefix, i),
			CreatedMs: start.Add(time.Duration(i) * step).UnixMilli(),
			Sources:   []string{source}}
	}
	return out
}

var allocBase = time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)

// Under the cap nothing is dropped or thinned.
func TestAllocateUnderCap(t *testing.T) {
	notes := allocNotes("a", "htl", 10, allocBase, time.Minute)
	res := allocate(allocInput{Notes: notes, Sources: []sourceAlloc{{Key: "htl", Guarantee: 5}},
		TotalCap: 10, SinceMs: allocBase.UnixMilli(), UntilMs: allocBase.Add(24 * time.Hour).UnixMilli()})
	if len(res.Kept) != 10 || res.Dropped != 0 || res.Thinned != 0 {
		t.Errorf("kept %d dropped %d thinned %d", len(res.Kept), res.Dropped, res.Thinned)
	}
}

// A dense source cannot push a quiet one below its guarantee, and
// the total cap is used in full.
func TestAllocateGuarantee(t *testing.T) {
	// home: 3000 notes in the last hour; local: 1000 over the day
	home := allocNotes("h", "htl", 3000, allocBase.Add(23*time.Hour), time.Second)
	local := allocNotes("l", "ltl", 1000, allocBase, 80*time.Second)
	res := allocate(allocInput{
		Notes:    append(home, local...),
		Sources:  []sourceAlloc{{Key: "htl", Guarantee: 500}, {Key: "ltl", Guarantee: 500}},
		TotalCap: 2000, SinceMs: allocBase.UnixMilli(), UntilMs: allocBase.Add(24 * time.Hour).UnixMilli(),
	})
	if len(res.Kept) != 2000 || res.Dropped != 2000 {
		t.Fatalf("kept %d dropped %d", len(res.Kept), res.Dropped)
	}
	keptLocal := 0
	for _, n := range local {
		if res.Kept[n.Ref()] {
			keptLocal++
		}
	}
	if keptLocal < 500 {
		t.Errorf("local kept %d, below its 500 guarantee", keptLocal)
	}
}

// A note seen through both sources counts toward both guarantees
// but is kept once; the overlap frees shared remainder.
func TestAllocateOverlap(t *testing.T) {
	var notes []norm.NormNote
	for i := 0; i < 100; i++ { // shared
		notes = append(notes, norm.NormNote{ID: fmt.Sprintf("s%03d", i),
			CreatedMs: allocBase.Add(time.Duration(i) * time.Minute).UnixMilli(),
			Sources:   []string{"htl", "ltl"}})
	}
	notes = append(notes, allocNotes("h", "htl", 100, allocBase, time.Minute)...)
	notes = append(notes, allocNotes("l", "ltl", 100, allocBase, time.Minute)...)
	res := allocate(allocInput{Notes: notes,
		Sources:  []sourceAlloc{{Key: "htl", Guarantee: 50}, {Key: "ltl", Guarantee: 50}},
		TotalCap: 150, SinceMs: allocBase.UnixMilli(), UntilMs: allocBase.Add(24 * time.Hour).UnixMilli()})
	if len(res.Kept) != 150 {
		t.Errorf("kept %d, want the full cap 150", len(res.Kept))
	}
}

// Thinning spreads over the whole period instead of keeping only
// the newest part, and a conversation is placed by its latest
// reply.
func TestThinSpread(t *testing.T) {
	notes := allocNotes("a", "htl", 2400, allocBase, 36*time.Second) // 100/hour for 24h
	kept := thin(notes, 240, allocBase.UnixMilli(), allocBase.Add(24*time.Hour).UnixMilli())
	if len(kept) != 240 {
		t.Fatalf("kept %d", len(kept))
	}
	perHour := map[int]int{}
	for _, n := range kept {
		perHour[int(time.UnixMilli(n.CreatedMs).Sub(allocBase)/time.Hour)]++
	}
	for h := 0; h < 24; h++ {
		if perHour[h] != 10 {
			t.Errorf("hour %d kept %d, want 10", h, perHour[h])
		}
	}
	// surplus from a quiet bucket moves to a busy one
	quiet := allocNotes("q", "htl", 6, allocBase, time.Minute)
	busy := allocNotes("b", "htl", 600, allocBase.Add(12*time.Hour), time.Second)
	kept = thin(append(quiet, busy...), 60, allocBase.UnixMilli(), allocBase.Add(24*time.Hour).UnixMilli())
	if len(kept) != 60 {
		t.Fatalf("kept %d, want 60 (cap used in full)", len(kept))
	}
	keptQuiet := 0
	for _, n := range kept {
		if n.ID[0] == 'q' {
			keptQuiet++
		}
	}
	if keptQuiet != 6 {
		t.Errorf("quiet bucket kept %d of 6", keptQuiet)
	}
	// bucket count bounds
	if bucketCount(0, int64(3*time.Hour/time.Millisecond)) != 6 ||
		bucketCount(0, int64(24*time.Hour/time.Millisecond)) != 24 ||
		bucketCount(0, int64(7*24*time.Hour/time.Millisecond)) != 48 {
		t.Error("bucket count bounds")
	}
	// a conversation whose head is old but whose latest reply is
	// new is placed in the new bucket
	old := norm.NormNote{ID: "conv", CreatedMs: allocBase.UnixMilli(),
		ThreadLastMs: allocBase.Add(23 * time.Hour).UnixMilli(), Sources: []string{"htl"}}
	if allocTime(old) != old.ThreadLastMs {
		t.Error("allocTime does not use ThreadLastMs")
	}
}
