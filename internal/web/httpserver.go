package web

import (
	"net/http"
	"time"
)

// Limits of the serve process's http.Server (leak audit 2026-12-08).
// Without them a keep-alive connection that stays silent, or a request
// body sent a byte at a time, held its goroutine and file descriptor for
// ever.
const (
	// HTTPReadHeaderTimeout bounds reading the request line and headers.
	HTTPReadHeaderTimeout = 10 * time.Second
	// HTTPReadTimeout bounds reading the whole request, body included.
	HTTPReadTimeout = 30 * time.Second
	// HTTPWriteTimeout bounds a request from the end of its headers to
	// the end of the response. Every handler finishes well within it:
	// the outbound calls of login and the callbacks are capped at 30 s
	// (login extends its own deadline, see extendWrite); pages and
	// downloads are rendered from the database.
	HTTPWriteTimeout = 60 * time.Second
	// HTTPIdleTimeout closes a keep-alive connection idle this long.
	HTTPIdleTimeout = 60 * time.Second
	// HTTPMaxHeaderBytes caps the request line and headers.
	HTTPMaxHeaderBytes = 64 << 10
)

// NewHTTPServer is the http.Server of fedisum serve.
func NewHTTPServer(addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: HTTPReadHeaderTimeout,
		ReadTimeout:       HTTPReadTimeout,
		WriteTimeout:      HTTPWriteTimeout,
		IdleTimeout:       HTTPIdleTimeout,
		MaxHeaderBytes:    HTTPMaxHeaderBytes,
	}
}

// extendWrite moves the response's write deadline to d from now. A
// handler whose own outbound work starts only after it has read the
// request body (POST /login: the body may take up to HTTPReadTimeout,
// then the server probe up to loginTimeout) calls it so the sum cannot
// run past HTTPWriteTimeout. An error (a writer without deadlines, as in
// tests with a recorder) is ignored.
func extendWrite(w http.ResponseWriter, d time.Duration) {
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(d))
}
