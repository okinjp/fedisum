package misskey

import (
	"context"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/netguard"
)

// Regression (leak audit 2026-12-08): every Client used to build its own
// Transport. Clients now use netguard's shared one, and a client per call
// (as the pipeline's steps, revocations and the web callbacks make them)
// does not grow the goroutine count.
func TestClientsShareTransport(t *testing.T) {
	if NewAllowPrivate("a.example", "", false).HTTP.Transport != netguard.Transport(false) ||
		New("b.example", "").HTTP.Transport != netguard.Transport(false) ||
		NewAllowPrivate("a.example", "", true).HTTP.Transport != netguard.Transport(true) {
		t.Fatal("clients do not use netguard's shared transport")
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"u1","username":"a"}`))
	}))
	defer ts.Close()
	host := strings.TrimPrefix(ts.URL, "http://")
	me := func() {
		c := NewAllowPrivate(host, "tok", true)
		c.Scheme = "http"
		if _, err := c.Me(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	me()
	g0 := settled()
	for i := 0; i < 200; i++ {
		me()
	}
	if g1 := settled(); g1-g0 > 10 {
		t.Errorf("200 calls, a new client each: goroutines %d -> %d", g0, g1)
	}
}

func settled() int {
	n := runtime.NumGoroutine()
	for i := 0; i < 50; i++ {
		time.Sleep(2 * time.Millisecond)
		m := runtime.NumGoroutine()
		if m == n {
			return n
		}
		n = m
	}
	return n
}
