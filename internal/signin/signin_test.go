package signin

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/netguard"
)

// The fediprobe test data (testdata/fediprobe, see SOURCE.md there).

func TestFediprobeInputs(t *testing.T) {
	var doc struct {
		Cases map[string]*Input `json:"cases"`
	}
	readJSON(t, "testdata/fediprobe/inputs.json", &doc)
	if len(doc.Cases) == 0 {
		t.Fatal("no cases")
	}
	for in, want := range doc.Cases {
		got, err := ParseInput(in)
		if want == nil {
			if err == nil {
				t.Errorf("ParseInput(%q) = %+v, want error", in, got)
			}
			continue
		}
		if err != nil || got != *want {
			t.Errorf("ParseInput(%q) = %+v, %v; want %+v", in, got, err, *want)
		}
	}
}

func (i *Input) UnmarshalJSON(b []byte) error {
	var v struct{ Host, Kind, Scheme, Username string }
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	*i = Input{Host: v.Host, Kind: v.Kind, Scheme: v.Scheme, Username: v.Username}
	return nil
}

func TestFediprobeHosts(t *testing.T) {
	var doc struct {
		Cases map[string]*string `json:"cases"`
	}
	readJSON(t, "testdata/fediprobe/hosts.json", &doc)
	for in, want := range doc.Cases {
		got, err := NormalizeHost(in)
		if want == nil {
			if err == nil {
				t.Errorf("NormalizeHost(%q) = %q, want error", in, got)
			}
			continue
		}
		if err != nil || got != *want {
			t.Errorf("NormalizeHost(%q) = %q, %v; want %q", in, got, err, *want)
		}
	}
}

// TestLoginHost: what the login form accepts. http:// is dropped (the
// form's rule); fediprobe's parser itself returns it as a scheme.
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

type vecResp struct {
	Status       int               `json:"status"`
	ContentType  string            `json:"content_type"`
	Body         string            `json:"body"`
	Location     string            `json:"location"`
	Headers      map[string]string `json:"headers"`
	NetworkError bool              `json:"network_error"`
}

type vector struct {
	Name           string             `json:"name"`
	Options        map[string]bool    `json:"options"`
	PrivateAddress bool               `json:"private_address"`
	Previous       json.RawMessage    `json:"previous"`
	Responses      map[string]vecResp `json:"responses"`
	Default        *vecResp           `json:"default"`
	Expect         struct {
		API          string            `json:"api"`
		Auth         string            `json:"auth"`
		Undetermined bool              `json:"undetermined"`
		Reason       string            `json:"reason"`
		RedirectTo   string            `json:"redirect_to"`
		Error        string            `json:"error"`
		Probes       map[string]string `json:"probes"`
		Requests     []string          `json:"requests"`
		OAuth        *struct {
			Source                string   `json:"source"`
			AuthorizationEndpoint string   `json:"authorization_endpoint"`
			TokenEndpoint         string   `json:"token_endpoint"`
			RegistrationEndpoint  string   `json:"registration_endpoint"`
			Scopes                []string `json:"scopes"`
			PKCES256              bool     `json:"pkce_s256"`
			External              bool     `json:"external"`
		} `json:"oauth"`
	} `json:"expect"`
}

var reMiAuth = regexp.MustCompile(`^/api/miauth/([0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12})/check$`)

// ours are the requests Detect can send; fediprobe's others (home page,
// IndieAuth metadata, NodeInfo, features) are left out of the comparison.
func ours(key string) bool {
	switch key {
	case "POST /api/notes/timeline", "POST /api/miauth/{uuid}/check", "GET /api/v1/timelines/home",
		"GET /.well-known/oauth-authorization-server", "GET /api/v2/instance":
		return true
	}
	return false
}

// TestFediprobeVectors runs fediprobe's server vectors through Detect and
// reads fediprobe's verdict as fedisum's: MiAuth when fediprobe recommends
// MiAuth; Mastodon OAuth with the same endpoints when the Mastodon API was
// found and the answer is settled; undetermined when fediprobe could not
// decide for a reason Detect also sees (not an IndieAuth probe, which
// Detect does not send); otherwise unsupported. Vectors with a previous
// record test fediprobe's Resolver cache and are skipped.
func TestFediprobeVectors(t *testing.T) {
	files, _ := filepath.Glob("testdata/fediprobe/vectors/*.json")
	if len(files) < 60 {
		t.Fatalf("only %d vectors", len(files))
	}
	ran := 0
	for _, f := range files {
		var v vector
		readJSON(t, f, &v)
		if len(v.Previous) > 0 && string(v.Previous) != "null" {
			continue
		}
		ran++
		t.Run(v.Name, func(t *testing.T) { runVector(t, v) })
	}
	t.Logf("%d of %d vectors run", ran, len(files))
}

