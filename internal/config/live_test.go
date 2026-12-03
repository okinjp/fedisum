package config

import (
	"bytes"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
)

func rewrite(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func loadLive(t *testing.T, body string) (*Live, *Config, string) {
	t.Helper()
	setSecret(t)
	t.Setenv("BOTTOK", "x")
	p := write(t, body)
	c, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	return NewLive(c), c, p
}

func TestReloadAppliesLimits(t *testing.T) {
	l, c, p := loadLive(t, minimal+`}`)
	if got := l.Limits(); got != (Limits{MaxPeriodDays: 7, RunsPerDay: 3}) {
		t.Fatalf("start: %+v", got)
	}
	rewrite(t, p, minimal+`,"max_period_days":14,"runs_per_day":5}`)
	res, err := l.Reload(p)
	if err != nil {
		t.Fatal(err)
	}
	if got := l.Limits(); got != (Limits{MaxPeriodDays: 14, RunsPerDay: 5}) {
		t.Errorf("after reload: %+v", got)
	}
	if !slices.Equal(res.Applied, []string{"max_period_days", "runs_per_day"}) || len(res.RestartNeeded) != 0 {
		t.Errorf("result: %+v", res)
	}
	if c.MaxPeriodDays != 7 { // the startup config is never written to
		t.Errorf("startup config changed: %d", c.MaxPeriodDays)
	}
	// back to the default by removing the key
	rewrite(t, p, minimal+`}`)
	if _, err := l.Reload(p); err != nil || l.Limits().MaxPeriodDays != 7 {
		t.Errorf("default again: %+v %v", l.Limits(), err)
	}
}

func TestReloadUnchanged(t *testing.T) {
	// defaults filled in on both sides, old ignored keys stay ignored
	l, _, p := loadLive(t, minimal+`,"bot":{"host":"bot.example","token_env":"BOTTOK"}}`)
	rewrite(t, p, minimal+`,"bot":{"host":"Bot.Example ","token_env":"BOTTOK","poll_sec":30},"retention":{"keep_raw_days":3}}`)
	res, err := l.Reload(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Applied) != 0 || len(res.RestartNeeded) != 0 {
		t.Errorf("nothing changed, got %+v", res)
	}
}

func TestReloadInvalidKeepsOld(t *testing.T) {
	l, _, p := loadLive(t, minimal+`,"max_period_days":10}`)
	for name, body := range map[string]string{
		"negative":       minimal + `,"max_period_days":-1}`,
		"broken json":    minimal + `,"max_period_days":3`,
		"wrong type":     minimal + `,"max_period_days":"3"}`,
		"no base_url":    `{"max_period_days":3,"providers":[{"name":"l","base_url":"http://127.0.0.1:1/v1","model":"m","local":true}]}`,
		"bad retention":  minimal + `,"max_period_days":3,"retention":{"excerpt_chars":1000}}`,
		"bad bot":        minimal + `,"max_period_days":3,"bot":{"host":"b"}}`,
		"bad recommends": minimal + `,"max_period_days":3,"web":{"recommended":[{"name":"x","url":"ftp://x"}]}}`,
	} {
		rewrite(t, p, body)
		if _, err := l.Reload(p); err == nil {
			t.Errorf("%s: want error", name)
		}
		if got := l.Limits().MaxPeriodDays; got != 10 {
			t.Errorf("%s: limits changed to %d", name, got)
		}
	}
	if _, err := l.Reload(p + ".missing"); err == nil || l.Limits().MaxPeriodDays != 10 {
		t.Errorf("missing file: %v %+v", err, l.Limits())
	}
	var buf bytes.Buffer
	rewrite(t, p, minimal+`,"max_period_days":-1}`)
	l.ReloadLogged(p, slog.New(slog.NewTextHandler(&buf, nil)))
	if out := buf.String(); !strings.Contains(out, "level=ERROR") || !strings.Contains(out, "keeping the current settings") {
		t.Errorf("error log: %s", out)
	}
}

func TestReloadRestartKeysIgnored(t *testing.T) {
	start := minimal + `,"listen":"127.0.0.1:8080","db":"a.db","bot":{"host":"bot.example","token_env":"BOTTOK"}}`
	l, c, p := loadLive(t, start)
	t.Setenv("OTHERTOK", "secret-token-value")
	changed := `{"base_url":"https://other.example","providers":[{"name":"l","base_url":"http://127.0.0.1:2/v1","model":"m","local":true}],` +
		`"listen":"0.0.0.0:9999","db":"secret-db-path.db","max_period_days":3,` +
		`"bot":{"host":"bot.example","token_env":"OTHERTOK","poll_sec":5},"retention":{"result_days":2}}`
	rewrite(t, p, changed)
	res, err := l.Reload(p)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"base_url", "bot.poll_sec", "bot.token_env", "db", "listen", "providers", "retention.result_days"}
	if !slices.Equal(res.RestartNeeded, want) {
		t.Errorf("restart keys: got %q want %q", res.RestartNeeded, want)
	}
	// the reloadable key still takes effect; the others do not
	if l.Limits().MaxPeriodDays != 3 || !slices.Equal(res.Applied, []string{"max_period_days"}) {
		t.Errorf("limits: %+v %+v", l.Limits(), res)
	}
	if c.Listen != "127.0.0.1:8080" || c.DB != "a.db" || c.BaseURL != "https://sum.example" || c.Bot.PollSec != 30 || c.Retention.ResultDays != 7 {
		t.Errorf("startup config changed: %+v", c)
	}
	// keys are compared with the startup config, so the warning repeats on
	// every reload until the restart
	if res2, _ := l.Reload(p); !slices.Equal(res2.RestartNeeded, want) {
		t.Errorf("second reload: %q", res2.RestartNeeded)
	}

	var buf bytes.Buffer
	l.ReloadLogged(p, slog.New(slog.NewTextHandler(&buf, nil)))
	out := buf.String()
	if !strings.Contains(out, "level=WARN") || !strings.Contains(out, "need a restart") || !strings.Contains(out, "listen") || !strings.Contains(out, "bot.token_env") {
		t.Errorf("warn log: %s", out)
	}
	for _, v := range []string{"0.0.0.0:9999", "secret-db-path", "other.example", "OTHERTOK", "secret-token-value", "127.0.0.1:2"} {
		if strings.Contains(out, v) {
			t.Errorf("log leaks value %q: %s", v, out)
		}
	}
}

func TestLiveConcurrent(t *testing.T) {
	l, _, p := loadLive(t, minimal+`}`)
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if lim := l.Limits(); lim.MaxPeriodDays != 7 && lim.MaxPeriodDays != 9 {
					t.Errorf("torn read: %+v", lim)
					return
				}
			}
		}()
	}
	for i := range 20 {
		d := "7"
		if i%2 == 0 {
			d = "9"
		}
		rewrite(t, p, minimal+`,"max_period_days":`+d+`}`)
		if _, err := l.Reload(p); err != nil {
			t.Error(err)
		}
	}
	close(stop)
	wg.Wait()
}
