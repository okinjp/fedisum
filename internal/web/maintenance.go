package web

import (
	"bytes"
	"context"
	"html/template"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// Maintenance banner (spec §22.2): while the server is frozen every page
// rendered from the templates shows an orange notice under the logo (the
// page's h1): since when, what is stopped, and the administrator's message
// (fedisum freeze -message) with its http(s) URLs as links. Buttons that
// change data are disabled (the "frozen" template func); theme and logout
// stay usable.

// maintCacheTTL is how long a GET reuses the flag it read: pages are read
// far more often than the flag changes. A POST (and so the 503 decision)
// always reads the database.
const maintCacheTTL = 5 * time.Second

// jst is the zone of the banner's "since" time (fixed: the image has no
// tzdata, and the operators and users are in Japan).
var jst = time.FixedZone("JST", 9*3600)

// maintCache is the last flag read, shared by all requests.
type maintCache struct {
	mu  sync.Mutex
	at  time.Time
	val store.MaintenanceState
}

// maintenance returns the freeze state for r: from the cache for GET and
// HEAD while it is fresh, otherwise from the database. A read that fails
// counts as not frozen, as in the middleware.
func (s *Server) maintenance(r *http.Request) store.MaintenanceState {
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		c := &s.maint
		c.mu.Lock()
		if !c.at.IsZero() && time.Since(c.at) < maintCacheTTL {
			v := c.val
			c.mu.Unlock()
			return v
		}
		c.mu.Unlock()
	}
	m, _ := s.readMaintenance(r.Context())
	return m
}

// readMaintenance reads the freeze state from the database and refreshes
// the cache with it.
func (s *Server) readMaintenance(ctx context.Context) (store.MaintenanceState, error) {
	m, err := s.Store.MaintenanceInfo(ctx)
	if err != nil {
		return store.MaintenanceState{}, err
	}
	c := &s.maint
	c.mu.Lock()
	c.at, c.val = time.Now(), m
	c.mu.Unlock()
	return m, nil
}

// maintView is the banner template's data.
type maintView struct {
	Since   string // MM/DD HH:MM (JST)
	Message string
}

// withBanner puts the maintenance banner after the page's first </h1>
// (under the logo). The pages share no data shape, so, like the theme
// attribute, it is put in after rendering.
func (s *Server) withBanner(page []byte, m store.MaintenanceState) []byte {
	var b bytes.Buffer
	v := maintView{Since: time.UnixMilli(m.SinceMs).In(jst).Format("01/02 15:04"), Message: m.Message}
	if err := s.tmplFrozen.ExecuteTemplate(&b, "maint", v); err != nil {
		s.Log.Error("template", "err", err)
		return page
	}
	i := bytes.Index(page, []byte("</h1>"))
	if i < 0 {
		return page
	}
	i += len("</h1>")
	out := make([]byte, 0, len(page)+b.Len())
	out = append(out, page[:i]...)
	out = append(out, b.Bytes()...)
	return append(out, page[i:]...)
}

// reURL finds http(s) URL candidates: from the scheme to the first space,
// control character, quote, angle bracket or Japanese punctuation and
// brackets (which are percent-encoded inside real URLs).
var reURL = regexp.MustCompile(`(?i)https?://[^\s\x00-\x1f\x7f<>"'` + "`" + `、。，．！？「」『』【】〈〉《》〔〕]+`)

// trailing punctuation never ends a link ("see https://x.example.")
const trailPunct = `.,!?;:`

// closers pairs closing brackets with their opening ones: a closer at the
// end of a URL is kept only when the URL opens it too
// ("https://w.example/A_(b)" vs "(https://x.example)").
var closers = map[rune]rune{')': '(', ']': '[', '}': '{', '）': '（'}

// trimURL drops trailing punctuation and unbalanced closing brackets.
func trimURL(u string) string {
	for u != "" {
		r, size := utf8.DecodeLastRuneInString(u)
		if strings.ContainsRune(trailPunct, r) {
			u = u[:len(u)-size]
			continue
		}
		if open, ok := closers[r]; ok && strings.Count(u, string(open)) < strings.Count(u, string(r)) {
			u = u[:len(u)-size]
			continue
		}
		break
	}
	return u
}

// linkURL reports whether u is a URL to link: it parses, its scheme is
// http or https and it names a host.
func linkURL(u string) bool {
	p, err := url.Parse(u)
	if err != nil {
		return false
	}
	sc := strings.ToLower(p.Scheme)
	return (sc == "http" || sc == "https") && p.Host != "" && p.Opaque == ""
}

// schemeChar: a URL right after one of these is part of another word or
// scheme ("xhttp://", "javascript:http://") and is not linked.
func schemeChar(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '+' || c == '-' || c == '.' || c == ':'
}

// linkify renders text as HTML with its http:// and https:// URLs as links
// (rel="noopener nofollow"). Everything, the URLs in href and in the link
// text included, is HTML-escaped; anything that is not an http(s) URL
// stays text.
func linkify(text string) template.HTML {
	var b strings.Builder
	last := 0
	for _, loc := range reURL.FindAllStringIndex(text, -1) {
		start := loc[0]
		u := trimURL(text[start:loc[1]])
		if start > 0 && schemeChar(text[start-1]) || !linkURL(u) {
			continue
		}
		b.WriteString(template.HTMLEscapeString(text[last:start]))
		e := template.HTMLEscapeString(u)
		b.WriteString(`<a href="` + e + `" rel="noopener nofollow">` + e + `</a>`)
		last = start + len(u)
	}
	b.WriteString(template.HTMLEscapeString(text[last:]))
	return template.HTML(b.String())
}
