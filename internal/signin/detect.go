package signin

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"

	"gitlab.com/okin-jp-group/fedisum/internal/netguard"
)

// Sign-in methods fedisum can use.
const (
	MethodMiAuth        = "miauth"         // Misskey
	MethodMastodonOAuth = "mastodon-oauth" // the Mastodon API's OAuth 2.0 (authorization code)
)

// Probe outcomes (fediprobe spec section 3).
const (
	yes     = "yes"
	no      = "no"
	unknown = "unknown"
)

// Probe names (fediprobe spec section 4). IndieAuth and NodeInfo are not
// probed: fedisum cannot sign anyone in with IndieAuth, and NodeInfo is
// never part of the decision.
const (
	ProbeMisskeyHTL  = "misskey_htl"
	ProbeMiAuth      = "miauth"
	ProbeMastodonHTL = "mastodon_htl"
	ProbeOAuthMeta   = "oauth_metadata"
	ProbeV2Instance  = "v2_instance"
)

const (
	bodyLimit   = 256 << 10
	scopesLimit = 128
)

// OAuth is where a Mastodon API server signs users in.
type OAuth struct {
	Source                string // "metadata" (RFC 8414) or "convention"
	AuthorizationEndpoint string
	TokenEndpoint         string
	RegistrationEndpoint  string // POST /api/v1/apps or the metadata's app_registration_endpoint
	// RevocationEndpoint is the metadata's revocation_endpoint, else
	// /oauth/revoke on the token endpoint's host (fedisum's addition:
	// fediprobe does not read it).
	RevocationEndpoint string
	Scopes             []string // scopes_supported (metadata only)
	PKCES256           bool
	External           bool // an endpoint is on another host
}

// Result is what Detect found out about a host.
type Result struct {
	Host string
	// API is "misskey", "mastodon" or "" (neither answered).
	API string
	// Method is how fedisum signs the user in: MethodMiAuth,
	// MethodMastodonOAuth, or "" when fedisum cannot (see Undetermined).
	Method string
	// Undetermined: a probe was cut off (rate limit, server error,
	// network) or blocked, so the answer may change; Reason says why.
	Undetermined bool
	Reason       string
	// RedirectTo is another host a probe was redirected to (not followed).
	RedirectTo string
	OAuth      *OAuth // MethodMastodonOAuth only
	Probes     map[string]string
}

// ErrNonPublic: the host has non-public addresses only (netguard).
var ErrNonPublic = netguard.ErrNonPublic

// Detector probes a server. HTTP should be a netguard client (the web
// server passes netguard.HTTPClient with allow_private_hosts).
type Detector struct {
	HTTP      *http.Client
	Scheme    string // "https"; tests use "http"
	UserAgent string
}

// Detect finds out which API host speaks and how fedisum can sign its users
// in, with as few requests as fediprobe sends (spec section 5), one at a
// time:
//
//	Misskey + MiAuth          timeline, miauth
//	Misskey without MiAuth    + OAuth metadata [, Mastodon timeline ...]
//	Mastodon API              Misskey timeline (404), timeline, OAuth metadata [, /api/v2/instance]
//	neither                   the two timelines
//
// Misskey's own OAuth2 is recognized as fediprobe does but not used:
// Misskey users sign in through MiAuth. A host fediprobe would hand to
// IndieAuth has no fedisum sign-in, so its home page is not asked.
func (d *Detector) Detect(ctx context.Context, host string) (*Result, error) {
	r := &run{d: d, ctx: ctx, host: host}
	res := &Result{Host: host, Probes: map[string]string{}}
	pr := res.Probes
	var meta *oauthMeta
	if r.step(pr, ProbeMisskeyHTL, r.misskeyHTL) == yes {
		if r.step(pr, ProbeMiAuth, r.miauth) != yes {
			r.step(pr, ProbeOAuthMeta, func() string { v, m := r.oauthMeta(); meta = m; return v })
		}
		signIn, open := misskeySignIn(pr, meta)
		if !r.stopped && !open && !signIn {
			r.mastodonSide(pr, &meta)
		}
	} else if r.step(pr, ProbeMastodonHTL, r.mastodonHTL) == yes {
		r.mastodonRest(pr, &meta)
	}
	if r.refused {
		return nil, ErrNonPublic
	}
	res.RedirectTo = r.redirectTo
	open := false
	switch {
	case pr[ProbeMisskeyHTL] == yes:
		signIn, o := misskeySignIn(pr, meta)
		if !signIn && !o && pr[ProbeMastodonHTL] == yes {
			res.API, res.Method, res.OAuth = "mastodon", MethodMastodonOAuth, mastodonOAuth(host, pr, meta)
			break
		}
		res.API = "misskey"
		if pr[ProbeMiAuth] == yes {
			res.Method = MethodMiAuth
		}
		open = !signIn && (o || pr[ProbeMastodonHTL] == unknown)
	case pr[ProbeMastodonHTL] == yes:
		res.API, res.Method, res.OAuth = "mastodon", MethodMastodonOAuth, mastodonOAuth(host, pr, meta)
	default:
		open = pr[ProbeMisskeyHTL] == unknown || pr[ProbeMastodonHTL] == unknown
	}
	if open || r.stopped {
		res.Undetermined, res.Reason = true, r.reason
		if res.Method == MethodMastodonOAuth {
			// a stage cut off half way is a guess: try again later
			res.Method, res.OAuth = "", nil
		}
	}
	return res, nil
}

