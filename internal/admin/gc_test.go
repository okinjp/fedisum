package admin

import (
	"context"
	"testing"
)

func TestGC(t *testing.T) {
	e := testEnv(t)
	g, err := BuildGC(context.Background(), e)
	if err != nil {
		t.Fatal(err)
	}
	render(t, g)
	rows := map[string]int{}
	for _, it := range g.Items {
		rows[it.Table+" "+it.Action] += it.Rows
	}
	// r-old (failed 40 days ago) goes; nothing else is due
	if rows["runs delete"] != 1 || rows["runs cancel"] != 0 || rows["runs update"] != 0 || g.Total != 1 || g.LastCleanup == nil {
		t.Errorf("plan: %+v", g.Items)
	}
}
