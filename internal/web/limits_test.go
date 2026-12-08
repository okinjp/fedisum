package web

import (
	"bytes"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// countingReader counts what the server read of a request body.
type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// Regression (leak audit 2026-12-08): a 100 MiB multipart POST /login was
// read whole (32 MiB in memory, the rest in temporary files). Now
// multipart is refused unread (415), and any form body is capped at
// 64 KiB (413).
func TestPostBodyLimits(t *testing.T) {
	e := newWebEnv(t, nil)
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	mw.WriteField("host", "a.example")
	fw, _ := mw.CreateFormFile("f", "f.bin")
	fw.Write(bytes.Repeat([]byte("z"), 8<<20))
	mw.Close()
	body := &countingReader{r: &buf}
	r := httptest.NewRequest("POST", "/login", body)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, r)
	if w.Code != http.StatusUnsupportedMediaType || body.n > 64<<10 {
		t.Errorf("multipart: status %d, %d bytes read", w.Code, body.n)
	}
	for _, path := range []string{"/login", "/theme", "/run", "/sessions/end"} {
		big := &countingReader{r: strings.NewReader("host=" + strings.Repeat("a", 8<<20))}
		r = httptest.NewRequest("POST", path, big)
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w = httptest.NewRecorder()
		e.h.ServeHTTP(w, r)
		if w.Code != http.StatusRequestEntityTooLarge || big.n > 128<<10 {
			t.Errorf("%s: 8 MiB form: status %d, %d bytes read", path, w.Code, big.n)
		}
	}
	// an ordinary form still works
	if rec := e.do("POST", "/login", url.Values{"host": {"misskey.example"}}, nil); rec.Code != http.StatusSeeOther {
		t.Errorf("login: %d", rec.Code)
	}
}

// POST /login is limited per client IP (loginPerMinute, then 429 with
// Retry-After); another IP is not affected. The IP is taken as the
// access log takes it (web.client_ip_header).
func TestLoginRateLimit(t *testing.T) {
	e := newWebEnv(t, nil)
	e.s.Cfg.Web.ClientIPHeader = "X-Forwarded-For"
	from := func(ip string) *httptest.ResponseRecorder {
		return e.do("POST", "/login", url.Values{"host": {"misskey.example"}}, map[string]string{"X-Forwarded-For": ip + ", 10.0.0.1"})
	}
	for i := 0; i < loginPerMinute; i++ {
		if rec := from("192.0.2.1"); rec.Code != http.StatusSeeOther {
			t.Fatalf("login %d: %d", i, rec.Code)
		}
	}
	rec := from("192.0.2.1")
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" || !strings.Contains(rec.Body.String(), "混み合っています") {
		t.Errorf("over the limit: %d %q", rec.Code, rec.Header().Get("Retry-After"))
	}
	if rec := from("192.0.2.2"); rec.Code != http.StatusSeeOther {
		t.Errorf("another IP: %d", rec.Code)
	}
}

// The rate limiter's own memory is bounded: at most bucketMaxKeys keys,
// idle ones dropped first. Time is injected.
func TestRateBucketBounded(t *testing.T) {
	b := newRateBucket(loginPerMinute)
	t0 := time.Unix(1_800_000_000, 0)
	for i := 0; i < bucketMaxKeys+500; i++ {
		b.allow(fmt.Sprintf("ip%d", i), t0.Add(time.Duration(i)*time.Millisecond))
	}
	if n := b.size(); n != bucketMaxKeys {
		t.Errorf("keys %d, want the cap %d", n, bucketMaxKeys)
	}
	if _, ok := b.keys["ip0"]; ok {
		t.Error("the longest idle key was kept at the cap")
	}
	// after bucketKeyTTL every old key is stale and goes at the next insert at the cap
	b.allow("late", t0.Add(bucketKeyTTL+time.Hour))
	if n := b.size(); n != 1 {
		t.Errorf("keys after the TTL: %d", n)
	}
}

// Sign-ins in progress are capped (store.MaxPendingSignins): at the cap
// POST /login answers 503 with the busy message instead of adding one.
func TestLoginPendingCap(t *testing.T) {
	e := newWebEnv(t, nil)
	tx, _ := e.st.DB.BeginTx(e.ctx, nil)
	for i := 0; i < store.MaxPendingSignins; i++ {
		if _, err := tx.Exec(`INSERT INTO miauth_sessions(session,host,created_ms) VALUES(?,?,?)`, fmt.Sprintf("s%d", i), "h.example", store.Now()); err != nil {
			t.Fatal(err)
		}
	}
	tx.Commit()
	rec := e.do("POST", "/login", url.Values{"host": {"misskey.example"}}, nil)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "混み合っています") || cookie(rec, stateCookie) != nil {
		t.Errorf("at the cap: %d", rec.Code)
	}
	var n int
	e.st.DB.QueryRow(`SELECT COUNT(*) FROM miauth_sessions`).Scan(&n)
	if n != store.MaxPendingSignins {
		t.Errorf("rows %d", n)
	}
}