// misskeySignIn reports whether the Misskey side has a sign-in fediprobe
// recognizes (MiAuth, or OAuth2 metadata with S256) and whether a missing
// one may be a block.
func misskeySignIn(pr map[string]string, meta *oauthMeta) (signIn, open bool) {
	if pr[ProbeMiAuth] == yes || (pr[ProbeOAuthMeta] == yes && meta != nil && meta.pkce) {
		return true, false
	}
	return false, pr[ProbeMiAuth] == unknown || pr[ProbeOAuthMeta] == unknown
}

func (r *run) mastodonSide(pr map[string]string, meta **oauthMeta) {
	if r.step(pr, ProbeMastodonHTL, r.mastodonHTL) == yes {
		r.mastodonRest(pr, meta)
	}
}

// mastodonRest reads the OAuth metadata unless the Misskey side did, and
// /api/v2/instance when there is none (fedisum does not use its content,
// but asks it so that a cut-off there leaves the answer open as in
// fediprobe).
func (r *run) mastodonRest(pr map[string]string, meta **oauthMeta) {
	if _, ok := pr[ProbeOAuthMeta]; !ok {
		r.step(pr, ProbeOAuthMeta, func() string { v, m := r.oauthMeta(); *meta = m; return v })
	}
	if pr[ProbeOAuthMeta] != yes || *meta == nil || !(*meta).mastodon {
		r.step(pr, ProbeV2Instance, r.v2Instance)
	}
}

func mastodonOAuth(host string, pr map[string]string, meta *oauthMeta) *OAuth {
	var o *OAuth
	if pr[ProbeOAuthMeta] == yes && meta != nil && meta.mastodon {
		o = &OAuth{Source: "metadata", AuthorizationEndpoint: meta.auth, TokenEndpoint: meta.token,
			RegistrationEndpoint: meta.apps, RevocationEndpoint: meta.revoke, Scopes: meta.scopes, PKCES256: meta.pkce}
		if o.RegistrationEndpoint == "" {
			o.RegistrationEndpoint = "https://" + host + "/api/v1/apps"
		}
	} else {
		o = &OAuth{Source: "convention", AuthorizationEndpoint: "https://" + host + "/oauth/authorize",
			TokenEndpoint: "https://" + host + "/oauth/token", RegistrationEndpoint: "https://" + host + "/api/v1/apps"}
	}
	if o.RevocationEndpoint == "" {
		u, _ := url.Parse(o.TokenEndpoint)
		o.RevocationEndpoint = "https://" + u.Host + "/oauth/revoke"
	}
	for _, e := range []string{o.AuthorizationEndpoint, o.TokenEndpoint, o.RegistrationEndpoint} {
		if h, ok := httpsHost(e); ok && h != host {
			o.External = true
		}
	}
	return o
}

