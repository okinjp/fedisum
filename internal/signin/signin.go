// Package signin reads what a user types into the login form and finds out
// how fedisum can sign them in on that server: MiAuth (Misskey) or OAuth 2.0
// (the Mastodon API). The probing itself is fediprobe's
// (github.com/okinjp/fediprobe); this package is the thin adapter that
// picks the sign-in methods fedisum can use and keeps the login form's
// rules (https input only) on this side.
package signin

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"time"

	"github.com/okinjp/fediprobe"

	"github.com/okinjp/fedisum/internal/netguard"
)

// Sign-in methods fedisum can use.
const (
	MethodMiAuth        = fediprobe.AuthMiAuth        // Misskey
	MethodMastodonOAuth = fediprobe.AuthMastodonOAuth // the Mastodon API's OAuth 2.0 (authorization code)
)

// Probe names (fediprobe's, kept for the Probes map's readers).
const (
	ProbeMisskeyHTL  = fediprobe.ProbeMisskeyHTL
	ProbeMiAuth      = fediprobe.ProbeMiAuth
	ProbeMastodonHTL = fediprobe.ProbeMastodonHTL
	ProbeOAuthMeta   = fediprobe.ProbeOAuthMeta
	ProbeV2Instance  = fediprobe.ProbeV2Instance
)

// OAuth is where a Mastodon API server signs users in.
type OAuth struct {
	Source                string // "metadata" (RFC 8414) or "convention"
	AuthorizationEndpoint string
	TokenEndpoint         string
	RegistrationEndpoint  string // POST /api/v1/apps or the metadata's app_registration_endpoint
	// RevocationEndpoint is the metadata's revocation_endpoint when the
	// server declares one, else /oauth/revoke on the token endpoint's
	// host (the Mastodon convention, derived here).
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
	// A host whose only sign-in is Misskey OAuth2 or IndieAuth gets "":
	// fedisum signs Misskey users in through MiAuth and does not use
	// IndieAuth.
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

// ErrNonPublic: the host has non-public addresses only.
var ErrNonPublic = netguard.ErrNonPublic

// Input is a user-typed Fediverse identifier interpreted by ParseInput.
type Input = fediprobe.Input

// ErrInput is returned for what the login form cannot read as a server
// (including http:// input, which fedisum does not accept).
var ErrInput = errors.New("signin: cannot tell the server from the input")

// ParseInput interprets s as a host, an acct, or a URL (fediprobe's
// parser; http input is reported through Input.Scheme, not rejected).
func ParseInput(s string) (Input, error) { return fediprobe.ParseInput(s) }

// NormalizeHost validates and canonicalizes a host (fediprobe's rule).
func NormalizeHost(s string) (string, error) { return fediprobe.NormalizeHost(s) }

// LoginHost is the login form's reading of s: the server's host, from a
// host, an acct or a URL. Only https (or no scheme) is accepted.
func LoginHost(s string) (string, error) {
	in, err := fediprobe.ParseInput(s)
	if err != nil {
		return "", ErrInput
	}
	if in.Scheme != "" && in.Scheme != "https" {
		return "", ErrInput
	}
	return in.Host, nil
}

// Detector probes a server through fediprobe. AllowPrivate lifts the
// non-public address refusal (the allow_private_hosts config); the guard
// for fedisum's own connections stays in internal/netguard.
type Detector struct {
	AllowPrivate bool
	Scheme       string // "https"; tests use "http"
	UserAgent    string
	Timeout      time.Duration // per request; zero means 10 seconds
}

// Detect finds out which API host speaks and how fedisum can sign its
// users in. NodeInfo and the Mastodon side of a Misskey host with a
// usable sign-in are not asked (fediprobe's defaults).
func (d *Detector) Detect(ctx context.Context, host string) (*Result, error) {
	timeout := d.Timeout
	if timeout == 0 {
		timeout = 10 * time.Second
	}
	p := fediprobe.New(timeout, d.UserAgent)
	if d.Scheme != "" {
		p.Scheme = d.Scheme
	}
	srv, err := p.Probe(ctx, host, fediprobe.Options{AllowPrivate: d.AllowPrivate, NoIndieAuth: true})
	if err != nil {
		if errors.Is(err, fediprobe.ErrNonPublic) {
			return nil, ErrNonPublic
		}
		return nil, err
	}
	res := &Result{
		Host:         host,
		API:          srv.API,
		RedirectTo:   srv.RedirectTo,
		Undetermined: srv.Status == fediprobe.StatusUndetermined,
		Reason:       srv.Reason,
		Probes:       srv.Probes,
	}
	switch {
	case slices.Contains(srv.SignIn, fediprobe.AuthMiAuth):
		res.Method = MethodMiAuth
	case slices.Contains(srv.SignIn, fediprobe.AuthMastodonOAuth):
		res.Method = MethodMastodonOAuth
		res.OAuth = oauthOf(host, srv.OAuth)
	}
	if res.Undetermined && res.Method == MethodMastodonOAuth {
		// a stage cut off half way is a guess: try again later
		res.Method, res.OAuth = "", nil
	}
	return res, nil
}

// oauthOf converts fediprobe's OAuth server to fedisum's shape, filling
// the two convention paths fedisum relies on when the metadata does not
// declare them: app registration and token revocation.
func oauthOf(host string, o *fediprobe.OAuthServer) *OAuth {
	if o == nil {
		return nil
	}
	out := &OAuth{
		Source:                o.Source,
		AuthorizationEndpoint: o.AuthorizationEndpoint,
		TokenEndpoint:         o.TokenEndpoint,
		RegistrationEndpoint:  o.RegistrationEndpoint,
		RevocationEndpoint:    o.RevocationEndpoint,
		Scopes:                o.Scopes,
		PKCES256:              o.PKCES256,
		External:              o.External,
	}
	if out.RegistrationEndpoint == "" {
		out.RegistrationEndpoint = "https://" + host + "/api/v1/apps"
	}
	if out.RevocationEndpoint == "" {
		if u, err := url.Parse(out.TokenEndpoint); err == nil && u.Host != "" {
			out.RevocationEndpoint = "https://" + u.Host + "/oauth/revoke"
		}
	}
	// External is fediprobe's reading of the declared endpoints; the
	// filled-in registration path is on the host itself, so it cannot
	// change the answer.
	return out
}
