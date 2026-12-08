package mastodon

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"gitlab.com/okin-jp-group/fedisum/internal/apierr"
)

// OAuth 2.0 calls (the authorization code flow). The endpoints are absolute
// URLs from the server's metadata or the conventional paths
// (internal/signin); the same SSRF guard applies as to API calls. The
// user's token never needs a write scope: fedisum only reads.

// App is a client registration (POST /api/v1/apps).
type App struct {
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
}

// OAuthError is an error reply of the token or revocation endpoint
// (RFC 6749 section 5.2: {"error": "invalid_client", ...}). Endpoint
// is the request path only (no query), and Body notes an unstructured
// reply without quoting it: these requests carry secrets, and a
// broken server might echo them back.
type OAuthError struct {
	Status   int
	Code     string
	Endpoint string
	Body     string
	// Detail is the server's "error" as sent, cut to apierr.MaxDetail,
	// for Debug logs only; Code and Endpoint are apierr.Snippet.
	Detail string
}

// ServerDetail implements apierr.Detailed.
func (e *OAuthError) ServerDetail() string { return e.Detail }

func (e *OAuthError) Error() string {
	msg := e.Code
	if msg == "" {
		msg = e.Body
	}
	if msg == "" {
		msg = "(no error message)"
	}
	if e.Endpoint != "" {
		return fmt.Sprintf("oauth %d %s: %s", e.Status, e.Endpoint, msg)
	}
	return fmt.Sprintf("oauth %d: %s", e.Status, msg)
}
func (e *OAuthError) HTTPStatus() int { return e.Status }

// IsInvalidClient reports that the server no longer knows fedisum's
// client registration (deleted by its admin, or the server was reset).
func IsInvalidClient(err error) bool {
	oe, ok := err.(*OAuthError)
	return ok && (oe.Code == "invalid_client" || (oe.Status == 401 && oe.Code == ""))
}

// RegisterApp registers fedisum on the server.
func (c *Client) RegisterApp(ctx context.Context, endpoint, name, redirectURI, scopes, website string) (*App, error) {
	body, _ := json.Marshal(map[string]string{"client_name": name, "redirect_uris": redirectURI, "scopes": scopes, "website": website})
	var app App
	if err := c.postOAuth(ctx, endpoint, "application/json", strings.NewReader(string(body)), &app); err != nil {
		return nil, err
	}
	if app.ClientID == "" || app.ClientSecret == "" {
		return nil, fmt.Errorf("mastodon: app registration returned no client credentials")
	}
	return &app, nil
}

// ExchangeCode trades an authorization code for an access token. verifier
// is the PKCE code_verifier ("" when PKCE was not used).
func (c *Client) ExchangeCode(ctx context.Context, endpoint, clientID, clientSecret, redirectURI, code, verifier string) (string, error) {
	f := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "client_id": {clientID},
		"client_secret": {clientSecret}, "redirect_uri": {redirectURI}}
	if verifier != "" {
		f.Set("code_verifier", verifier)
	}
	var out struct {
		AccessToken string `json:"access_token"`
		TokenType   string `json:"token_type"`
	}
	if err := c.postOAuth(ctx, endpoint, "application/x-www-form-urlencoded", strings.NewReader(f.Encode()), &out); err != nil {
		return "", err
	}
	if out.AccessToken == "" {
		return "", fmt.Errorf("mastodon: token endpoint returned no access token")
	}
	return out.AccessToken, nil
}

// RevokeToken revokes token (POST /oauth/revoke, RFC 7009).
func (c *Client) RevokeToken(ctx context.Context, endpoint, clientID, clientSecret, token string) error {
	f := url.Values{"client_id": {clientID}, "client_secret": {clientSecret}, "token": {token}}
	return c.postOAuth(ctx, endpoint, "application/x-www-form-urlencoded", strings.NewReader(f.Encode()), nil)
}

func (c *Client) postOAuth(ctx context.Context, endpoint, ctype string, body io.Reader, out any) error {
	u, err := url.Parse(endpoint)
	if err != nil || (u.Scheme != "https" && !(u.Scheme == "http" && c.Scheme == "http")) || u.Host == "" {
		return fmt.Errorf("mastodon: bad endpoint %q", apierr.Snippet(endpoint))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", ctype)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", UserAgent)
	res, err := c.httpClient().Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return err
	}
	if res.StatusCode == http.StatusTooManyRequests {
		return &RateLimitError{RetryAfter: retryAfter(res.Header)}
	}
	if res.StatusCode/100 != 2 {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(data, &e)
		oe := &OAuthError{Status: res.StatusCode, Code: apierr.Snippet(e.Error),
			Endpoint: apierr.Snippet(http.MethodPost + " " + u.Path)}
		if oe.Code != e.Error {
			oe.Detail = apierr.Detail(e.Error)
		}
		if oe.Code == "" {
			oe.Body = apierr.EmptyNote(data, res.Header.Get("Content-Type"))
		}
		return oe
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(data, out)
}
