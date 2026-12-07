package pipeline_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/llm"
	"gitlab.com/okin-jp-group/fedisum/internal/norm"
	"gitlab.com/okin-jp-group/fedisum/internal/pipeline"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// parLM is an OpenAI-compatible fake for the parallel map tests: per
// provider (/p/{name}) reply delays, queued failure statuses, and counts
// of requests in flight. Map replies name their topic after the chunk's
// first note, so the reduce input shows the order of the chunk results.
type parLM struct {
	mu       sync.Mutex
	delay    map[string]time.Duration
	fail     map[string][]int // statuses to answer next, per provider
	cur      map[string]int
	peak     map[string]int
	curAll   int
	peakAll  int
	starts   map[string][]time.Time
	calls    []llmCall
	reduceIn []string
}

func newParLM() *parLM {
	return &parLM{delay: map[string]time.Duration{}, fail: map[string][]int{}, cur: map[string]int{}, peak: map[string]int{}, starts: map[string][]time.Time{}}
}

var firstNum = regexp.MustCompile(`その(\d+)`)

func (f *parLM) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Messages []llm.Message `json:"messages"`
	}
	b, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(b, &req)
	prov := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/p/"), "/chat/completions")
	sys, user := req.Messages[0].Content, req.Messages[1].Content
	kind := kindOf(sys)
	f.mu.Lock()
	f.calls = append(f.calls, llmCall{prov, sys, user})
	f.starts[prov] = append(f.starts[prov], time.Now())
	f.cur[prov]++
	f.curAll++
	f.peak[prov] = max(f.peak[prov], f.cur[prov])
	f.peakAll = max(f.peakAll, f.curAll)
	status := 0
	if q := f.fail[prov]; len(q) > 0 {
		status, f.fail[prov] = q[0], q[1:]
	}
	if kind == "reduce" {
		f.reduceIn = append(f.reduceIn, user)
	}
	d := f.delay[prov]
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.cur[prov]--
		f.curAll--
		f.mu.Unlock()
	}()
	time.Sleep(d)
	if status != 0 {
		if status == 429 {
			w.Header().Set("Retry-After", "3600")
		}
		w.WriteHeader(status)
		fmt.Fprint(w, `{"error":"injected"}`)
		return
	}
	var content string
	if kind == "map" {
		ids := []string{}
		for _, m := range idRe.FindAllStringSubmatch(user, -1) {
			ids = append(ids, m[1])
		}
		num := "0"
		if m := firstNum.FindStringSubmatch(user); m != nil {
			num = m[1]
		}
		weight := len(num)%3 + 1
		j, _ := json.Marshal(map[string]any{"topics": []any{map[string]any{"title": "話題" + num, "summary": "要約" + num, "note_ids": ids, "weight": weight}}})
		content = string(j)
	} else {
		var in struct {
			Topics []struct {
				I     int    `json:"i"`
				Title string `json:"title"`
			} `json:"topics"`
		}
		_ = json.Unmarshal([]byte(user), &in)
		topics := []any{}
		for _, t := range in.Topics {
			topics = append(topics, map[string]any{"title": t.Title, "summary": "s", "from": []int{t.I}, "importance": 3})
		}
		j, _ := json.Marshal(map[string]any{"headline": "まとめ", "topics": topics})
		content = string(j)
	}
	json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": content}, "finish_reason": "stop"}}})
}

func (f *parLM) mapCalls(prov string) []llmCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []llmCall
	for _, c := range f.calls {
		if kindOf(c.system) == "map" && (prov == "" || c.provider == prov) {
			out = append(out, c)
		}
	}
	return out
}

// parEnv is a harness env whose providers talk to a parLM.
func parEnv(t *testing.T, lm *parLM, o envOpt, parallel int) *env {
	t.Helper()
	e := newEnv(t, o)
	s := httptest.NewServer(lm)
	t.Cleanup(s.Close)
	e.lmURL = s.URL
	e.eng = e.engine(e.st, o)
	e.eng.Opt.Parallel = parallel
	e.eng.Opt.MapStepWindow = 5 * time.Second
	return e
}

