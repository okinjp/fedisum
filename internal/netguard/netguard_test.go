package netguard

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestPublic(t *testing.T) {
	for ip, want := range map[string]bool{
		"8.8.8.8": true, "1.1.1.1": true, "203.0.114.1": true,
		"2606:4700:4700::1111": true,
		"127.0.0.1":            false, "10.0.0.1": false, "172.16.0.1": false,
		"192.168.1.1": false, "169.254.169.254": false, "100.64.0.1": false,
		"0.0.0.0": false, "192.0.2.1": false, "198.51.100.1": false,
		"203.0.113.1": false, "198.18.0.1": false, "224.0.0.1": false,
		"240.0.0.1": false, "::1": false, "::": false, "fe80::1": false,
		"fd00::1": false, "2001:db8::1": false, "64:ff9b::a9fe:a9fe": false,
		"::ffff:127.0.0.1": false, "::ffff:8.8.8.8": true,
	} {
		if got := Public(net.ParseIP(ip)); got != want {
			t.Errorf("Public(%s) = %v, want %v", ip, got, want)
		}
	}
	if Public(nil) {
		t.Error("Public(nil) = true")
	}
}

func TestDialerRefusesLoopback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("ok"))
	}))
	defer srv.Close()

	// Guarded: connecting to 127.0.0.1 is refused before any request.
	c := HTTPClient(5*time.Second, false)
	if _, err := c.Get(srv.URL); err == nil || !strings.Contains(err.Error(), "non-public") {
		t.Errorf("guarded GET loopback: err = %v, want non-public refusal", err)
	}
	// allowPrivate: the same request goes through.
	c = HTTPClient(5*time.Second, true)
	res, err := c.Get(srv.URL)
	if err != nil || res.StatusCode != 200 {
		t.Errorf("allowPrivate GET loopback: %v %v", res, err)
	}
	if res != nil {
		res.Body.Close()
	}
	// A name resolving to loopback is refused too (DNS rebinding shape).
	d := Dialer(false)
	if _, err := d.DialContext(context.Background(), "tcp", "localhost"+strings.TrimPrefix(srv.URL, "http://127.0.0.1")); err == nil {
		t.Error("guarded dial localhost: no error")
	}
}

func TestHTTPClientDoesNotFollowRedirects(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://example.com/", http.StatusFound)
	}))
	defer srv.Close()
	c := HTTPClient(5*time.Second, true)
	res, err := c.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusFound {
		t.Errorf("status = %d, want 302 unfollowed", res.StatusCode)
	}
}
