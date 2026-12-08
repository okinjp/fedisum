// Package mastodon is a small read-only client for the Mastodon API, as
// spoken by Mastodon and the servers that implement it (Fedibird, kmyblue,
// Pleroma/Akkoma, GoToSocial). Only what fedisum reads is here.
package mastodon

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/apierr"
	"gitlab.com/okin-jp-group/fedisum/internal/netguard"
)

var UserAgent = "fedisum"

type Client struct {
	Host  string
	Token string
	HTTP  *http.Client
	// Scheme is "https" in production; tests may set "http" (loopback
	// test servers). As in internal/misskey, the SSRF guard applies to
	// https only.
	Scheme string
	// AllowPrivate lifts the SSRF guard for https too (allow_private_hosts).
	AllowPrivate bool
	// defaultTransport is the Transport New installed, so httpClient can
	// tell a caller-replaced Transport (tests) from the default.
	defaultTransport http.RoundTripper
}

// New returns a client whose https connections refuse non-public
// addresses and do not follow redirects (internal/netguard).
func New(host, token string) *Client { return NewAllowPrivate(host, token, false) }

func NewAllowPrivate(host, token string, allowPrivate bool) *Client {
	hc := netguard.HTTPClient(30*time.Second, allowPrivate)
	return &Client{Host: host, Token: token, Scheme: "https", AllowPrivate: allowPrivate,
		HTTP: hc, defaultTransport: hc.Transport}
}

// httpClient picks the client for one request, the same way as
// internal/misskey: a caller-supplied transport is used as-is, and the
// guarded default is swapped for a plain one only for http test clients.
func (c *Client) httpClient() *http.Client {
	if c.HTTP != nil && c.HTTP.Transport != nil && c.HTTP.Transport != c.defaultTransport {
		return c.HTTP
	}
	if c.Scheme == "http" && !c.AllowPrivate {
		return &http.Client{Timeout: 30 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	if c.HTTP != nil {
		return c.HTTP
	}
	return netguard.HTTPClient(30*time.Second, c.AllowPrivate)
}

func (c *Client) base() string { return c.Scheme + "://" + c.Host }

// APIError is a non-2xx reply other than 429. Endpoint is the request
// line ("GET /api/v1/timelines/home?limit=40&max_id=123"; the token
// travels in a header, never in the query) and Body describes the
// reply when it carried no structured error message, so a bare 500
// can be told apart from an HTML error page in the log.
type APIError struct {
	Status   int
	Msg      string
	Endpoint string
	Body     string
	// Detail is the server's "error" as sent, cut to apierr.MaxDetail,
	// for Debug logs only; Msg is apierr.Snippet (at most 200 runes).
	Detail string
}

// ServerDetail implements apierr.Detailed.
func (e *APIError) ServerDetail() string { return e.Detail }

func (e *APIError) Error() string {
	msg := e.Msg
	if msg == "" {
		msg = e.Body
	}
	if msg == "" {
		msg = "(no error message)"
	}
	if e.Endpoint != "" {
		return fmt.Sprintf("mastodon api %d %s: %s", e.Status, e.Endpoint, msg)
	}
	return fmt.Sprintf("mastodon api %d: %s", e.Status, msg)
}
func (e *APIError) HTTPStatus() int { return e.Status }

// RateLimitError is returned on HTTP 429.
type RateLimitError struct{ RetryAfter time.Duration }

func (e *RateLimitError) Error() string {
	return "rate limited, retry after " + e.RetryAfter.String()
}
func (e *RateLimitError) RetryAfterDuration() time.Duration { return e.RetryAfter }

// get fetches path?query into out and returns the max_id of the Link
// header's rel="next" ("" when there is none: the last page).
func (c *Client) get(ctx context.Context, path string, q url.Values, out any) (string, error) {
	u := c.base() + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", UserAgent)
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	res, err := c.httpClient().Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 16<<20))
	if err != nil {
		return "", err
	}
	if res.StatusCode == http.StatusTooManyRequests {
		return "", &RateLimitError{RetryAfter: retryAfter(res.Header)}
	}
	if res.StatusCode/100 != 2 {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(data, &e)
		ae := &APIError{Status: res.StatusCode, Msg: apierr.Snippet(e.Error),
			Endpoint: apierr.Snippet(http.MethodGet + " " + strings.TrimPrefix(u, c.base()))}
		if ae.Msg != e.Error {
			ae.Detail = apierr.Detail(e.Error)
		}
		if ae.Msg == "" {
			ae.Body = apierr.BodyNote(data, res.Header.Get("Content-Type"))
		}
		return "", ae
	}
	if err := json.Unmarshal(data, out); err != nil {
		return "", err
	}
	return NextMaxID(res.Header.Get("Link")), nil
}

// retryAfter reads Retry-After, then Mastodon's X-RateLimit-Reset (an
// ISO 8601 time); 60s when neither is usable.
func retryAfter(h http.Header) time.Duration {
	if n, err := strconv.Atoi(strings.TrimSpace(h.Get("Retry-After"))); err == nil && n >= 0 {
		return time.Duration(n) * time.Second
	}
	if t, err := time.Parse(time.RFC3339Nano, h.Get("X-RateLimit-Reset")); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
		return time.Second
	}
	return 60 * time.Second
}

var reLink = regexp.MustCompile(`<([^>]*)>\s*;\s*rel="?next"?`)