func runVector(t *testing.T, v vector) {
	var mu sync.Mutex
	var got []string
	// Take the listener first so host is fixed before the handler can
	// run; the handler reads it from its own goroutine.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	host := ln.Addr().String()
	sub := func(s string) string { return strings.ReplaceAll(s, "{host}", host) }
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Method + " " + r.URL.Path
		if r.URL.RawQuery != "" {
			key += "?" + r.URL.RawQuery
		}
		if r.Method == http.MethodPost && reMiAuth.MatchString(r.URL.Path) {
			key = "POST /api/miauth/{uuid}/check"
		}
		mu.Lock()
		got = append(got, key)
		mu.Unlock()
		res, ok := v.Responses[key]
		if !ok {
			if v.Default == nil {
				http.NotFound(w, r)
				return
			}
			res = *v.Default
		}
		if res.NetworkError {
			hj, _ := w.(http.Hijacker)
			c, _, _ := hj.Hijack()
			c.Close()
			return
		}
		if res.ContentType != "" {
			w.Header().Set("Content-Type", res.ContentType)
		}
		if res.Location != "" {
			w.Header().Set("Location", sub(res.Location))
		}
		for k, x := range res.Headers {
			w.Header().Set(k, sub(x))
		}
		w.WriteHeader(res.Status)
		w.Write([]byte(sub(res.Body)))
	}))
	srv.Listener = ln
	srv.Start()
	defer srv.Close()
	hc := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if v.PrivateAddress && !v.Options["allow_private"] {
		hc = netguard.HTTPClient(5*time.Second, false) // the real guard, against loopback
	}
	d := &Detector{HTTP: hc, Scheme: "http", UserAgent: "fedisum-test"}
	res, err := d.Detect(context.Background(), host)
	// Close waits for in-flight handlers; snapshot got under the same
	// mutex the handler appends with. Detect can return (network
	// error) while a handler goroutine is still finishing.
	srv.Close()
	mu.Lock()
	gotReq := slices.Clone(got)
	mu.Unlock()
	e := v.Expect
	if e.Error != "" {
		if !errors.Is(err, ErrNonPublic) {
			t.Fatalf("err = %v, want non-public refusal", err)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	// fediprobe's verdict as fedisum's
	want := "unsupported"
	_, indie := e.Probes["indieauth"]
	oursUnknown := false
	for k, x := range e.Probes {
		if k != "indieauth" && k != "nodeinfo" && x == "unknown" {
			oursUnknown = true
		}
	}
	switch {
	case e.Auth == "miauth":
		want = MethodMiAuth
	case e.API == "mastodon" && !e.Undetermined:
		want = MethodMastodonOAuth
	case e.Undetermined && oursUnknown:
		want = "undetermined"
	}
	gotV := "unsupported"
	switch {
	case res.Method != "":
		gotV = res.Method
	case res.Undetermined:
		gotV = "undetermined"
	}
	if gotV != want {
		t.Fatalf("verdict %s, want %s (probes %v, fediprobe %+v)", gotV, want, res.Probes, e.Probes)
	}
	if res.API != e.API && !(indie && e.API == "") {
		t.Errorf("api %q, want %q", res.API, e.API)
	}
	if want == "undetermined" && res.Reason != e.Reason {
		t.Errorf("reason %q, want %q", res.Reason, e.Reason)
	}
	if res.RedirectTo != sub(e.RedirectTo) {
		t.Errorf("redirect_to %q, want %q", res.RedirectTo, sub(e.RedirectTo))
	}
	// also_mastodon probes the Mastodon side of a Misskey host too
	// (fediprobe's Secondary); Detect stops at the Misskey verdict.
	alsoOnly := func(k string) bool {
		return v.Options["also_mastodon"] && res.API == "misskey" && res.Probes[k] == ""
	}
	for k, x := range e.Probes {
		if ours(map[string]string{ProbeMisskeyHTL: "POST /api/notes/timeline", ProbeMiAuth: "POST /api/miauth/{uuid}/check",
			ProbeMastodonHTL: "GET /api/v1/timelines/home", ProbeOAuthMeta: "GET /.well-known/oauth-authorization-server",
			ProbeV2Instance: "GET /api/v2/instance"}[k]) && res.Probes[k] != x && !alsoOnly(k) {
			t.Errorf("probe %s = %q, want %q", k, res.Probes[k], x)
		}
	}
	for k := range res.Probes {
		if _, ok := e.Probes[k]; !ok {
			t.Errorf("probe %s sent, fediprobe did not", k)
		}
	}
	if !v.Options["features"] && !v.Options["also_mastodon"] {
		var wantReq []string
		for _, r := range e.Requests {
			if r == "GET /" {
				break // IndieAuth: the home page and what it points to
			}
			if ours(r) {
				wantReq = append(wantReq, r)
			}
		}
		if !slices.Equal(gotReq, wantReq) {
			t.Errorf("requests %v, want %v", gotReq, wantReq)
		}
	}
	if want == MethodMastodonOAuth && e.OAuth != nil {
		o, w := res.OAuth, e.OAuth
		if o.Source != w.Source || o.AuthorizationEndpoint != sub(w.AuthorizationEndpoint) || o.TokenEndpoint != sub(w.TokenEndpoint) ||
			o.RegistrationEndpoint != sub(w.RegistrationEndpoint) || o.PKCES256 != w.PKCES256 || o.External != w.External ||
			!slices.Equal(o.Scopes, w.Scopes) {
			t.Errorf("oauth %+v, want %+v", o, w)
		}
		if o.RevocationEndpoint == "" {
			t.Error("no revocation endpoint")
		}
	}
}

func readJSON(t *testing.T, path string, v any) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
}
