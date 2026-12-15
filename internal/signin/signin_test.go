package signin

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/okinjp/fediprobe"
)

// TestLoginHost: what the login form accepts. http:// is dropped (the
// form's rule); fediprobe's parser itself returns it as a scheme. The
// parser's own cases are fediprobe's tests now.
func TestLoginHost(t *testing.T) {
	for in, want := range map[string]string{
		"@okin_p@mi.okin-jp.net":              "mi.okin-jp.net",
		"okin_p@Si.Okin-JP.net":               "si.okin-jp.net",
		"si.okin-jp.net":                      "si.okin-jp.net",
		"https://si.okin-jp.net/@okin":        "si.okin-jp.net",
		"https://m.example/@u@remote.example": "remote.example",
		" @u@例え.jp ":                          "xn--r8jz45g.jp",
		"http://mi.okin-jp.net/@okin_p":       "",
		"http://mi.okin-jp.net":               "",
		"@okin_p":                             "",
		"":                                    "",
		"ftp://x.example":                     "",
	} {
		got, err := LoginHost(in)
		if want == "" {
			if !errors.Is(err, ErrInput) {
				t.Errorf("LoginHost(%q) = %q, %v; want ErrInput", in, got, err)
			}
			continue
		}
		if err != nil || got != want {
			t.Errorf("LoginHost(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
}

type fakeResp struct {
	status int
	body   string // {host} is replaced with the server's host
}

// fake is a probe target answering by "METHOD /path" key; unlisted paths
// get an HTML 404, the shape of a server without that API.
type fake struct {
	mu   sync.Mutex
	got  []string
	resp map[string]fakeResp
}

func (f *fake) detect(t *testing.T) (*Result, []string) {
	t.Helper()
	var host string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Method + " " + r.URL.Path
		if strings.HasPrefix(r.URL.Path, "/api/miauth/") {
			key = "POST /api/miauth/{uuid}/check"
		}
		f.mu.Lock()
		f.got = append(f.got, key)
		f.mu.Unlock()
		res, ok := f.resp[key]
		if !ok {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusNotFound)
			w.Write([]byte("<!DOCTYPE html><html></html>"))
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(res.status)
		w.Write([]byte(strings.ReplaceAll(res.body, "{host}", host)))
	}))
	defer srv.Close()
	host = strings.TrimPrefix(srv.URL, "http://")
	d := &Detector{AllowPrivate: true, Scheme: "http", UserAgent: "fedisum-test"}
	res, err := d.Detect(context.Background(), host)
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return res, append([]string(nil), f.got...)
}

func TestDetectMiAuth(t *testing.T) {
	f := &fake{resp: map[string]fakeResp{
		"POST /api/notes/timeline":      {401, `{"error":{"message":"Credential required.","code":"CREDENTIAL_REQUIRED","id":"1384574d-e1e8-4b98-a8b8-c3b1d4f2e9a0"}}`},
		"POST /api/miauth/{uuid}/check": {200, `{"ok":false}`},
	}}
	res, _ := f.detect(t)
	if res.API != "misskey" || res.Method != MethodMiAuth || res.Undetermined {
		t.Errorf("res = %+v, want misskey MiAuth", res)
	}
}

func TestDetectMastodonMetadata(t *testing.T) {
	f := &fake{resp: map[string]fakeResp{
		"GET /api/v1/timelines/home": {401, `{"error":"The access token is invalid"}`},
		"GET /.well-known/oauth-authorization-server": {200,
			`{"issuer":"https://{host}/","authorization_endpoint":"https://{host}/oauth/authorize","token_endpoint":"https://{host}/oauth/token","revocation_endpoint":"https://{host}/revoke_token","scopes_supported":["read","write"],"code_challenge_methods_supported":["S256"]}`},
	}}
	res, _ := f.detect(t)
	if res.API != "mastodon" || res.Method != MethodMastodonOAuth || res.OAuth == nil {
		t.Fatalf("res = %+v, want mastodon OAuth", res)
	}
	if res.OAuth.RevocationEndpoint != "https://"+res.Host+"/revoke_token" {
		t.Errorf("revocation = %q, want the declared /revoke_token", res.OAuth.RevocationEndpoint)
	}
	if res.OAuth.RegistrationEndpoint != "https://"+res.Host+"/api/v1/apps" {
		t.Errorf("registration = %q, want the convention path filled in", res.OAuth.RegistrationEndpoint)
	}
	if !res.OAuth.PKCES256 {
		t.Error("PKCES256 = false, want true")
	}
}

// A host answering neither API is unsupported, and the IndieAuth home
// page is not asked: fedisum cannot sign anyone in with it.
func TestDetectNeitherSkipsIndieAuth(t *testing.T) {
	f := &fake{resp: map[string]fakeResp{}}
	res, got := f.detect(t)
	if res.API != "" || res.Method != "" || res.Undetermined {
		t.Errorf("res = %+v, want unsupported", res)
	}
	for _, r := range got {
		if r == "GET /" {
			t.Errorf("requests %v include the IndieAuth home page", got)
		}
	}
	if _, ok := res.Probes["indieauth"]; ok {
		t.Errorf("probes %v include indieauth", res.Probes)
	}
}

// oauthOf fills the convention paths only when the metadata does not
// declare them; a declared revocation endpoint is kept as is.
func TestOAuthOf(t *testing.T) {
	o := oauthOf("m.example", &fediprobe.OAuthServer{
		Source:                "metadata",
		AuthorizationEndpoint: "https://auth.example/oauth/authorize",
		TokenEndpoint:         "https://auth.example/oauth/token",
		External:              true,
	})
	if o.RegistrationEndpoint != "https://m.example/api/v1/apps" {
		t.Errorf("registration = %q", o.RegistrationEndpoint)
	}
	if o.RevocationEndpoint != "https://auth.example/oauth/revoke" {
		t.Errorf("revocation = %q, want derived on the token host", o.RevocationEndpoint)
	}
	if !o.External {
		t.Error("External lost")
	}
}
