package config

import (
	"encoding/base64"
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func write(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "c.json")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

const minimal = `{"base_url":"https://sum.example","providers":[{"name":"l","base_url":"http://127.0.0.1:1/v1","model":"m","local":true}]`

func setSecret(t *testing.T) {
	t.Setenv("FEDISUM_SECRET", base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32))))
}

func TestLoadDefaults(t *testing.T) {
	setSecret(t)
	t.Setenv("BOTTOK", "x")
	c, err := Load(write(t, minimal+`,"allowed_hosts":["Misskey.IO "],"bot":{"host":"Bot.Example","token_env":"BOTTOK"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if c.Listen != "127.0.0.1:8080" || c.DB != "fedisum.db" || c.AppName != "fedisum" || c.MaxNotes != 2000 || c.MaxPeriodDays != 7 ||
		c.RunsPerDay != 3 || !*c.IncludeHome || c.SessionDays != 30 || len(c.MasterKey) != 32 || c.AllowPrivateHosts {
		t.Errorf("defaults: %+v", c)
	}
	if w := c.Web.Recommended; len(w) != 1 || w[0].URL != "https://notestock.osa-p.net/" || w[0].Name != "notestock" || w[0].Description == "" {
		t.Errorf("web.recommended default: %+v", w)
	}
	if r := c.Retention; r.ResultDays != 7 || r.RunMetaDays != 30 || r.ExcerptChars != 40 {
		t.Errorf("retention defaults: %+v", r)
	}
	b := c.Bot
	if b.Host != "bot.example" || c.AllowedHosts[0] != "misskey.io" {
		t.Errorf("hosts must be lowercased: %q %q", b.Host, c.AllowedHosts)
	}
	if b.PollSec != 30 || b.MentionAge != 24*time.Hour || b.Token != "x" {
		t.Errorf("bot defaults: %+v", b)
	}
	if _, err := c.Chain(); err != nil {
		t.Errorf("chain: %v", err)
	}
}

func TestLoadValidation(t *testing.T) {
	setSecret(t)
	t.Setenv("BOTTOK", "x")
	for name, body := range map[string]string{
		"no base_url":   `{"providers":[{"name":"l","base_url":"http://x/v1","model":"m"}]}`,
		"no provider":   `{"base_url":"https://s"}`,
		"bad provider":  `{"base_url":"https://s","providers":[{"name":"","base_url":"","model":""}]}`,
		"bad json":      `{`,
		"negative":      minimal + `,"runs_per_day":-1}`,
		"bot no token":  minimal + `,"bot":{"host":"b"}}`,
		"bot env empty": minimal + `,"bot":{"host":"b","token_env":"NOPE_EMPTY"}}`,
		"bad age":       minimal + `,"bot":{"host":"b","token_env":"BOTTOK","max_mention_age":"soon"}}`,
		"excerpt > 100": minimal + `,"retention":{"excerpt_chars":101}}`,
		"excerpt < 0":   minimal + `,"retention":{"excerpt_chars":-1}}`,
		"result < 0":    minimal + `,"retention":{"result_days":-1}}`,
		"meta < result": minimal + `,"retention":{"result_days":10,"run_meta_days":5}}`,
		"max run < 0":   minimal + `,"retention":{"max_run_hours":-1}}`,
		"dup provider":  `{"base_url":"https://s","providers":[{"name":"a","base_url":"http://x/v1","model":"m"},{"name":"a","base_url":"http://y/v1","model":"m"}]}`,
	} {
		if _, err := Load(write(t, body)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := Load(filepath.Join(t.TempDir(), "missing.json")); err == nil {
		t.Error("missing file accepted")
	}
	// keep_raw_days (removed 2026-11-28) is accepted and ignored
	c, err := Load(write(t, minimal+`,"keep_raw_days":3,"retention":{"result_days":1,"run_meta_days":2,"excerpt_chars":100}}`))
	if err != nil || c.Retention != (Retention{ResultDays: 1, RunMetaDays: 2, ExcerptChars: 100, MaxRunHours: 24}) {
		t.Errorf("retention values: %v %+v", err, c)
	}
	// bot.passive / max_following / passive_lang (removed with passive mode)
	// are accepted and ignored; check reports them as legacy keys.
	c, err = Load(write(t, minimal+`,"include_home":false,"bot":{"host":"b","token_env":"BOTTOK","max_mention_age":"0s","passive":true,"max_following":10,"passive_lang":"en"}}`))
	if err != nil || *c.IncludeHome || c.Bot.MentionAge != 0 {
		t.Errorf("explicit values: %v %+v", err, c)
	}
}

func TestLoadSecret(t *testing.T) {
	p := write(t, minimal+`}`)
	t.Setenv("FEDISUM_SECRET", "")
	if _, err := Load(p); err == nil {
		t.Error("missing FEDISUM_SECRET accepted")
	}
	t.Setenv("FEDISUM_SECRET", base64.StdEncoding.EncodeToString([]byte("short")))
	if _, err := Load(p); err == nil {
		t.Error("short FEDISUM_SECRET accepted")
	}
	t.Setenv("FEDISUM_SECRET", "%%%")
	if _, err := Load(p); err == nil {
		t.Error("non-base64 FEDISUM_SECRET accepted")
	}
	k := func(c string) string { return base64.StdEncoding.EncodeToString([]byte(strings.Repeat(c, 32))) }
	t.Setenv("FEDISUM_SECRET", k("n"))
	t.Setenv("FEDISUM_SECRET_PREVIOUS", k("a")+", "+k("b")+",")
	if c, err := Load(p); err != nil || len(c.PreviousKeys) != 2 || string(c.PreviousKeys[1]) != strings.Repeat("b", 32) {
		t.Errorf("previous keys: %v", err)
	}
	t.Setenv("FEDISUM_SECRET_PREVIOUS", k("a")+",short")
	if _, err := Load(p); err == nil {
		t.Error("bad FEDISUM_SECRET_PREVIOUS accepted")
	}
}

func TestChainNeedsKeys(t *testing.T) {
	setSecret(t)
	c, err := Load(write(t, `{"base_url":"https://s","providers":[{"name":"r","base_url":"https://api.example/v1","model":"m","api_key_env":"NO_SUCH_KEY_ENV"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Chain(); err == nil {
		t.Error("empty key env accepted")
	}
}

func TestLocalWarnings(t *testing.T) {
	setSecret(t)
	c, err := Load(write(t, `{"base_url":"https://s","providers":[
	 {"name":"loop","base_url":"http://127.0.0.1:11434/v1","model":"m","local":true},
	 {"name":"lan","base_url":"http://192.168.1.5/v1","model":"m","local":true},
	 {"name":"name","base_url":"http://localhost:8000/v1","model":"m","local":true},
	 {"name":"resolves-private","base_url":"http://ollama:11434/v1","model":"m","local":true},
	 {"name":"public","base_url":"https://api.example.com/v1","model":"m","local":true},
	 {"name":"remote","base_url":"https://api.example.com/v1","model":"m"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	lookup := func(h string) ([]net.IP, error) {
		switch h {
		case "ollama":
			return []net.IP{net.ParseIP("172.18.0.2")}, nil
		case "api.example.com":
			return []net.IP{net.ParseIP("203.0.113.9")}, nil
		}
		return nil, errors.New("nxdomain")
	}
	w := c.LocalWarnings(lookup)
	if len(w) != 1 || !strings.Contains(w[0], "public") {
		t.Errorf("warnings: %v", w)
	}
	if w := c.LocalWarnings(nil); len(w) != 2 { // without lookup a bare name is reported
		t.Errorf("no lookup: %v", w)
	}
}

// The shipped example loads.
// log_level defaults to info, accepts the four levels, rejects others.
func TestLogLevel(t *testing.T) {
	setSecret(t)
	c, err := Load(write(t, minimal+`}`))
	if err != nil || c.LogLevel != "info" || c.SlogLevel() != slog.LevelInfo {
		t.Errorf("default: %+v %v", c, err)
	}
	c, err = Load(write(t, minimal+`,"log_level":"debug"}`))
	if err != nil || c.SlogLevel() != slog.LevelDebug {
		t.Errorf("debug: %+v %v", c, err)
	}
	if _, err := Load(write(t, minimal+`,"log_level":"verbose"}`)); err == nil || !strings.Contains(err.Error(), "log_level") {
		t.Errorf("verbose accepted: %v", err)
	}
}

func TestExampleConfig(t *testing.T) {
	setSecret(t)
	t.Setenv("FEDISUM_BOT_TOKEN", "x")
	t.Setenv("CLOUDFLARE_ACCOUNT_ID", "acct123")
	c, err := Load("../../fedisum.example.json")
	if err != nil {
		t.Fatal(err)
	}
	if c.Bot.MentionAge != 24*time.Hour || c.SessionDays != 30 || len(c.Providers) < 2 || len(c.Web.Recommended) != 1 || c.Web.Recommended[0] != DefaultRecommended()[0] {
		t.Errorf("example: %+v", c)
	}
}

// web.recommended: [] hides the section, a link replaces the default, and
// a link that is not http(s) stops the start.
func TestLoadRecommended(t *testing.T) {
	setSecret(t)
	c, err := Load(write(t, minimal+`,"web":{"recommended":[]}}`))
	if err != nil || c.Web.Recommended == nil || len(c.Web.Recommended) != 0 {
		t.Errorf("empty: %+v %v", c, err)
	}
	c, err = Load(write(t, minimal+`,"web":{"recommended":[{"name":"x","url":"http://x.example/a"}]}}`))
	if err != nil || len(c.Web.Recommended) != 1 || c.Web.Recommended[0].Name != "x" {
		t.Errorf("custom: %+v %v", c, err)
	}
	for _, u := range []string{"javascript:alert(1)", "ftp://x.example/", "//x.example/", "https://", "x.example", "", "https://u:p@x.example/", "https://x.example/%zz"} {
		if _, err := Load(write(t, minimal+`,"web":{"recommended":[{"name":"x","url":"`+u+`"}]}}`)); err == nil || !strings.Contains(err.Error(), "web.recommended[0]") {
			t.Errorf("%q accepted: %v", u, err)
		}
	}
	if _, err := Load(write(t, minimal+`,"web":{"recommended":[{"name":" ","url":"https://x.example/"}]}}`)); err == nil {
		t.Error("empty name accepted")
	}
}

func TestStages(t *testing.T) {
	t.Setenv("FEDISUM_SECRET", "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=")
	if _, err := Load(write(t, `{"base_url":"https://s","providers":[{"name":"l","base_url":"http://127.0.0.1:1/v1","model":"m","local":true,"stages":["map"]}]}`)); err == nil || !strings.Contains(err.Error(), "reduce") {
		t.Errorf("map-only chain accepted: %v", err)
	}
	if _, err := Load(write(t, `{"base_url":"https://s","providers":[{"name":"l","base_url":"http://127.0.0.1:1/v1","model":"m","local":true,"stages":["mapp"]}]}`)); err == nil {
		t.Error("unknown stage accepted")
	}
	b, _ := os.ReadFile("../../fedisum.example.json")
	t.Setenv("MISTRAL_API_KEY", "x")
	if _, err := Load(write(t, string(b))); err != nil && strings.Contains(err.Error(), "stage") {
		t.Errorf("example: %v", err)
	}
}

// web.source_url: empty is allowed (no link); otherwise http(s) only.
func TestLoadSourceURL(t *testing.T) {
	setSecret(t)
	if c, err := Load(write(t, minimal+`}`)); err != nil || c.Web.SourceURL != "" {
		t.Errorf("default: %+v %v", c, err)
	}
	if c, err := Load(write(t, minimal+`,"web":{"source_url":"https://git.example/x"}}`)); err != nil || c.Web.SourceURL != "https://git.example/x" {
		t.Errorf("set: %+v %v", c, err)
	}
	for _, u := range []string{"javascript:alert(1)", "x.example", "https://u:p@x.example/"} {
		if _, err := Load(write(t, minimal+`,"web":{"source_url":"`+u+`"}}`)); err == nil || !strings.Contains(err.Error(), "web.source_url") {
			t.Errorf("%q accepted: %v", u, err)
		}
	}
}

// web.rel_me: https only, at most MaxRelMe.
func TestLoadRelMe(t *testing.T) {
	setSecret(t)
	if c, err := Load(write(t, minimal+`,"web":{"rel_me":["https://mi.example/@fedisum"]}}`)); err != nil || len(c.Web.RelMe) != 1 {
		t.Errorf("set: %+v %v", c, err)
	}
	for _, u := range []string{"http://mi.example/@a", "javascript:alert(1)", "https://u:p@x.example/", "mi.example/@a"} {
		if _, err := Load(write(t, minimal+`,"web":{"rel_me":["`+u+`"]}}`)); err == nil || !strings.Contains(err.Error(), "web.rel_me") {
			t.Errorf("%q accepted: %v", u, err)
		}
	}
	many := `"https://a.example/@a"` + strings.Repeat(`,"https://a.example/@a"`, MaxRelMe)
	if _, err := Load(write(t, minimal+`,"web":{"rel_me":[`+many+`]}}`)); err == nil {
		t.Error("too many accepted")
	}
}

func TestAboutValidate(t *testing.T) {
	long := strings.Repeat("あ", MaxAboutText+1)
	links := make([]Link, MaxAboutLinks+1)
	for i := range links {
		links[i] = Link{Name: "a", URL: "https://a.example/"}
	}
	for _, c := range []struct {
		a  About
		ok bool
	}{
		{About{}, true},
		{About{Text: []string{"x"}, Operator: "op", Links: links[:MaxAboutLinks]}, true},
		{About{Text: []string{long}}, false},
		{About{Operator: "a\nb"}, false},
		{About{Links: links}, false},
		{About{Links: []Link{{Name: "x", URL: "javascript:alert(1)"}}}, false},
	} {
		if err := c.a.validate(); (err == nil) != c.ok {
			t.Errorf("%+v: err=%v", c.a, err)
		}
	}
}

// providers[].base_url ${VAR} expansion: the Cloudflare account id
// case, several placeholders, and a base_url without placeholders
// staying exactly as written.
func TestLoadBaseURLEnvExpand(t *testing.T) {
	setSecret(t)
	t.Setenv("CLOUDFLARE_ACCOUNT_ID", "acct123")
	t.Setenv("REGION", "eu")
	c, err := Load(write(t, `{"base_url":"https://s","providers":[
	 {"name":"cf-gemma","base_url":"https://api.cloudflare.com/client/v4/accounts/${CLOUDFLARE_ACCOUNT_ID}/ai/v1","model":"m"},
	 {"name":"two","base_url":"https://${REGION}.example/${REGION}/v1","model":"m"},
	 {"name":"plain","base_url":"https://api.example/v1","model":"m"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"https://api.cloudflare.com/client/v4/accounts/acct123/ai/v1",
		"https://eu.example/eu/v1",
		"https://api.example/v1",
	}
	for i, w := range want {
		if c.Providers[i].BaseURL != w {
			t.Errorf("provider %d base_url = %q, want %q", i, c.Providers[i].BaseURL, w)
		}
	}
	if got := c.DisplayBaseURL(0); !strings.Contains(got, "${CLOUDFLARE_ACCOUNT_ID}") || strings.Contains(got, "acct123") {
		t.Errorf("DisplayBaseURL must show the template, not the value: %q", got)
	}
	if got := c.DisplayBaseURL(2); got != want[2] {
		t.Errorf("DisplayBaseURL plain = %q", got)
	}
}

// An unset or empty variable refuses the start; a malformed
// placeholder is an error either way.
func TestLoadBaseURLEnvExpandErrors(t *testing.T) {
	setSecret(t)
	t.Setenv("EMPTY_VAR", "")
	for name, body := range map[string]string{
		"unset":       `{"base_url":"https://s","providers":[{"name":"cf","base_url":"https://x.example/${NO_SUCH_ACCOUNT_ID}/v1","model":"m"}]}`,
		"empty":       `{"base_url":"https://s","providers":[{"name":"cf","base_url":"https://x.example/${EMPTY_VAR}/v1","model":"m"}]}`,
		"empty name":  `{"base_url":"https://s","providers":[{"name":"cf","base_url":"https://x.example/${}/v1","model":"m"}]}`,
		"unclosed":    `{"base_url":"https://s","providers":[{"name":"cf","base_url":"https://x.example/${ACCT/v1","model":"m"}]}`,
		"digit first": `{"base_url":"https://s","providers":[{"name":"cf","base_url":"https://x.example/${1ACCT}/v1","model":"m"}]}`,
		"space":       `{"base_url":"https://s","providers":[{"name":"cf","base_url":"https://x.example/${ ACCT}/v1","model":"m"}]}`,
		"dash":        `{"base_url":"https://s","providers":[{"name":"cf","base_url":"https://x.example/${ACCT-ID}/v1","model":"m"}]}`,
	} {
		if _, err := Load(write(t, body)); err == nil || !strings.Contains(err.Error(), "base_url") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if _, err := Load(write(t, `{"base_url":"https://s","providers":[{"name":"cf","base_url":"https://x.example/${NO_SUCH_ACCOUNT_ID}/v1","model":"m"}]}`)); err == nil || !strings.Contains(err.Error(), "NO_SUCH_ACCOUNT_ID") {
		t.Errorf("unset must name the variable: %v", err)
	}
}
