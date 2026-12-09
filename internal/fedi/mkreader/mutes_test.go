package mkreader

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/fedi"
	"gitlab.com/okin-jp-group/fedisum/internal/misskey"
)

// Mute-list pages are paced by the injected wait (none before the
// first page), and a list past mutePages comes back as read so far
// with fedi.ErrMutesTruncated.
func TestMutesPacingAndTruncation(t *testing.T) {
	pages := 0
	total := 0 // mutes on the server
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			UntilID string `json:"untilId"`
			Limit   int    `json:"limit"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		pages++
		start := 0
		if body.UntilID != "" {
			fmt.Sscanf(body.UntilID, "m%06d", &start)
			start = 999999 - start + 1
		}
		out := []map[string]any{}
		for i := start; i < total && len(out) < body.Limit; i++ {
			out = append(out, map[string]any{"id": fmt.Sprintf("m%06d", 999999-i), "muteeId": fmt.Sprint(i),
				"mutee": map[string]any{"id": fmt.Sprint(i), "username": fmt.Sprintf("u%d", i), "host": "x.example"}})
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	defer srv.Close()
	c := misskey.New(strings.TrimPrefix(srv.URL, "http://"), "tok")
	c.Scheme = "http"
	var waits []time.Duration
	rd := New(c)
	rd.MutePacing = fedi.MutePacing{Sleep: func(_ context.Context, d time.Duration) error { waits = append(waits, d); return nil }}

	total = 250 // three pages
	keys, err := rd.Mutes(context.Background())
	if err != nil || len(keys) != 250 || pages != 3 {
		t.Fatalf("keys %d pages %d err %v", len(keys), pages, err)
	}
	if len(waits) != 2 || waits[0] != fedi.DefaultMutePageDelay {
		t.Errorf("waits %v, want 2 × the default", waits)
	}

	pages, waits, total = 0, nil, mutePages*PageSize+5 // longer than the pages read
	keys, err = rd.Mutes(context.Background())
	if !errors.Is(err, fedi.ErrMutesTruncated) || len(keys) != mutePages*PageSize || pages != mutePages || len(waits) != mutePages-1 {
		t.Errorf("truncated: keys %d pages %d waits %d err %v", len(keys), pages, len(waits), err)
	}

	// a cancelled wait stops the paging
	pages, total = 0, 250
	rd.MutePacing = fedi.MutePacing{Sleep: func(ctx context.Context, _ time.Duration) error { return context.Canceled }}
	if _, err := rd.Mutes(context.Background()); !errors.Is(err, context.Canceled) || pages != 1 {
		t.Errorf("cancelled wait: pages %d err %v", pages, err)
	}
}
