package mkreader

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/misskey"
)

func TestHomePage(t *testing.T) {
	now := time.Now()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var notes []map[string]any
		for i := 0; i < PageSize; i++ {
			n := map[string]any{"id": fmt.Sprintf("n%03d", 999-i), "createdAt": now.Add(-time.Duration(i) * time.Minute).Format(time.RFC3339Nano),
				"userId": "u1", "user": map[string]any{"id": "u1", "username": "a"}, "visibility": "public", "reactions": map[string]int{}}
			if i == 1 { // a pure renote of a note without id: unusable, but still part of the page
				n["renote"] = map[string]any{"createdAt": now.Format(time.RFC3339Nano), "user": map[string]any{"id": "u2", "username": "b"}}
			} else {
				n["text"] = "hi"
			}
			notes = append(notes, n)
		}
		json.NewEncoder(w).Encode(notes)
	}))
	defer srv.Close()
	c := misskey.New(strings.TrimPrefix(srv.URL, "http://"), "tok")
	c.Scheme = "http"
	p, err := New(c).Timeline(context.Background(), "htl", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Items) != PageSize || p.Last || p.Next != "n900" {
		t.Fatalf("items=%d last=%v next=%q", len(p.Items), p.Last, p.Next)
	}
	if p.Items[0].Note == nil || p.Items[1].Note != nil || p.Items[1].CreatedMs == 0 {
		t.Errorf("items: %+v %+v", p.Items[0], p.Items[1])
	}
}

func TestLastPage(t *testing.T) {
	full := make([]misskey.Note, PageSize)
	for i := range full {
		full[i].ID = fmt.Sprintf("n%03d", 500-i)
	}
	if !LastPage(full[:3], "") {
		t.Error("short page is last")
	}
	if LastPage(full, "") || LastPage(full, "n999") {
		t.Error("full page that moved is not last")
	}
	if !LastPage(full, "n100") {
		t.Error("page that did not move past the cursor is last")
	}
}
