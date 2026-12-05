package web

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAccessLog(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /s/{pid}", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(404); w.Write([]byte("nope")) })
	mux.HandleFunc("GET /callback", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok")) })
	var buf bytes.Buffer
	h := accessLog(mux, slog.New(slog.NewTextHandler(&buf, nil)), "CF-Connecting-IP")

	r := httptest.NewRequest("GET", "/s/ABCDEFGHIJKLMNOP", nil)
	r.Header.Set("CF-Connecting-IP", "203.0.113.7")
	h.ServeHTTP(httptest.NewRecorder(), r)
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/callback?session=SECRETSESSION", nil))
	out := buf.String()
	for _, want := range []string{`route="GET /s/{pid}"`, "path=/s/ABCD…", "status=404", "bytes=4", "ip=203.0.113.7", "path=/callback", "ip=192.0.2.1"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}
	if strings.Contains(out, "SECRETSESSION") || strings.Contains(out, "EFGHIJ") {
		t.Errorf("leaked:\n%s", out)
	}
}