// run is one host's sequence of requests; stopped is set by the first
// answer that asks us to back off.
type run struct {
	d          *Detector
	ctx        context.Context
	host       string
	stopped    bool
	refused    bool
	lastReason string
	reason     string
	redirectTo string
}

func (r *run) step(pr map[string]string, name string, f func() string) string {
	if r.stopped {
		return ""
	}
	v := f()
	if r.refused {
		return ""
	}
	pr[name] = v
	if v == unknown && r.reason == "" {
		r.reason = r.lastReason
	}
	return v
}

type response struct {
	st   int
	body []byte
	hdr  http.Header
	out  string // "" when the body is to be read
}

// send makes one request and classifies the answer (fediprobe spec
// section 3). No credentials are sent, redirects are not followed.
func (r *run) send(method, path, body string) response {
	scheme := r.d.Scheme
	if scheme == "" {
		scheme = "https"
	}
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(r.ctx, method, scheme+"://"+r.host+path, rd)
	if err != nil {
		return response{out: no}
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	if r.d.UserAgent != "" {
		req.Header.Set("User-Agent", r.d.UserAgent)
	}
	resp, err := r.d.HTTP.Do(req)
	if err != nil {
		if errors.Is(err, netguard.ErrNonPublic) {
			r.stopped, r.refused = true, true
			return response{out: unknown}
		}
		return r.stop("network", response{})
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, bodyLimit))
	if err != nil {
		return r.stop("network", response{})
	}
	res := response{st: resp.StatusCode, body: b, hdr: resp.Header}
	st := res.st
	switch {
	case st == 404 || st == 405 || st == 410 || st == 501:
		res.out = no
	case st == 429:
		return r.stop("rate_limited", res)
	case st >= 500:
		return r.stop("server_error", res)
	case st >= 300 && st < 400:
		r.noteRedirect(resp.Header.Get("Location"))
		res.out = no
	}
	if res.out != "" {
		return res
	}
	if !isJSON(resp.Header.Get("Content-Type")) || !json.Valid(b) {
		if st == 401 || st == 403 {
			r.lastReason = "blocked"
			res.out = unknown // a WAF or a challenge page in front
		} else {
			res.out = no // SPA fallback
		}
	}
	return res
}

func (r *run) stop(reason string, res response) response {
	r.stopped, r.lastReason = true, reason
	res.out = unknown
	return res
}

func (r *run) noteRedirect(loc string) {
	if r.redirectTo != "" || loc == "" {
		return
	}
	u, err := url.Parse(loc)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return
	}
	h := strings.ToLower(u.Host)
	if (u.Scheme == "https" && strings.HasSuffix(h, ":443")) || (u.Scheme == "http" && strings.HasSuffix(h, ":80")) {
		h = h[:strings.LastIndex(h, ":")]
	}
	if h != r.host {
		r.redirectTo = h
	}
}

func (r *run) miauth() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = b[6]&0x0f | 0x40 // UUID v4
	b[8] = b[8]&0x3f | 0x80
	id := hex.EncodeToString(b)
	id = id[:8] + "-" + id[8:12] + "-" + id[12:16] + "-" + id[16:20] + "-" + id[20:]
	res := r.send(http.MethodPost, "/api/miauth/"+id+"/check", "{}")
	if res.out != "" {
		return res.out
	}
	var v map[string]any
	if res.st == 200 && json.Unmarshal(res.body, &v) == nil {
		if _, ok := v["ok"].(bool); ok {
			return yes
		}
	}
	return no
}

