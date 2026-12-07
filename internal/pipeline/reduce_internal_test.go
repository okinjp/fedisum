package pipeline

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"gitlab.com/okin-jp-group/fedisum/internal/norm"
)

// Many small topics packed to the reduce head budget: the estimate of the
// built input (indexed wrappers included) plus promptOverhead must fit
// the budget, or no provider may take the request. Counting the bare
// topic JSON undercounted the wrappers and overflowed by a few dozen
// tokens on large runs (2026-12-07, ErrNoProvider on every retry).
func TestFitReduceTopicsManySmall(t *testing.T) {
	var topics []mapTopic
	for i := 0; i < 200; i++ {
		topics = append(topics, mapTopic{
			Title:   fmt.Sprintf("話題タイトル%d", i),
			Summary: strings.Repeat("これは要約の文章です。投稿の内容をまとめた説明がここに入ります。", 2),
			NoteIDs: noteRefs{"a1b2c3d4e5f6g7h8", "i9j0k1l2m3n4o5p6", "q7r8s9t0u1v2w3x4"},
			Weight:  5,
		})
	}
	// The old packing (bare topic JSON against budget-promptOverhead)
	// really does overflow on this input, so the test can tell.
	used, oldKept := 0, 0
	for _, tp := range topics {
		j, _ := json.Marshal(tp)
		tk := norm.EstimateTokens(string(j))
		if used+tk > 12000-promptOverhead {
			break
		}
		used += tk
		oldKept++
	}
	kept, input := fitReduceTopics(topics, 12000)
	if est := norm.EstimateTokens(string(input)) + promptOverhead; est > 12000 {
		t.Errorf("packed estimate %d over head budget 12000 (kept %d topics)", est, len(kept))
	}
	if len(kept) < oldKept-2 || len(kept) > oldKept {
		t.Errorf("kept %d topics, old packing kept %d: want nearly as many, never more", len(kept), oldKept)
	}
	if !strings.Contains(string(input), `"i":0`) {
		t.Errorf("input lacks indexed topics: %.80s", input)
	}
}

func TestFitReduceTopicsNothingFits(t *testing.T) {
	big := []mapTopic{{Title: "t", Summary: strings.Repeat("長", 20000), NoteIDs: noteRefs{"a"}, Weight: 1}}
	if kept, _ := fitReduceTopics(big, 12000); len(kept) != 0 {
		t.Errorf("one topic over budget: kept %d, want 0 (caller falls back)", len(kept))
	}
	small := []mapTopic{{Title: "t", Summary: "s", NoteIDs: noteRefs{"a"}, Weight: 1}}
	if kept, _ := fitReduceTopics(small, 0); len(kept) != 0 {
		t.Errorf("head budget 0 (no provider / no local): kept %d, want 0", len(kept))
	}
	if kept, input := fitReduceTopics(small, 12000); len(kept) != 1 || len(input) == 0 {
		t.Errorf("small topic in a large budget: kept %d, input %d bytes", len(kept), len(input))
	}
}
