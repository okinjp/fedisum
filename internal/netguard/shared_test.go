package netguard

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"testing"
	"time"
)

// Clients share one transport per allowPrivate setting and keep the
// guard, the timeout and the refusal to follow redirects.
func TestHTTPClientSharesTransport(t *testing.T) {
	a, b := HTTPClient(time.Second, false), HTTPClient(2*time.Second, false)
	p := HTTPClient(time.Second, true)
	if a.Transport != b.Transport || a.Transport != Transport(false) {
		t.Error("guarded clients do not share one transport")
	}
	if p.Transport != Transport(true) || p.Transport == a.Transport {
		t.Error("allowPrivate must have its own shared transport")
	}
	if a.Timeout != time.Second || b.Timeout != 2*time.Second {
		t.Errorf("timeouts %v %v", a.Timeout, b.Timeout)
	}
	tr := Transport(false)
	if tr.Proxy != nil || tr.MaxIdleConns != MaxIdleConns || tr.MaxIdleConnsPerHost != MaxIdleConnsPerHost || tr.IdleConnTimeout != 90*time.Second {
		t.Errorf("transport settings: %+v", tr)
	}
	// the guard is still on the shared guarded transport
	_, err := a.Get("http://127.0.0.1:9/")
	if !errors.Is(err, ErrNonPublic) {
		t.Errorf("guarded shared transport: err = %v, want ErrNonPublic", err)
	}
	// and redirects are not followed
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/elsewhere", http.StatusFound)
	}))
	defer ts.Close()
	res, err := p.Get(ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusFound {
		t.Errorf("redirect followed: %d", res.StatusCode)
	}
}

// goroutines waits for the goroutine count to settle and returns it.
func goroutines() int {
	n := runtime.NumGoroutine()
	for i := 0; i < 50; i++ {
		runtime.Gosched()
		time.Sleep(2 * time.Millisecond)
		m := runtime.NumGoroutine()
		if m == n {
			return n
		}
		n = m
	}
	return n
}

// Regression (leak audit 2026-12-08): a client per request used to bring
// its own transport, whose idle connection (and its two goroutines)
// stayed for the 90 s IdleConnTimeout: 200 requests, +600 goroutines.
// With the shared transport the count stays flat.
func TestNewClientPerRequestDoesNotGrowGoroutines(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) }))
	defer ts.Close()
	get := func() {
		res, err := HTTPClient(5*time.Second, true).Do(mustReq(t, ts.URL))
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, res.Body)
		res.Body.Close()
	}
	get() // warm: the one pooled connection and its goroutines
	g0 := goroutines()
	for i := 0; i < 200; i++ {
		get()
	}
	if g1 := goroutines(); g1-g0 > 10 {
		t.Errorf("200 requests with a new client each: goroutines %d -> %d", g0, g1)
	}
}

func mustReq(t *testing.T, u string) *http.Request {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, u, nil)
	if err != nil {
		t.Fatal(err)
	}
	return req
}
