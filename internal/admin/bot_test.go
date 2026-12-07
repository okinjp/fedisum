package admin

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gitlab.com/okin-jp-group/fedisum/internal/misskey"
)

func TestTokens(t *testing.T) {
	e := testEnv(t)
	r, err := BuildTokens(context.Background(), e)
	if err != nil {
		t.Fatal(err)
	}
	render(t, r)
	if r.Pending != 1 || r.Retrying != 1 || r.Overdue != 0 || len(r.Hosts) != 1 || r.Hosts[0].MaxTries != 2 || r.Unhashed != 0 || r.GiveUpAt == nil {
		t.Errorf("tokens: %+v", r)
	}
}

// fakeMisskey answers /api/i for the token "good" and 401 otherwise, and
// counts the requests.
func fakeMisskey(t *testing.T) (*httptest.Server, *int) {
	n := new(int)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*n++
		if r.URL.Path != "/api/i" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer good" && !strings.Contains(readAll(r), `"good"`) {
			w.WriteHeader(http.StatusUnauthorized)
			w.Write([]byte(`{"error":{"code":"CREDENTIAL_REQUIRED","message":"Credential required."}}`))
			return
		}
		w.Write([]byte(`{"id":"b1","username":"sumbot"}`))
	}))
	t.Cleanup(srv.Close)
	return srv, n
}

func readAll(r *http.Request) string {
	var b strings.Builder
	buf := make([]byte, 512)
	for {
		k, err := r.Body.Read(buf)
		b.Write(buf[:k])
		if err != nil {
			return b.String()
		}
	}
}

func TestBot(t *testing.T) {
	e := testEnv(t)
	ctx := context.Background()
	srv, calls := fakeMisskey(t)
	e.Cfg.Bot.Host = strings.TrimPrefix(srv.URL, "http://")
	e.Cfg.AllowPrivateHosts = true // the fake server is on 127.0.0.1
	e.NewBotClient = func(host, token string, allowPrivate bool) *misskey.Client {
		c := misskey.NewAllowPrivate(host, token, allowPrivate)
		c.Scheme = "http"
		return c
	}

	// offline: nothing is sent
	b, err := BuildBot(ctx, e, 24*3600e9, false)
	if err != nil {
		t.Fatal(err)
	}
	render(t, b)
	if *calls != 0 || b.Online != nil {
		t.Fatalf("offline bot talked to the server: %d", *calls)
	}
	if b.InProgress != 1 || b.DM["sent"] != 1 || b.DM["unresolved"] != 1 || b.AtCap != 1 || b.Passive != 1 || b.LastOK == nil || b.LastErrKnd != "rate_limit" {
		t.Errorf("bot: %+v", b)
	}

	e.Cfg.Bot.Token = "good"
	b, _ = BuildBot(ctx, e, 24*3600e9, true)
	render(t, b)
	if *calls != 1 || b.Online == nil || !b.Online.OK || !strings.Contains(b.Online.Detail, "@sumbot@") {
		t.Errorf("online ok: %d %+v", *calls, b.Online)
	}
	e.Cfg.Bot.Token = "bad"
	b, _ = BuildBot(ctx, e, 24*3600e9, true)
	tb, jb := render(t, b)
	if b.Online.OK || b.Online.Kind != "auth" || strings.Contains(tb+jb, "bad") {
		t.Errorf("online refused: %+v", b.Online)
	}
	// without allow_private_hosts netguard refuses the loopback server
	e.Cfg.AllowPrivateHosts = false
	e.NewBotClient = nil
	before := *calls
	b, _ = BuildBot(ctx, e, 24*3600e9, true)
	if b.Online.OK || *calls != before || !strings.Contains(b.Online.Detail, "non-public") {
		t.Errorf("netguard bypassed: %+v", b.Online)
	}
	e.Cfg.Bot = nil
	if b, _ = BuildBot(ctx, e, 24*3600e9, true); b.Enabled {
		t.Error("bot off")
	}
}
