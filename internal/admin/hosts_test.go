package admin

import (
	"context"
	"testing"
	"time"
)

func TestHosts(t *testing.T) {
	e := testEnv(t)
	e.Cfg.AllowedHosts = []string{"mi.example", "new.example"}
	h, err := BuildHosts(context.Background(), e, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	tb, _ := render(t, h)
	if len(h.Hosts) != 3 {
		t.Fatalf("hosts:\n%s", tb)
	}
	mi, ms, nw := h.Hosts[0], h.Hosts[1], h.Hosts[2]
	if mi.Host != "mi.example" || mi.Misskey != 1 || mi.Passive != 1 || mi.Done != 1 || mi.Failed != 0 || !*mi.Allowed || *mi.ErrorRate != 0 {
		t.Errorf("mi: %+v", mi)
	}
	if ms.Host != "mstdn.example" || ms.Mastodon != 1 || ms.OAuthApp == nil || ms.Failed != 1 || *ms.ErrorRate != 1 || ms.TopError != "server_5xx" || *ms.Allowed {
		t.Errorf("mstdn: %+v", ms)
	}
	if nw.Host != "new.example" || nw.Misskey+nw.Mastodon+nw.Passive != 0 || nw.ErrorRate != nil {
		t.Errorf("new: %+v", nw)
	}
	e.Cfg.AllowedHosts = nil
	if h, _ = BuildHosts(context.Background(), e, 24*time.Hour); !h.AnyHost || h.Hosts[0].Allowed != nil {
		t.Errorf("any host: %+v", h)
	}
}