// NextMaxID returns max_id of the rel="next" link ("" when absent).
func NextMaxID(link string) string {
	for _, part := range strings.Split(link, ",") {
		m := reLink.FindStringSubmatch(part)
		if m == nil {
			continue
		}
		u, err := url.Parse(m[1])
		if err != nil {
			return ""
		}
		return u.Query().Get("max_id")
	}
	return ""
}

// ---- entities (the fields fedisum reads) ----

type Account struct {
	ID       string `json:"id"`
	Username string `json:"username"`
	Acct     string `json:"acct"` // "user" (local) or "user@host"
	URL      string `json:"url"`
	Bot      bool   `json:"bot"`
	Note     string `json:"note"` // HTML
	Source   *struct {
		Language string `json:"language"`
	} `json:"source,omitempty"` // verify_credentials only
}

type Media struct {
	Description *string `json:"description"`
}

type FilterResult struct {
	Filter struct {
		Title        string `json:"title"`
		FilterAction string `json:"filter_action"` // "warn", "hide" (4.4+: "blur")
	} `json:"filter"`
}

// EmojiReaction is Fedibird / kmyblue's emoji reaction summary.
type EmojiReaction struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
}

type Status struct {
	ID              string          `json:"id"`
	CreatedAt       time.Time       `json:"created_at"`
	InReplyToID     *string         `json:"in_reply_to_id"`
	Visibility      string          `json:"visibility"`
	SpoilerText     string          `json:"spoiler_text"`
	Content         string          `json:"content"`
	URL             *string         `json:"url"`
	URI             string          `json:"uri"`
	Account         Account         `json:"account"`
	Reblog          *Status         `json:"reblog"`
	Media           []Media         `json:"media_attachments"`
	FavouritesCount int             `json:"favourites_count"`
	ReblogsCount    int             `json:"reblogs_count"`
	RepliesCount    int             `json:"replies_count"`
	Filtered        []FilterResult  `json:"filtered,omitempty"`
	EmojiReactions  []EmojiReaction `json:"emoji_reactions,omitempty"`
}

type Notification struct {
	ID        string    `json:"id"`
	Type      string    `json:"type"`
	CreatedAt time.Time `json:"created_at"`
	Status    *Status   `json:"status"`
}

// ---- endpoints ----

// Home fetches one page of the home timeline older than maxID.
func (c *Client) Home(ctx context.Context, maxID string, limit int) ([]Status, string, error) {
	return c.timeline(ctx, "/api/v1/timelines/home", nil, maxID, limit)
}

// Local fetches one page of the local timeline (the public timeline
// restricted to the server's own statuses) older than maxID. Only
// public statuses come back; unlisted ones are not included, unlike
// Misskey's local timeline, which also carries home-visibility notes.
func (c *Client) Local(ctx context.Context, maxID string, limit int) ([]Status, string, error) {
	return c.timeline(ctx, "/api/v1/timelines/public", url.Values{"local": {"true"}}, maxID, limit)
}

func (c *Client) timeline(ctx context.Context, path string, q url.Values, maxID string, limit int) ([]Status, string, error) {
	if q == nil {
		q = url.Values{}
	}
	q.Set("limit", strconv.Itoa(limit))
	if maxID != "" {
		q.Set("max_id", maxID)
	}
	var out []Status
	next, err := c.get(ctx, path, q, &out)
	return out, next, err
}

// Mentions fetches one page of mention notifications older than maxID
// (a notification id).
func (c *Client) Mentions(ctx context.Context, maxID string, limit int) ([]Notification, string, error) {
	q := url.Values{"limit": {strconv.Itoa(limit)}, "types[]": {"mention"}}
	if maxID != "" {
		q.Set("max_id", maxID)
	}
	var out []Notification
	next, err := c.get(ctx, "/api/v1/notifications", q, &out)
	return out, next, err
}

// VerifyCredentials returns the token owner (with source.language).
func (c *Client) VerifyCredentials(ctx context.Context) (*Account, error) {
	var a Account
	_, err := c.get(ctx, "/api/v1/accounts/verify_credentials", nil, &a)
	return &a, err
}

// Account fetches one account.
func (c *Client) Account(ctx context.Context, id string) (*Account, error) {
	var a Account
	_, err := c.get(ctx, "/api/v1/accounts/"+url.PathEscape(id), nil, &a)
	return &a, err
}

// Accounts fetches up to 40 accounts in one request (Mastodon 4.3+,
// GET /api/v1/accounts?id[]=). Older servers answer 404 or similar.
func (c *Client) Accounts(ctx context.Context, ids []string) ([]Account, error) {
	var out []Account
	_, err := c.get(ctx, "/api/v1/accounts", url.Values{"id[]": ids}, &out)
	return out, err
}

// MutedAccount is one entry of GET /api/v1/mutes: the muted
// account, with when the mute expires (nil = never).
type MutedAccount struct {
	Account
	MuteExpiresAt *time.Time `json:"mute_expires_at"`
}

// Mutes fetches one page of the token owner's muted accounts
// older than maxID (the Link header's next), with the next
// page's max_id. It needs the read:mutes scope.
func (c *Client) Mutes(ctx context.Context, maxID string, limit int) ([]MutedAccount, string, error) {
	q := url.Values{"limit": {strconv.Itoa(limit)}}
	if maxID != "" {
		q.Set("max_id", maxID)
	}
	var out []MutedAccount
	next, err := c.get(ctx, "/api/v1/mutes", q, &out)
	return out, next, err
}
