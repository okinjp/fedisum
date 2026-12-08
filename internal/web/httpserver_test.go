package web

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"testing"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/signin"
)

func TestNewHTTPServerLimits(t *testing.T) {
	hs := NewHTTPServer(":0", http.NotFoundHandler())
	if hs.ReadHeaderTimeout != 10*time.Second || hs.ReadTimeout != 30*time.Second || hs.WriteTimeout != 60*time.Second ||
		hs.IdleTimeout != 60*time.Second || hs.MaxHeaderBytes != 64<<10 {
		t.Errorf("limits: %+v", hs)
	}
}

// serveScaled runs NewHTTPServer's server with its timeouts scaled down
// (the shape is the same; only the durations shrink so the test is quick).
func serveScaled(t *testing.T, h http.Handler, scale func(*http.Server)) string {
	t.Helper()
	hs := NewHTTPServer("", h)
	scale(hs)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go hs.Serve(ln)
	t.Cleanup(func() { hs.Close() })
	return ln.Addr().String()
}

// closedByServer reports whether the server has closed c (read gives EOF
// or a reset rather than a timeout).
func closedByServer(c net.Conn) bool {
	c.SetReadDeadline(time.Now().Add(20 * time.Millisecond))
	_, err := c.Read(make([]byte, 512))
	var ne net.Error
	return err != nil && !(errors.As(err, &ne) && ne.Timeout())
}

// Regression (leak audit 2026-12-08): a silent keep-alive connection and a
// body trickled a byte at a time used to be held for ever; with the
// server's IdleTimeout and ReadTimeout both are closed.
func TestHTTPServerClosesIdleAndSlowBody(t *testing.T) {
	e := newWebEnv(t, nil)
	addr := serveScaled(t, e.h, func(hs *http.Server) {
		hs.IdleTimeout = 100 * time.Millisecond
		hs.ReadTimeout = 200 * time.Millisecond
		hs.ReadHeaderTimeout = 100 * time.Millisecond
	})
	const n = 20
	var conns []net.Conn
	for i := 0; i < n; i++ {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		fmt.Fprintf(c, "GET /healthz HTTP/1.1\r\nHost: x\r\n\r\n")
		res, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, res.Body)
		res.Body.Close()
		conns = append(conns, c) // now idle
	}
	for i := 0; i < n; i++ {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		fmt.Fprintf(c, "POST /login HTTP/1.1\r\nHost: x\r\nContent-Type: application/x-www-form-urlencoded\r\nContent-Length: 1000\r\n\r\nh")
		conns = append(conns, c) // body never completes
	}
	deadline := time.Now().Add(5 * time.Second)
	for i, c := range conns {
		for !closedByServer(c) {
			if time.Now().After(deadline) {
				t.Fatalf("connection %d (idle: %v) is still open after the idle / read timeouts", i, i < n)
			}
			if i >= n {
				c.Write([]byte("o")) // the slow sender keeps trickling
			}
		}
	}
}

// POST /login reads its body first and then probes the user's server
// (up to loginTimeout); it moves its write deadline so the probe is not
// cut by the server's WriteTimeout. Scaled: WriteTimeout 100 ms, probe
// 300 ms.
func TestLoginOutlivesWriteTimeout(t *testing.T) {
	e := newWebEnv(t, nil)
	e.s.Detect = func(ctx context.Context, host string) (*signin.Result, error) {
		select {
		case <-time.After(300 * time.Millisecond):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return &signin.Result{Host: host, API: "misskey", Method: signin.MethodMiAuth}, nil
	}
	addr := serveScaled(t, e.h, func(hs *http.Server) { hs.WriteTimeout = 100 * time.Millisecond })
	cl := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := cl.PostForm("http://"+addr+"/login", url.Values{"host": {"misskey.example"}})
	if err != nil {
		t.Fatalf("login cut by WriteTimeout: %v", err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusSeeOther {
		t.Errorf("status %d", res.StatusCode)
	}
}