func (r *run) misskeyHTL() string {
	res := r.send(http.MethodPost, "/api/notes/timeline", `{"limit":1}`)
	if res.out != "" {
		return res.out
	}
	if res.st == 200 {
		var arr []json.RawMessage
		if json.Unmarshal(res.body, &arr) == nil {
			return yes
		}
		return no
	}
	var v struct {
		Error *struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(res.body, &v) == nil && v.Error != nil && v.Error.Code != "" {
		return yes
	}
	return no
}

func (r *run) mastodonHTL() string {
	res := r.send(http.MethodGet, "/api/v1/timelines/home", "")
	if res.out == unknown && res.st == 401 && mediaType(res.hdr.Get("Content-Type")) == "text/plain" &&
		json.Valid(res.body) && mastodonError(res.body) {
		return yes // Mitra
	}
	if res.out != "" {
		return res.out
	}
	switch res.st {
	case 401, 403, 422:
		if mastodonError(res.body) {
			return yes
		}
	case 200:
		var arr []json.RawMessage
		if json.Unmarshal(res.body, &arr) == nil {
			return yes
		}
	}
	return no
}

type oauthMeta struct {
	auth, token, apps, revoke string
	scopes                    []string
	pkce                      bool
	// mastodon: usable on the Mastodon side (fediprobe spec section 4).
	// Sharkey forks publish Misskey OAuth2 metadata (only Misskey scopes
	// like read:account) at the same place; Mastodon scopes would not
	// pass there, so such metadata counts as absent for Mastodon.
	// No scopes listed at all is no evidence either way: usable.
	mastodon bool
}

func (r *run) oauthMeta() (string, *oauthMeta) {
	res := r.send(http.MethodGet, "/.well-known/oauth-authorization-server", "")
	if res.out != "" {
		return res.out, nil
	}
	var raw struct {
		Auth    any `json:"authorization_endpoint"`
		Token   any `json:"token_endpoint"`
		Revoke  any `json:"revocation_endpoint"`
		Methods any `json:"code_challenge_methods_supported"`
		Scopes  any `json:"scopes_supported"`
		Apps    any `json:"app_registration_endpoint"`
	}
	if res.st != 200 || json.Unmarshal(res.body, &raw) != nil {
		return no, nil
	}
	m := &oauthMeta{auth: str(raw.Auth), token: str(raw.Token), apps: str(raw.Apps), revoke: str(raw.Revoke)}
	if !isHTTPS(m.auth) || !isHTTPS(m.token) {
		return no, nil
	}
	if !isHTTPS(m.apps) {
		m.apps = ""
	}
	if !isHTTPS(m.revoke) {
		m.revoke = ""
	}
	for _, x := range strs(raw.Methods, 32) {
		if x == "S256" {
			m.pkce = true
		}
	}
	m.scopes = strs(raw.Scopes, scopesLimit)
	m.mastodon = true
	if a, ok := raw.Scopes.([]any); ok {
		any, rw := false, false
		for _, x := range a {
			if s, ok := x.(string); ok {
				any = true
				rw = rw || s == "read" || s == "write"
			}
		}
		m.mastodon = !any || rw
	}
	return yes, m
}

func (r *run) v2Instance() string {
	res := r.send(http.MethodGet, "/api/v2/instance", "")
	if res.out != "" {
		return res.out
	}
	var m map[string]any
	if res.st != 200 || json.Unmarshal(res.body, &m) != nil || m == nil {
		return no
	}
	return yes
}

func isHTTPS(s string) bool { _, ok := httpsHost(s); return ok }

// httpsHost is the canonical host of an absolute https URL.
func httpsHost(s string) (string, bool) {
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return "", false
	}
	h, err := canonicalHost(u.Host)
	return h, err == nil
}

func isJSON(ct string) bool {
	mt := mediaType(ct)
	return mt == "application/json" || (strings.HasSuffix(mt, "+json") && strings.Contains(mt, "/"))
}

func mediaType(ct string) string {
	mt, _, err := mime.ParseMediaType(ct)
	if err != nil && !errors.Is(err, mime.ErrInvalidMediaParameter) {
		return ""
	}
	return mt
}

func mastodonError(body []byte) bool {
	var v map[string]json.RawMessage
	if json.Unmarshal(body, &v) != nil {
		return false
	}
	var s string
	return json.Unmarshal(v["error"], &s) == nil && s != ""
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

// strs keeps the strings of a JSON array, each clipped to 200 characters,
// at most max.
func strs(v any, max int) []string {
	a, _ := v.([]any)
	var out []string
	for _, x := range a {
		if s, ok := x.(string); ok {
			if len(out) >= max {
				break
			}
			if r := []rune(s); len(r) > 200 {
				s = string(r[:200])
			}
			out = append(out, s)
		}
	}
	return out
}