// Several providers get chunks at the same time; every note is summarized.
func TestParallelMapUsesProvidersAtOnce(t *testing.T) {
	lm := newParLM()
	var ps []llm.ProviderConfig
	for _, n := range []string{"a", "b", "c"} {
		ps = append(ps, llm.ProviderConfig{Name: n, Model: "m", RPM: 6000, MaxInputTokens: 1500})
		lm.delay[n] = 150 * time.Millisecond
	}
	e := parEnv(t, lm, envOpt{providers: ps}, 0)
	e.f.tl = notes(150, "n")
	e.botRun("r1", base.Add(-5*time.Hour), base, store.PeriodSinceLast)
	r := e.drive("r1", true)
	res := result(t, r)
	if r.State != store.StateDone || res.Stats.Summarized != 150 || res.Stats.ChunksFailed != 0 {
		t.Fatalf("state %s stats %+v", r.State, res.Stats)
	}
	if lm.peakAll < 2 {
		t.Errorf("no two map requests were in flight at once (peak %d)", lm.peakAll)
	}
	for _, n := range []string{"a", "b", "c"} {
		if len(lm.mapCalls(n)) == 0 {
			t.Errorf("provider %s got no chunk", n)
		}
	}
}

// With the same chunks, the parallel map gives the reduce step exactly the
// input the one-at-a-time map gives, and the same result.
func TestParallelSameAsSerial(t *testing.T) {
	run := func(parallel int) (string, []string, *parLM) {
		lm := newParLM()
		var ps []llm.ProviderConfig
		for i, n := range []string{"a", "b", "c"} {
			ps = append(ps, llm.ProviderConfig{Name: n, Model: "m", RPM: 6000, MaxInputTokens: 1500})
			lm.delay[n] = time.Duration(50*(3-i)) * time.Millisecond // later chunks may finish first
		}
		e := parEnv(t, lm, envOpt{providers: ps}, parallel)
		e.f.tl = notes(150, "n")
		e.botRun("r1", base.Add(-5*time.Hour), base, store.PeriodSinceLast)
		r := e.drive("r1", true)
		res := result(t, r)
		var topics []string
		for _, tp := range res.Topics {
			var ids []string
			for _, n := range tp.Notes {
				ids = append(ids, n.URL[strings.Index(n.URL, "/notes/"):]) // each env has its own server port
			}
			topics = append(topics, tp.Title+"|"+strings.Join(ids, ","))
		}
		if len(lm.reduceIn) != 1 {
			t.Fatalf("parallel %d: %d reduce calls", parallel, len(lm.reduceIn))
		}
		return lm.reduceIn[0], topics, lm
	}
	serialIn, serialTopics, slm := run(1)
	parIn, parTopics, plm := run(0)
	if slm.peakAll != 1 {
		t.Errorf("parallel: 1 had %d requests in flight", slm.peakAll)
	}
	if plm.peakAll < 2 {
		t.Errorf("parallel run never overlapped (peak %d)", plm.peakAll)
	}
	if len(slm.mapCalls("")) != len(plm.mapCalls("")) || len(slm.mapCalls("")) < 4 {
		t.Fatalf("map calls serial %d parallel %d", len(slm.mapCalls("")), len(plm.mapCalls("")))
	}
	if serialIn != parIn {
		t.Errorf("reduce input differs:\nserial   %s\nparallel %s", serialIn, parIn)
	}
	if strings.Join(serialTopics, "\n") != strings.Join(parTopics, "\n") {
		t.Errorf("results differ:\nserial   %v\nparallel %v", serialTopics, parTopics)
	}
}

