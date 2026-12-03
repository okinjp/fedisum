package mute

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gitlab.com/okin-jp-group/fedisum/internal/misskey"
)

func TestFetchAndHides(t *testing.T) {
	calls := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		calls[r.URL.Path]++
		enc := json.NewEncoder(w)
		switch r.URL.Path {
		case "/api/i":
			enc.Encode(map[string]any{"id": "me",
				"mutedWords":     []any{[]any{"ネタバレ"}, []any{"選挙", "速報"}, "/^spoiler/i", []any{""}},
				"hardMutedWords": []any{"/(?:bad|worse)word/", "/(?<=x)y/"}, // the second is not RE2: ignored
				"mutedInstances": []any{"Spam.Example"}})
		case "/api/mute/list":
			if body["untilId"] == nil { // full first page → a second page is read
				var page []any
				for i := 0; i < 100; i++ {
					page = append(page, map[string]any{"id": "m" + string(rune('a'+i%26)) + strings.Repeat("z", i), "mutee": map[string]any{"id": "x", "username": "filler", "host": "f.example"}})
				}
				page[0] = map[string]any{"id": "m0", "mutee": map[string]any{"id": "u1", "username": "Loud", "host": nil}}
				enc.Encode(page)
				return
			}
			enc.Encode([]any{map[string]any{"id": "m2", "mutee": map[string]any{"id": "u2", "username": "far", "host": "remote.example"}}})
		case "/api/blocking/list":
			enc.Encode([]any{map[string]any{"id": "b1", "blockee": map[string]any{"id": "u3", "username": "troll", "host": "bot.example"}}})
		case "/api/renote-mute/list":
			enc.Encode([]any{map[string]any{"id": "r1", "mutee": map[string]any{"id": "u4", "username": "Booster", "host": nil}}})
		case "/api/channels/mute/list":
			enc.Encode([]any{map[string]any{"id": "ch9", "name": "noisy"}})
		}
	}))
	defer srv.Close()
	c := misskey.New(strings.TrimPrefix(srv.URL, "http://"), "tok")
	c.Scheme = "http"
	f, err := Fetch(context.Background(), c, "home.example")
	if err != nil {
		t.Fatal(err)
	}
	if calls["/api/mute/list"] != 2 {
		t.Errorf("mute/list pages: %d", calls["/api/mute/list"])
	}
	// round-trip through storage
	f, err = Parse(f.JSON())
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		acct, text string
		hide       bool
	}{
		{"loud@home.example", "hello", true},        // muted local user of the viewer's server
		{"far@remote.example", "hello", true},       // muted remote user
		{"troll@bot.example", "hello", true},        // blocked
		{"anyone@spam.example", "hello", true},      // muted instance (case-folded)
		{"ok@bot.example", "映画のネタバレあり", true},       // single keyword
		{"ok@bot.example", "選挙の速報です", true},         // AND keywords
		{"ok@bot.example", "選挙に行った", false},         // only one of the AND keywords
		{"ok@bot.example", "SPOILER: ending", true}, // regex with i flag
		{"ok@bot.example", "a badword here", true},  // hard-muted regex
		{"ok@bot.example", "nothing to see", false}, //
		{"loud@other.example", "hello", false},      // same name, other server
		{"ok@bot.example", "", false},               // empty text
	}
	for _, c := range cases {
		if got := f.Hides(c.acct, c.text); got != c.hide {
			t.Errorf("Hides(%q,%q)=%v want %v", c.acct, c.text, got, c.hide)
		}
	}
	if len(f.RenoteMuted) != 1 || f.RenoteMuted[0] != "booster@home.example" || len(f.Channels) != 1 || f.NoChannels {
		t.Errorf("renote/channel mutes: %+v", f)
	}
	notes := []struct {
		n    Note
		hide bool
	}{
		{Note{Acct: "ok@bot.example", Text: "x", OnlyRenote: true, RenotedBy: []string{"booster@home.example"}}, true},                      // renote-muted renoter
		{Note{Acct: "ok@bot.example", Text: "x", OnlyRenote: true, RenotedBy: []string{"booster@home.example", "fine@bot.example"}}, false}, // someone else renoted it too
		{Note{Acct: "ok@bot.example", Text: "x", OnlyRenote: false, RenotedBy: []string{"booster@home.example"}}, false},                    // also posted directly
		{Note{Acct: "ok@bot.example", Text: "x", OnlyRenote: true, RenotedBy: []string{"loud@home.example", "booster@home.example"}}, true}, // muted user + renote-muted user
		{Note{Acct: "booster@home.example", Text: "x"}, false},                                                                              // renote mute does not hide their own posts
		{Note{Acct: "ok@bot.example", Text: "x", Channel: "ch9"}, true},                                                                     // muted channel
		{Note{Acct: "ok@bot.example", Text: "x", Channel: "ch1"}, false},                                                                    //
		{Note{Acct: "loud@home.example", Text: "x"}, true},                                                                                  // plain Hides still applies
	}
	for i, c := range notes {
		if got := f.HidesNote(c.n); got != c.hide {
			t.Errorf("HidesNote #%d %+v = %v", i, c.n, got)
		}
	}
	if Canon("@Alice", "Bot.Example") != "alice@bot.example" || Canon("@a@B.example", "x") != "a@b.example" {
		t.Error("Canon")
	}
}

// A token registered before read:channels was requested cannot list channel
// mutes: the other filters still work, and the gap is recorded.
func TestFetchWithoutChannelPermission(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		enc := json.NewEncoder(w)
		switch r.URL.Path {
		case "/api/i":
			enc.Encode(map[string]any{"id": "me"})
		case "/api/channels/mute/list":
			w.WriteHeader(403)
			enc.Encode(map[string]any{"error": map[string]any{"code": "PERMISSION_DENIED"}})
		default:
			enc.Encode([]any{})
		}
	}))
	defer srv.Close()
	c := misskey.New(strings.TrimPrefix(srv.URL, "http://"), "tok")
	c.Scheme = "http"
	f, err := Fetch(context.Background(), c, "home.example")
	if err != nil || !f.NoChannels || len(f.Channels) != 0 {
		t.Fatalf("%v %+v", err, f)
	}
}
