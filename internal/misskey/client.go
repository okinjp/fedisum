// Package misskey is a minimal Misskey API client covering only what fedisum
// needs: MiAuth, notes/timeline, notes/mentions, users/show, users/following,
// users/notes, mute/list, blocking/list and notifications/create. Written
// against the public API documentation.
package misskey

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/apierr"
	"gitlab.com/okin-jp-group/fedisum/internal/netguard"
)

// UserAgent is sent with every request.
var UserAgent = "fedisum/0.1 (+https://gitlab.com/okin-jp-group/fedisum)"

var hostRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9\-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9\-]*[a-z0-9])?)+(:[0-9]{1,5})?$`)

// NormalizeHost validates and lowercases a host name typed by a user.
func NormalizeHost(h string) (string, error) {
	h = strings.ToLower(strings.TrimSpace(h))
	h = strings.TrimPrefix(h, "https://")
	h = strings.TrimSuffix(h, "/")
	if !hostRe.MatchString(h) {
		return "", fmt.Errorf("invalid host %q", h)
	}
	return h, nil
}

type Client struct {
	Host  string // e.g. "misskey.io"
	Token string
	HTTP  *http.Client
	// Scheme is "https" in production; tests may set "http" (loopback
	// test servers). The SSRF guard applies to https only: production
	// never sets http, and an http test client is how tests reach
	// 127.0.0.1.
	Scheme string
	// AllowPrivate lifts the SSRF guard for https too
	// (allow_private_hosts config; local development / LAN self-host).
	AllowPrivate bool
	// defaultTransport is the Transport New installed, so httpClient
	// can tell a caller-replaced Transport (tests) from the default.
	defaultTransport http.RoundTripper
}

// New returns a client whose https connections refuse non-public
// addresses and do not follow redirects (internal/netguard).
func New(host, token string) *Client {
	return NewAllowPrivate(host, token, false)
}

func NewAllowPrivate(host, token string, allowPrivate bool) *Client {
	hc := netguard.HTTPClient(30*time.Second, allowPrivate)
	return &Client{Host: host, Token: token, Scheme: "https", AllowPrivate: allowPrivate,
		HTTP: hc, defaultTransport: hc.Transport}
}

// httpClient picks the client for one request. A caller-supplied HTTP
// is used as-is; the default guarded client is swapped for a plain one
// only in the http test shape described on Scheme.
func (c *Client) httpClient() *http.Client {
	if c.HTTP != nil && c.HTTP.Transport != nil && c.HTTP.Transport != c.defaultTransport {
		return c.HTTP // caller-supplied transport (tests)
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

// RateLimitError is returned on HTTP 429.
type RateLimitError struct{ RetryAfter time.Duration }

func (e *RateLimitError) Error() string { return "rate limited, retry after " + e.RetryAfter.String() }

// RetryAfterDuration implements fedi's rate-limit classification.
func (e *RateLimitError) RetryAfterDuration() time.Duration { return e.RetryAfter }

// APIError is a non-2xx response other than 429. Endpoint is the
// request line ("POST /api/notes/timeline"; parameters travel in the
// body and the token in a header, so neither is recorded) and Body
// describes the reply when it carried no structured error message,
// so a bare 500 can be told apart from an HTML error page in the log.
type APIError struct {
	Status   int
	Code     string
	Msg      string
	Endpoint string
	Body     string
}

// HTTPStatus implements fedi's error classification.
func (e *APIError) HTTPStatus() int { return e.Status }

func (e *APIError) Error() string {
	msg := e.Msg
	if msg == "" {
		msg = e.Body
	}
	if msg == "" {
		msg = "(no error message)"
	}
	head := fmt.Sprintf("misskey api %d", e.Status)
	if e.Code != "" {
		head += " " + e.Code
	}
	if e.Endpoint != "" {
		head += " " + e.Endpoint
	}
	return head + ": " + msg
}

// IsAuthError reports whether the token was rejected (revoked etc).
func IsAuthError(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && (ae.Status == 401 || ae.Status == 403)
}

// IsTokenRevoked reports a 401: the server no longer accepts the token
// (revoked, or the account is gone). A 403 (a missing permission) is not.
func IsTokenRevoked(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Status == 401
}

// IsClientError reports a 4xx reply other than 401/403 and 429: the request
// itself was refused (no such user or note, invalid parameter ...), so
// sending it again will not help.
func IsClientError(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Status/100 == 4 && ae.Status != 401 && ae.Status != 403
}

// IsReplyTargetGone reports that notes/create refused replyId because the
// note is gone or no longer visible (NO_SUCH_REPLY_TARGET,
// CANNOT_REPLY_TO_AN_INVISIBLE_NOTE; Misskey 2026.10.1).
func IsReplyTargetGone(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && (ae.Code == "NO_SUCH_REPLY_TARGET" || ae.Code == "CANNOT_REPLY_TO_AN_INVISIBLE_NOTE")
}

// SendUnknown reports whether a failed write (notes/create) may still have
// taken effect, so it must not be sent again: a gateway error (502/503/504,
// the server may have done the work behind the proxy) or a transport error
// after the connection was made (timeout, reset). A refusal with a reply (4xx, 429, 500) or a failure to
// connect at all (dial error) means it was not done.
func SendUnknown(err error) bool {
	if err == nil {
		return false
	}
	var ae *APIError
	if errors.As(err, &ae) {
		return ae.Status == 502 || ae.Status == 503 || ae.Status == 504
	}
	var rl *RateLimitError
	if errors.As(err, &rl) {
		return false
	}
	var op *net.OpError
	if errors.As(err, &op) && op.Op == "dial" {
		return false
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return false
	}
	return true
}

func (c *Client) post(ctx context.Context, path string, body map[string]any, out any) error {
	if body == nil {
		body = map[string]any{}
	}
	buf, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base()+path, bytes.NewReader(buf))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", UserAgent)
	if c.Token != "" {
		// Bearer header instead of the "i" body field keeps the token out of
		// request bodies (and any body logging on proxies).
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	res, err := c.httpClient().Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 16<<20))
	if err != nil {
		return err
	}
	if res.StatusCode/100 == 3 {
		// Redirects are not followed (SSRF guard); an API answering 3xx
		// is an error, not a place to send the token next.
		return &APIError{Status: res.StatusCode, Code: "REDIRECT", Msg: "redirect not followed",
			Endpoint: http.MethodPost + " " + path}
	}
	if res.StatusCode == http.StatusTooManyRequests {
		return &RateLimitError{RetryAfter: parseRetryAfter(res.Header.Get("Retry-After"))}
	}
	if res.StatusCode == http.StatusNoContent {
		return nil
	}
	if res.StatusCode/100 != 2 {
		var e struct {
			Error struct{ Code, Message string } `json:"error"`
		}
		_ = json.Unmarshal(data, &e)
		ae := &APIError{Status: res.StatusCode, Code: e.Error.Code, Msg: e.Error.Message,
			Endpoint: http.MethodPost + " " + path}
		if ae.Msg == "" {
			ae.Body = apierr.BodyNote(data, res.Header.Get("Content-Type"))
		}
		return ae
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(data, out)
}

func parseRetryAfter(v string) time.Duration {
	if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n >= 0 {
		return time.Duration(n) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 60 * time.Second
}

// ---- MiAuth ----

// MiAuthURL builds the URL the user is redirected to.
func MiAuthURL(host, session, appName, iconURL, callback string, permissions []string) string {
	q := url.Values{}
	q.Set("name", appName)
	if iconURL != "" {
		q.Set("icon", iconURL)
	}
	q.Set("callback", callback)
	q.Set("permission", strings.Join(permissions, ","))
	return "https://" + host + "/miauth/" + url.PathEscape(session) + "?" + q.Encode()
}

type MiAuthResult struct {
	OK    bool   `json:"ok"`
	Token string `json:"token"`
	User  User   `json:"user"`
}

// MiAuthCheck exchanges a session for a token (POST /api/miauth/{session}/check).
func (c *Client) MiAuthCheck(ctx context.Context, session string) (*MiAuthResult, error) {
	var r MiAuthResult
	cc := *c
	cc.Token = ""
	if err := cc.post(ctx, "/api/miauth/"+url.PathEscape(session)+"/check", nil, &r); err != nil {
		return nil, err
	}
	if !r.OK || r.Token == "" {
		return nil, errors.New("miauth: not authorized")
	}
	return &r, nil
}

// ---- Data types (subset) ----

type User struct {
	ID          string  `json:"id"`
	Username    string  `json:"username"`
	Host        *string `json:"host"`
	Name        *string `json:"name"`
	IsBot       bool    `json:"isBot"`
	Description *string `json:"description"` // only in UserDetailed
	// UserDetailed only. Note: preventAiLearning / noCrawle are MeDetailed
	// only (not visible to others), so they cannot be honored for authors.
	FollowingCount      *int   `json:"followingCount"`
	FollowingVisibility string `json:"followingVisibility"`
	// Lang is the account's language setting (MeDetailed only, /api/i;
	// e.g. "ja-JP"; null when unset).
	Lang *string `json:"lang"`
}

// Acct returns "@user" or "@user@host".
func (u User) Acct() string {
	if u.Host == nil || *u.Host == "" {
		return "@" + u.Username
	}
	return "@" + u.Username + "@" + *u.Host
}

type File struct {
	Comment *string `json:"comment"`
	Type    string  `json:"type"`
}

type Note struct {
	ID           string         `json:"id"`
	CreatedAt    time.Time      `json:"createdAt"`
	UserID       string         `json:"userId"`
	User         User           `json:"user"`
	Text         *string        `json:"text"`
	CW           *string        `json:"cw"`
	Visibility   string         `json:"visibility"`
	LocalOnly    bool           `json:"localOnly"`
	RenoteCount  int            `json:"renoteCount"`
	RepliesCount int            `json:"repliesCount"`
	Reactions    map[string]int `json:"reactions"`
	ReplyID      *string        `json:"replyId"`
	RenoteID     *string        `json:"renoteId"`
	Renote       *Note          `json:"renote"`
	Files        []File         `json:"files"`
	URI          *string        `json:"uri"`
	URL          *string        `json:"url"`
	ChannelID    *string        `json:"channelId"`
}

// ReactionTotal sums all reaction counts.
func (n Note) ReactionTotal() int {
	t := 0
	for _, v := range n.Reactions {
		t += v
	}
	return t
}

// ---- Endpoints ----

// allowPartial (Misskey 2026.10.1): notes/timeline, notes/local-timeline,
// notes/hybrid-timeline, notes/user-list-timeline, channels/timeline and
// users/notes take it (default false). With true, FanoutTimelineEndpointService
// may answer from the Redis cache with fewer than limit notes although more
// match, so "a page shorter than limit is the last page" (pipeline.lastPage)
// would end paging early. fedisum therefore sends allowPartial:false
// explicitly on every request to those endpoints, so a changed server default
// cannot break that rule. notes/mentions and users/following do not take it
// (plain DB queries with LIMIT), so it is not sent there.

// Timeline fetches one page of the home timeline, newest first, older than untilID.
// allowPartial:false: see above.
func (c *Client) Timeline(ctx context.Context, untilID string, limit int) ([]Note, error) {
	body := map[string]any{"limit": limit, "withRenotes": true, "allowPartial": false}
	if untilID != "" {
		body["untilId"] = untilID
	}
	var notes []Note
	err := c.post(ctx, "/api/notes/timeline", body, &notes)
	return notes, err
}

// Mentions fetches one page of mentions to the authenticated user.
// notes/mentions has no allowPartial (DB query, always fills up to limit).
func (c *Client) Mentions(ctx context.Context, untilID string, limit int) ([]Note, error) {
	body := map[string]any{"limit": limit}
	if untilID != "" {
		body["untilId"] = untilID
	}
	var notes []Note
	err := c.post(ctx, "/api/notes/mentions", body, &notes)
	return notes, err
}

// UsersShow fetches detailed users by id (batch).
func (c *Client) UsersShow(ctx context.Context, ids []string) ([]User, error) {
	var users []User
	err := c.post(ctx, "/api/users/show", map[string]any{"userIds": ids}, &users)
	return users, err
}

// UserByName looks a user up by username and host as seen from this server.
// host "" (or this server's own host) means a local user; a remote user is
// resolved over ActivityPub by the server if it does not know them yet.
func (c *Client) UserByName(ctx context.Context, username, host string) (*User, error) {
	b := map[string]any{"username": username}
	if host != "" && !strings.EqualFold(host, c.Host) {
		b["host"] = host
	}
	var u User
	if err := c.post(ctx, "/api/users/show", b, &u); err != nil {
		return nil, err
	}
	return &u, nil
}

// NoteURL returns a browsable URL for a note.
func (c *Client) NoteURL(n Note) string {
	if n.URL != nil && *n.URL != "" {
		return *n.URL
	}
	if n.URI != nil && *n.URI != "" {
		return *n.URI
	}
	return c.base() + "/notes/" + n.ID
}

// MentionsSince fetches mentions newer than sinceID, returned oldest first.
func (c *Client) MentionsSince(ctx context.Context, sinceID string, limit int) ([]Note, error) {
	body := map[string]any{"limit": limit}
	if sinceID != "" {
		body["sinceId"] = sinceID
	}
	var notes []Note
	if err := c.post(ctx, "/api/notes/mentions", body, &notes); err != nil {
		return nil, err
	}
	// Misskey ids (aid/aidx/meid/ulid) sort by time as strings; make order explicit.
	sort.Slice(notes, func(i, j int) bool { return notes[i].ID < notes[j].ID })
	return notes, nil
}

// Me returns the token owner.
func (c *Client) Me(ctx context.Context) (*User, error) {
	var u User
	err := c.post(ctx, "/api/i", nil, &u)
	return &u, err
}

type NoteCreate struct {
	Text           string
	Visibility     string // "specified" for bot replies
	VisibleUserIDs []string
	ReplyID        string
}

// NotesCreate posts a note and returns its id.
func (c *Client) NotesCreate(ctx context.Context, n NoteCreate) (string, error) {
	b := map[string]any{"text": n.Text, "visibility": n.Visibility}
	if len(n.VisibleUserIDs) > 0 {
		b["visibleUserIds"] = n.VisibleUserIDs
	}
	if n.ReplyID != "" {
		b["replyId"] = n.ReplyID
	}
	var out struct {
		CreatedNote Note `json:"createdNote"`
	}
	if err := c.post(ctx, "/api/notes/create", b, &out); err != nil {
		return "", err
	}
	return out.CreatedNote.ID, nil
}

// ---- passive mode (bot token, follow graph) ----

// Following is one users/following entry.
type Following struct {
	ID         string `json:"id"`
	FolloweeID string `json:"followeeId"`
	Followee   *User  `json:"followee"`
}

// FollowingHidden reports whether the user's followingVisibility setting
// says the follow list is not public ("private", "followers", ...). An
// empty value means the server did not report the setting; that is not
// treated as hidden here, and the server's own enforcement (a FORBIDDEN
// from users/following) decides instead. Some servers return the list
// even when the setting hides it, so callers that must honor the setting
// check this before reading users/following.
func (u User) FollowingHidden() bool {
	return u.FollowingVisibility != "" && u.FollowingVisibility != "public"
}

// IsForbidden reports a FORBIDDEN API error, which users/following returns
// when the user hides their follow list (followingVisibility).
func IsForbidden(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Code == "FORBIDDEN"
}

// UsersFollowing fetches one page of whom userID follows, newest follow first.
func (c *Client) UsersFollowing(ctx context.Context, userID, untilID string, limit int) ([]Following, error) {
	b := map[string]any{"userId": userID, "limit": limit}
	if untilID != "" {
		b["untilId"] = untilID
	}
	var out []Following
	err := c.post(ctx, "/api/users/following", b, &out)
	return out, err
}

// UserNotes fetches one page of a user's notes in [sinceMs, untilMs], newest
// first: the first page by untilDate, later pages by untilId (the oldest id
// of the previous page). Sending since and until together keeps Misskey's
// pagination descending. Replies to others and channel notes are left out,
// as on a home timeline by default. allowPartial:false: see Timeline.
func (c *Client) UserNotes(ctx context.Context, userID string, sinceMs, untilMs int64, untilID string, limit int) ([]Note, error) {
	b := map[string]any{"userId": userID, "limit": limit, "withRenotes": true, "withReplies": false,
		"withChannelNotes": false, "allowPartial": false, "sinceDate": sinceMs}
	if untilID != "" {
		b["untilId"] = untilID
	} else {
		b["untilDate"] = untilMs
	}
	var notes []Note
	if err := c.post(ctx, "/api/users/notes", b, &notes); err != nil {
		return nil, err
	}
	sort.SliceStable(notes, func(i, j int) bool { return notes[i].CreatedAt.After(notes[j].CreatedAt) })
	return notes, nil
}

// LatestNoteBefore returns the user's newest note older than beforeID (any
// kind, including replies), or nil if none is visible. allowPartial:false
// (see Timeline): an empty partial answer would read as "no note".
func (c *Client) LatestNoteBefore(ctx context.Context, userID, beforeID string) (*Note, error) {
	b := map[string]any{"userId": userID, "limit": 1, "untilId": beforeID, "withReplies": true, "withRenotes": true, "allowPartial": false}
	var notes []Note
	if err := c.post(ctx, "/api/users/notes", b, &notes); err != nil {
		return nil, err
	}
	if len(notes) == 0 {
		return nil, nil
	}
	return &notes[0], nil
}

// ---- mute / block lists (user token: read:account, read:mutes, read:blocks) ----

// MeFilters is the part of /api/i fedisum reads for filtering. Entries of
// mutedWords are either ["a","b"] (all keywords) or "/regex/flags".
type MeFilters struct {
	ID             string            `json:"id"`
	MutedWords     []json.RawMessage `json:"mutedWords"`
	HardMutedWords []json.RawMessage `json:"hardMutedWords"`
	MutedInstances []string          `json:"mutedInstances"`
}

func (c *Client) MeFilters(ctx context.Context) (*MeFilters, error) {
	var m MeFilters
	if err := c.post(ctx, "/api/i", nil, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

type relation struct {
	ID      string `json:"id"`
	Mutee   *User  `json:"mutee"`
	Blockee *User  `json:"blockee"`
}

func (c *Client) relationList(ctx context.Context, path string, maxPages int) ([]User, error) {
	var out []User
	until := ""
	for page := 0; page < maxPages; page++ {
		b := map[string]any{"limit": 100}
		if until != "" {
			b["untilId"] = until
		}
		var rs []relation
		if err := c.post(ctx, path, b, &rs); err != nil {
			return nil, err
		}
		for _, r := range rs {
			if r.Mutee != nil {
				out = append(out, *r.Mutee)
			}
			if r.Blockee != nil {
				out = append(out, *r.Blockee)
			}
		}
		if len(rs) < 100 {
			break
		}
		until = rs[len(rs)-1].ID
	}
	return out, nil
}

// MuteList returns the users the token owner mutes (up to maxPages*100).
func (c *Client) MuteList(ctx context.Context, maxPages int) ([]User, error) {
	return c.relationList(ctx, "/api/mute/list", maxPages)
}

// BlockingList returns the users the token owner blocks (up to maxPages*100).
func (c *Client) BlockingList(ctx context.Context, maxPages int) ([]User, error) {
	return c.relationList(ctx, "/api/blocking/list", maxPages)
}

// RenoteMuteList returns the users whose renotes the token owner mutes
// (renote-mute/list, read:mutes; up to maxPages*100).
func (c *Client) RenoteMuteList(ctx context.Context, maxPages int) ([]User, error) {
	return c.relationList(ctx, "/api/renote-mute/list", maxPages)
}

// Channel is the part of a packed channel fedisum reads.
type Channel struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// ChannelMuteList returns the channels the token owner mutes
// (channels/mute/list, read:channels; Misskey 2025.x+ / CherryPick with the
// same endpoint). The endpoint returns the whole list, without paging.
func (c *Client) ChannelMuteList(ctx context.Context) ([]Channel, error) {
	var out []Channel
	if err := c.post(ctx, "/api/channels/mute/list", nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// RevokeToken asks the server to revoke token (POST /api/i/revoke-token),
// called with that same token: Misskey develop (2026-12) lets a
// third-party token revoke itself; releases without it answer 4xx.
func (c *Client) RevokeToken(ctx context.Context, token string) error {
	return c.post(ctx, "/api/i/revoke-token", map[string]any{"token": token}, nil)
}