// Chunks are sized for the first provider (head), not the smallest; while
// the big provider is busy a smaller one takes pieces split off the chunks,
// never more than fits it, and every note is still summarized once.
func TestAsymmetricSplit(t *testing.T) {
	lm := newParLM()
	lm.delay["big"] = 300 * time.Millisecond
	lm.delay["small"] = 30 * time.Millisecond
	ps := []llm.ProviderConfig{
		{Name: "big", Model: "m", RPM: 6000, MaxInputTokens: 4000, MaxOutputTokens: 3000},
		{Name: "small", Model: "m", RPM: 6000, MaxInputTokens: 1500, MaxOutputTokens: 1500, Stages: []string{llm.StageMap}},
	}
	e := parEnv(t, lm, envOpt{providers: ps}, 0)
	e.f.tl = notes(200, "n")
	e.botRun("r1", base.Add(-5*time.Hour), base, store.PeriodSinceLast)
	r := e.drive("r1", true)
	res := result(t, r)
	if r.State != store.StateDone || res.Stats.Summarized != 200 || res.Stats.ChunksFailed != 0 {
		t.Fatalf("state %s stats %+v", r.State, res.Stats)
	}
	small, big := lm.mapCalls("small"), lm.mapCalls("big")
	if len(small) == 0 || len(big) == 0 {
		t.Fatalf("calls big %d small %d", len(big), len(small))
	}
	maxBig := 0
	for _, c := range big {
		est := norm.EstimateTokens(c.user) + 900
		if est > 4000 {
			t.Errorf("big got %d tokens", est)
		}
		maxBig = max(maxBig, est)
	}
	if maxBig <= 1500 {
		t.Errorf("chunks were sized for the small provider (largest %d tokens)", maxBig)
	}
	for _, c := range small {
		if est := norm.EstimateTokens(c.user) + 900; est > 1500 {
			t.Errorf("small got %d tokens", est)
		}
		if n := len(idRe.FindAllString(c.user, -1)); n > pipeline.AutoChunkNotes(1500) {
			t.Errorf("small got %d notes", n)
		}
	}
	// every note went to exactly one successful map call
	seen := map[string]int{}
	for _, c := range lm.mapCalls("") {
		for _, m := range firstNumAll.FindAllStringSubmatch(c.user, -1) {
			seen[m[1]]++
		}
	}
	if len(seen) != 200 {
		t.Errorf("%d distinct notes mapped", len(seen))
	}
	for k, n := range seen {
		if n != 1 {
			t.Errorf("note %s mapped %d times", k, n)
		}
	}
}

var firstNumAll = regexp.MustCompile(`ノート その(\d+)`)

// Requests to one provider start no closer than its rpm allows, an
// unpaced (local) provider never has two at once, and the step never
// exceeds the fan-out.
func TestParallelRespectsLimits(t *testing.T) {
	lm := newParLM()
	lm.delay["l"] = 100 * time.Millisecond
	lm.delay["a"] = 20 * time.Millisecond
	lm.delay["b"] = 20 * time.Millisecond
	ps := []llm.ProviderConfig{
		{Name: "l", Model: "m", Local: true, MaxInputTokens: 1500},
		{Name: "a", Model: "m", RPM: 300, MaxInputTokens: 1500}, // 220 ms apart (200 ms at the limit, paced by 1.1)
		{Name: "b", Model: "m", RPM: 300, MaxInputTokens: 1500},
	}
	e := parEnv(t, lm, envOpt{providers: ps}, 0)
	e.f.tl = notes(200, "n")
	e.botRun("r1", base.Add(-5*time.Hour), base, store.PeriodSinceLast)
	r := e.drive("r1", false)
	if r.State != store.StateDone {
		t.Fatalf("state %s %s", r.State, r.Error.String)
	}
	if lm.peak["l"] > 1 {
		t.Errorf("local provider had %d requests at once", lm.peak["l"])
	}
	if lm.peakAll > llm.MaxFanout {
		t.Errorf("%d requests in flight", lm.peakAll)
	}
	for _, n := range []string{"a", "b"} {
		st := lm.starts[n]
		sort.Slice(st, func(i, j int) bool { return st[i].Before(st[j]) })
		for i := 1; i < len(st); i++ {
			if gap := st[i].Sub(st[i-1]); gap < 190*time.Millisecond {
				t.Errorf("provider %s: requests %d and %d only %v apart (rpm 300)", n, i-1, i, gap)
			}
		}
	}
	if len(lm.mapCalls("l")) == 0 || len(lm.mapCalls("a")) == 0 {
		t.Errorf("map calls l=%d a=%d", len(lm.mapCalls("l")), len(lm.mapCalls("a")))
	}
}

