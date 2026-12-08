package admin

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gitlab.com/okin-jp-group/fedisum/internal/config"
	"gitlab.com/okin-jp-group/fedisum/internal/misskey"
)

// fakeProvider serves /v1/models with the key "k-good" and counts every
// request; anything but GET /v1/models is an error (doctor never generates).
func fakeProvider(t *testing.T, models string) (*httptest.Server, *[]string) {
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Method+" "+r.URL.Path)
		if r.Method != http.MethodGet || r.URL.Path != "/v1/models" {
			t.Errorf("doctor sent %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer k-good" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Write([]byte(models))
	}))
	t.Cleanup(srv.Close)
	return srv, &seen
}

func TestDoctor(t *testing.T) {
	e := testEnv(t)
	ctx := context.Background()
	e.Check = &config.CheckReport{Path: "fedisum.json", Env: []config.EnvStatus{{Name: "MISTRAL_API_KEY", Role: "provider mistral api key", Set: true}}}

	// offline: no request
	d := BuildDoctor(ctx, e, false)
	render(t, d)
	if d.Level != OK || d.Online {
		t.Errorf("offline: %+v", d)
	}

	a, seenA := fakeProvider(t, `{"data":[{"id":"mistral-small-latest","deprecation":"2027-01-31","deprecation_replacement_model":"mistral-small-2"}]}`)
	b, seenB := fakeProvider(t, `{"data":[{"id":"other"}]}`)
	e.Cfg.Providers[0].BaseURL = a.URL + "/v1"
	e.Cfg.Providers[1].BaseURL = b.URL + "/v1"
	e.Cfg.Providers[1].APIKeyEnv = "GROQ_API_KEY"
	e.Cfg.AllowPrivateHosts = true // the fakes are on 127.0.0.1
	env := map[string]string{"MISTRAL_API_KEY": "k-good", "GROQ_API_KEY": "k-good", "FAKE_BOT_TOKEN": "good"}
	e.Getenv = func(k string) string { return env[k] }
	bot, _ := fakeMisskey(t)
	e.Cfg.Bot.Host, e.Cfg.Bot.Token, e.Cfg.Bot.TokenEnv = strings.TrimPrefix(bot.URL, "http://"), "good", "FAKE_BOT_TOKEN"
	e.NewBotClient = func(host, token string, allowPrivate bool) *misskey.Client {
		c := misskey.NewAllowPrivate(host, token, allowPrivate)
		c.Scheme = "http"
		return c
	}
	d = BuildDoctor(ctx, e, true)
	tb, jb := render(t, d)
	if strings.Contains(tb+jb, "k-good") {
		t.Errorf("key shown")
	}
	byName := map[string]Check{}
	for _, c := range d.Checks {
		byName[c.Name] = c
	}
	if c := byName["provider mistral"]; c.Level != Warn || !strings.Contains(c.Detail, "retires 2027-01-31") {
		t.Errorf("mistral: %+v", c)
	}
	if c := byName["provider groq"]; c.Level != Warn || !strings.Contains(c.Detail, "not in the model list") {
		t.Errorf("groq: %+v", c)
	}
	if c := byName["bot"]; c.Level != OK {
		t.Errorf("bot: %+v", c)
	}
	if len(*seenA) != 1 || len(*seenB) != 1 || d.ExitCode != 1 {
		t.Errorf("requests %v %v, exit %d", *seenA, *seenB, d.ExitCode)
	}

	// a missing key, a refused key, and netguard refusing loopback
	env["GROQ_API_KEY"] = ""
	env["MISTRAL_API_KEY"] = "k-bad"
	d = BuildDoctor(ctx, e, true)
	byName = map[string]Check{}
	for _, c := range d.Checks {
		byName[c.Name] = c
	}
	if c := byName["provider groq"]; c.Level != Crit || !strings.Contains(c.Detail, "GROQ_API_KEY is not set") {
		t.Errorf("groq unset: %+v", c)
	}
	if c := byName["provider mistral"]; c.Level != Crit || !strings.Contains(c.Detail, "refused the key in MISTRAL_API_KEY") {
		t.Errorf("mistral refused: %+v", c)
	}
	e.Cfg.AllowPrivateHosts = false
	env["MISTRAL_API_KEY"] = "k-good"
	before := len(*seenA)
	d = BuildDoctor(ctx, e, true)
	byName = map[string]Check{}
	for _, c := range d.Checks {
		byName[c.Name] = c
	}
	if c := byName["provider mistral"]; c.Level != Crit || !strings.Contains(c.Detail, "non-public") || len(*seenA) != before {
		t.Errorf("netguard: %+v", c)
	}
	// a "local" provider may be on a private address
	e.Cfg.Providers[0].Local = true
	d = BuildDoctor(ctx, e, true)
	for _, c := range d.Checks {
		if c.Name == "provider mistral" && c.Level == Crit {
			t.Errorf("local provider refused: %+v", c)
		}
	}
	if d.ExitCode != 2 {
		t.Errorf("exit %d", d.ExitCode)
	}
}
