package bot

import (
	"context"
	"strings"
	"testing"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/secret"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// Registered (active) requesters can name the period in the mention too;
// without one the run covers "since the last summary".
func TestActiveMentionPeriod(t *testing.T) {
	ctx := context.Background()
	p := newPassiveEnv(t)
	box, _ := secret.New([]byte(strings.Repeat("s", 32)))
	enc, _ := box.Seal("tok")
	lastUntil := p.f.now.Add(-time.Hour).UnixMilli()
	for _, u := range []string{"dave", "erin", "gina"} {
		id, err := p.st.UpsertAccount(ctx, store.Account{ID: "acc-" + u, Host: p.b.Host, RemoteUserID: u, Username: u, TokenEnc: enc})
		if err != nil {
			t.Fatal(err)
		}
		_ = p.st.SetLastUntil(ctx, id, lastUntil)
	}
	p.f.mention("m600", "dave", "dave", "@sum 3時間分まとめて")
	p.f.mention("m601", "erin", "erin", "@sum まとめ")
	p.f.mention("m602", "gina", "gina", "@sum ３０日 まとめ")
	if _, err := p.b.Poll(ctx); err != nil {
		t.Fatal(err)
	}
	want := map[string]struct {
		acc string
		d   time.Duration
		ack string
	}{
		"m600": {"acc-dave", 3 * time.Hour, "直近3時間(指定)"},
		"m601": {"acc-erin", time.Hour, "まとめ始めました"},
		"m602": {"acc-gina", 7 * 24 * time.Hour, "直近7日(上限)"},
	}
	for _, post := range p.f.posts {
		w := want[post["replyId"].(string)]
		if !strings.Contains(post["text"].(string), w.ack) || strings.Contains(post["text"].(string), "簡易モード") {
			t.Errorf("%s ack: %q", post["replyId"], post["text"])
		}
	}
	for note, w := range want {
		run, err := p.st.ActiveRun(ctx, w.acc)
		if err != nil || run.Mode != store.ModeActive || run.ReplyNoteID.String != note {
			t.Fatalf("%s: %v %+v", note, err, run)
		}
		got := time.Duration(run.UntilMs-run.SinceMs) * time.Millisecond
		if d := got - w.d; d < -time.Second || d > time.Second {
			t.Errorf("%s period %v want %v", note, got, w.d)
		}
	}
}