// A provider answering 429 is stopped (llm_state) and gets nothing more; one
// failing with 5xx is passed over for that chunk; the others finish the run.
func TestParallelFailuresRedistributed(t *testing.T) {
	lm := newParLM()
	lm.fail["a"] = []int{429}
	lm.fail["b"] = []int{500, 500}
	var ps []llm.ProviderConfig
	for _, n := range []string{"a", "b", "c"} {
		ps = append(ps, llm.ProviderConfig{Name: n, Model: "m", RPM: 6000, MaxInputTokens: 1500})
		lm.delay[n] = 50 * time.Millisecond
	}
	e := parEnv(t, lm, envOpt{providers: ps}, 0)
	e.f.tl = notes(150, "n")
	e.botRun("r1", base.Add(-5*time.Hour), base, store.PeriodSinceLast)
	r := e.drive("r1", true)
	res := result(t, r)
	if r.State != store.StateDone || res.Stats.Summarized != 150 || res.Stats.ChunksFailed != 0 {
		t.Fatalf("state %s stats %+v err %s", r.State, res.Stats, r.Error.String)
	}
	if n := len(lm.mapCalls("a")); n != 1 {
		t.Errorf("stopped provider got %d map calls", n)
	}
	st, err := e.st.LoadLLMState(e.ctx, "a")
	if err != nil || time.Until(time.UnixMilli(int64(st.Until*1000))) < 50*time.Minute {
		t.Errorf("429 not recorded: %+v %v", st, err)
	}
	if len(lm.mapCalls("b")) < 3 || len(lm.mapCalls("c")) == 0 {
		t.Errorf("b=%d c=%d", len(lm.mapCalls("b")), len(lm.mapCalls("c")))
	}
}

// Followers-only notes reach only the local provider, also with several
// requests in flight; chunks without them may go to the hosted provider.
func TestParallelRequireLocal(t *testing.T) {
	lm := newParLM()
	lm.delay["remote"] = 50 * time.Millisecond
	lm.delay["local"] = 50 * time.Millisecond
	ps := []llm.ProviderConfig{
		{Name: "remote", Model: "m", RPM: 6000, MaxInputTokens: 1500},
		{Name: "local", Model: "m", Local: true, MaxInputTokens: 1500},
	}
	e := parEnv(t, lm, envOpt{providers: ps, policy: norm.Policy{IncludeHome: true, IncludeFollowers: true}}, 0)
	tl := notes(150, "n")
	for i := 0; i < 5; i++ { // the newest notes (one chunk) are followers-only
		tl[i]["visibility"] = "followers"
		tl[i]["text"] = fmt.Sprintf("FOLLOWERSTEXT フォロワー限定 その%d", i)
	}
	e.f.tl = tl
	e.botRun("r1", base.Add(-5*time.Hour), base, store.PeriodSinceLast)
	r := e.drive("r1", true)
	if r.State != store.StateDone {
		t.Fatalf("state %s %s", r.State, r.Error.String)
	}
	saw := false
	for _, c := range lm.calls {
		if strings.Contains(c.user, "FOLLOWERSTEXT") {
			saw = true
			if c.provider != "local" {
				t.Errorf("followers-only note went to %s", c.provider)
			}
		}
		if kindOf(c.system) == "reduce" && c.provider != "local" {
			t.Errorf("reduce of a run with followers-only notes went to %s", c.provider)
		}
	}
	if !saw || len(lm.mapCalls("remote")) == 0 {
		t.Errorf("followers seen %v, remote map calls %d", saw, len(lm.mapCalls("remote")))
	}
}
