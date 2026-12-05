package web

import (
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"
)

// accessLog logs one line per request: method, route (the matched pattern,
// e.g. "GET /s/{pid}"), path with path ids shortened to 4 characters,
// status, bytes, duration and client IP. The query string is never logged
// (the MiAuth callback's session is in it), nor cookies or other headers.
func accessLog(h http.Handler, log *slog.Logger, ipHeader string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		h.ServeHTTP(rw, r)
		log.Info("access", "method", r.Method, "route", r.Pattern, "path", logPath(r), "status", rw.status,
			"bytes", rw.n, "ms", time.Since(start).Milliseconds(), "ip", clientIP(r, ipHeader))
	})
}

// pathIDs are the wildcards whose values are shortened in the log: a
// summary or run id lets anyone with the link open the page.
var pathIDs = []string{"pid", "id"}

func logPath(r *http.Request) string {
	p := r.URL.Path
	for _, k := range pathIDs {
		if v := r.PathValue(k); len(v) > 4 {
			p = strings.Replace(p, v, v[:4]+"…", 1)
		}
	}
	if len(p) > 120 {
		p = p[:120] + "…"
	}
	return p
}

func clientIP(r *http.Request, header string) string {
	if header != "" {
		if v := r.Header.Get(header); v != "" {
			if i := strings.IndexByte(v, ','); i >= 0 {
				v = v[:i]
			}
			return strings.TrimSpace(v)
		}
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

type statusWriter struct {
	http.ResponseWriter
	status int
	n      int
	wrote  bool
}

func (w *statusWriter) WriteHeader(code int) {
	if !w.wrote {
		w.status, w.wrote = code, true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	w.wrote = true
	n, err := w.ResponseWriter.Write(b)
	w.n += n
	return n, err
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
