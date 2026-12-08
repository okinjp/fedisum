package web

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/pipeline"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// The user API (docs/API_DESIGN.md): read-only in stage 1. Authentication
// is a personal access token in the Authorization header only; cookies
// are ignored and query-string tokens are not accepted. There is no
// CORS: browsers are not a supported client.

// apiError is the JSON error shape: a stable code and a short message.
type apiError struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
	// State is set on summary_not_ready: the run's current state.
	State string `json:"state,omitempty"`
}

func writeAPIError(w http.ResponseWriter, status int, code, message string) {
	var e apiError
	e.Error.Code = code
	e.Error.Message = message
	writeAPIJSON(w, status, e)
}

func writeAPIJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Robots-Tag", "noindex, nofollow")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

// rateBucket is an in-process token bucket per key. The API is served by
// the serve process only, so no sharing between processes is needed; a
// restart resetting the buckets is acceptable. Its memory is bounded: at
// most bucketMaxKeys keys, those idle for bucketKeyTTL are dropped first,
// then the longest idle one.
type rateBucket struct {
	mu     sync.Mutex
	keys   map[string]*bucketState
	burst  float64
	perSec float64
}

type bucketState struct {
	tokens float64
	last   time.Time
}

// Bounds of a rateBucket's key table. An idle key is full again long
// before bucketKeyTTL (60 s at the slowest rate here), so dropping it
// changes nothing.
const (
	bucketMaxKeys = 10000
	bucketKeyTTL  = 10 * time.Minute
)

func newRateBucket(perMinute int) *rateBucket {
	return &rateBucket{keys: map[string]*bucketState{}, burst: float64(perMinute), perSec: float64(perMinute) / 60}
}

// allow takes one token from key's bucket; when empty it returns how
// long to wait for the next token.
func (b *rateBucket) allow(key string, now time.Time) (bool, time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	st, ok := b.keys[key]
	if !ok {
		if len(b.keys) >= bucketMaxKeys { // bound memory; stale keys go first
			var oldest string
			var oldestAt time.Time
			for k, v := range b.keys {
				if now.Sub(v.last) > bucketKeyTTL {
					delete(b.keys, k)
				} else if oldest == "" || v.last.Before(oldestAt) {
					oldest, oldestAt = k, v.last
				}
			}
			if len(b.keys) >= bucketMaxKeys {
				delete(b.keys, oldest)
			}
		}
		st = &bucketState{tokens: b.burst, last: now}
		b.keys[key] = st
	}
	st.tokens = math.Min(b.burst, st.tokens+now.Sub(st.last).Seconds()*b.perSec)
	st.last = now
	if st.tokens >= 1 {
		st.tokens--
		return true, 0
	}
	return false, time.Duration((1 - st.tokens) / b.perSec * float64(time.Second))
}

// size is the number of keys held (tests).
func (b *rateBucket) size() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.keys)
}

// apiAuth is the authenticated caller: the account and the token used.
type apiAuth struct {
	account *store.Account
	token   *store.APIToken
}

// apiBuckets are the server's rate limiters, created with the handler.
type apiBuckets struct {
	read     *rateBucket // 60/min per token and per account
	authFail *rateBucket // 20/min per IP
}

// authenticate checks the Bearer token and the read scope. On failure it
// writes the error and returns nil. Unknown, revoked and expired tokens
// all answer the same 401.
func (s *Server) authenticate(w http.ResponseWriter, r *http.Request) *apiAuth {
	now := time.Now()
	fail := func() *apiAuth {
		if ok, wait := s.api.authFail.allow(clientIP(r, s.Cfg.Web.ClientIPHeader), now); !ok {
			w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(wait.Seconds()))))
			writeAPIError(w, http.StatusTooManyRequests, "rate_limited", "リクエストが多すぎます。少し待ってからやり直してください")
			return nil
		}
		w.Header().Set("WWW-Authenticate", "Bearer")
		writeAPIError(w, http.StatusUnauthorized, "unauthorized", "API トークンが不正か、失効しています")
		return nil
	}
	h := r.Header.Get("Authorization")
	tok, ok := strings.CutPrefix(h, "Bearer ")
	if !ok || tok == "" || strings.ContainsAny(tok, " \t") {
		return fail()
	}
	sum := sha256.Sum256([]byte(tok))
	t, err := s.Store.APITokenByHash(r.Context(), hex.EncodeToString(sum[:]))
	if err != nil || !t.Active(store.Now()) {
		return fail()
	}
	if !t.HasScope("read") {
		writeAPIError(w, http.StatusForbidden, "forbidden", "このトークンには読み取りの権限がありません")
		return nil
	}
	a, err := s.Store.GetAccount(r.Context(), t.AccountID)
	if err != nil {
		return fail()
	}
	for _, key := range []string{"tok:" + t.ID, "acc:" + a.ID} {
		if ok, wait := s.api.read.allow(key, now); !ok {
			w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(wait.Seconds()))))
			writeAPIError(w, http.StatusTooManyRequests, "rate_limited", "リクエストが多すぎます。少し待ってからやり直してください")
			return nil
		}
	}
	// Last-used time, at most once a minute (store side), and never
	// while frozen: reads pass, writes do not.
	if m, err := s.readMaintenance(r.Context()); err != nil || !m.On {
		_ = s.Store.TouchAPIToken(r.Context(), t.ID)
	}
	return &apiAuth{account: a, token: t}
}

// apiNotFound answers unknown /api/ paths and wrong methods in JSON.
func (s *Server) apiNotFound(w http.ResponseWriter, r *http.Request) {
	known := r.URL.Path == "/api/v1/me" || r.URL.Path == "/api/v1/summaries" ||
		strings.HasPrefix(r.URL.Path, "/api/v1/summaries/")
	if known && r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		writeAPIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "このメソッドは使えません")
		return
	}
	writeAPIError(w, http.StatusNotFound, "not_found", "見つかりません")
}

type apiMe struct {
	Account   string `json:"account"`
	Host      string `json:"host"`
	Username  string `json:"username"`
	API       string `json:"api"`
	DailyHour *int   `json:"daily_hour"`
	// DailyTarget is the daily summary's target ("htl" / "ltl" / "both").
	DailyTarget string `json:"daily_target"`
	Quota       struct {
		Limit  *int    `json:"limit"`
		Used   int     `json:"used"`
		Left   *int    `json:"left"`
		NextAt *string `json:"next_at"`
	} `json:"quota"`
	ActiveRun *struct {
		State string `json:"state"`
		Since string `json:"since"`
		Until string `json:"until"`
	} `json:"active_run"`
	ResultDays int `json:"result_days"`
	Token      struct {
		Name    string   `json:"name"`
		Scopes  []string `json:"scopes"`
		Expires *string  `json:"expires"`
	} `json:"token"`
}

func (s *Server) apiMe(w http.ResponseWriter, r *http.Request) {
	auth := s.authenticate(w, r)
	if auth == nil {
		return
	}
	a := auth.account
	var me apiMe
	me.Account = "@" + a.Username + "@" + a.Host
	me.Host = a.Host
	me.Username = a.Username
	me.API = a.API
	if me.API == "" {
		me.API = store.APIMisskey
	}
	if a.DailyHour.Valid {
		h := int(a.DailyHour.Int64)
		me.DailyHour = &h
	}
	me.DailyTarget = pipeline.DailyTargetOf(a)
	lim := s.Limits()
	used, next, err := s.Store.QuotaUsage(r.Context(), store.OwnerKey(a.Host, a.RemoteUserID), lim.RunsPerDay)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "internal", "サーバー内部のエラーです")
		return
	}
	me.Quota.Used = used
	if lim.RunsPerDay > 0 {
		me.Quota.Limit = &lim.RunsPerDay
		left := max(lim.RunsPerDay-used, 0)
		me.Quota.Left = &left
		if next > 0 {
			n := rfc(next)
			me.Quota.NextAt = &n
		}
	}
	if run, err := s.Store.ActiveRun(r.Context(), a.ID); err == nil {
		me.ActiveRun = &struct {
			State string `json:"state"`
			Since string `json:"since"`
			Until string `json:"until"`
		}{State: run.State, Since: rfc(run.SinceMs), Until: rfc(run.UntilMs)}
	}
	me.ResultDays = s.resultDays()
	me.Token.Name = auth.token.Name
	me.Token.Scopes = strings.Fields(auth.token.Scopes)
	if auth.token.ExpiresMs.Valid {
		e := rfc(auth.token.ExpiresMs.Int64)
		me.Token.Expires = &e
	}
	writeAPIJSON(w, http.StatusOK, me)
}

// targetOf is a summary's target, from the result or the run row.
func targetOf(run *store.Run, res *pipeline.Result) string {
	if res != nil && res.Target != "" {
		return res.Target
	}
	if run.Target != "" {
		return run.Target
	}
	return store.TargetHTL
}

type apiSummaryItem struct {
	ID         string `json:"id"`
	Headline   string `json:"headline"`
	Since      string `json:"since"`
	Until      string `json:"until"`
	Made       string `json:"made"`
	Expires    string `json:"expires"`
	Daily      bool   `json:"daily"`
	Target     string `json:"target"`
	Fetched    int    `json:"fetched"`
	Summarized int    `json:"summarized"`
	URL        string `json:"url"`
}

// madeMs is when a summary was made (run finished; created while
// delivering), as on the summary page.
func madeMs(run *store.Run) int64 {
	if run.FinishedMs != 0 {
		return run.FinishedMs
	}
	return run.CreatedMs
}

func (s *Server) expiresMs(run *store.Run) int64 {
	end := run.FinishedMs
	if end == 0 {
		end = store.Now()
	}
	return end + int64(s.resultDays())*24*3600*1000
}

func encodeCursor(ms int64, id string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(ms, 10) + ":" + id))
}

func decodeCursor(c string) (int64, string, error) {
	b, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil {
		return 0, "", err
	}
	ms, id, ok := strings.Cut(string(b), ":")
	if !ok || id == "" {
		return 0, "", errors.New("bad cursor")
	}
	n, err := strconv.ParseInt(ms, 10, 64)
	if err != nil || n <= 0 {
		return 0, "", errors.New("bad cursor")
	}
	return n, id, nil
}

func (s *Server) apiSummaries(w http.ResponseWriter, r *http.Request) {
	auth := s.authenticate(w, r)
	if auth == nil {
		return
	}
	limit := 20
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			writeAPIError(w, http.StatusBadRequest, "invalid_request", "limit が不正です")
			return
		}
		limit = min(n, 50)
	}
	var cursorMs int64
	var cursorID string
	if c := r.URL.Query().Get("cursor"); c != "" {
		var err error
		if cursorMs, cursorID, err = decodeCursor(c); err != nil {
			writeAPIError(w, http.StatusBadRequest, "invalid_request", "cursor が不正です")
			return
		}
	}
	runs, err := s.Store.SummariesPage(r.Context(), auth.account.ID, cursorMs, cursorID, limit)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "internal", "サーバー内部のエラーです")
		return
	}
	var next *string
	if len(runs) > limit {
		runs = runs[:limit]
		last := runs[len(runs)-1]
		c := encodeCursor(last.CreatedMs, last.ID)
		next = &c
	}
	items := []apiSummaryItem{}
	for _, run := range runs {
		var res pipeline.Result
		if json.Unmarshal([]byte(run.ResultJSON.String), &res) != nil {
			continue
		}
		items = append(items, apiSummaryItem{
			ID: run.PublicID.String, Headline: res.Headline,
			Since: rfc(run.SinceMs), Until: rfc(run.UntilMs),
			Made: rfc(madeMs(run)), Expires: rfc(s.expiresMs(run)),
			Daily:      run.PeriodKind == store.PeriodDaily,
			Target:     targetOf(run, &res),
			Fetched:    res.Stats.Fetched,
			Summarized: res.Stats.Summarized,
			URL:        "/s/" + run.PublicID.String,
		})
	}
	writeAPIJSON(w, http.StatusOK, map[string]any{"summaries": items, "next_cursor": next})
}

func (s *Server) apiSummary(w http.ResponseWriter, r *http.Request) {
	auth := s.authenticate(w, r)
	if auth == nil {
		return
	}
	pid := r.PathValue("pid")
	run, err := s.Store.GetRunByPublicID(r.Context(), pid)
	if err != nil || !s.canView(r.Context(), auth.account, run) {
		// another account's id and a nonexistent id answer the same
		writeAPIError(w, http.StatusNotFound, "not_found", "まとめが見つかりません")
		return
	}
	if run.ResultExpired() {
		writeAPIError(w, http.StatusGone, "summary_expired", "このまとめは保持期限を過ぎて削除されました")
		return
	}
	if !run.ResultJSON.Valid {
		var e apiError
		e.Error.Code = "summary_not_ready"
		e.Error.Message = "まとめはまだできていません"
		e.State = run.State
		writeAPIJSON(w, http.StatusConflict, e)
		return
	}
	var res pipeline.Result
	if err := json.Unmarshal([]byte(run.ResultJSON.String), &res); err != nil {
		writeAPIError(w, http.StatusInternalServerError, "internal", "サーバー内部のエラーです")
		return
	}
	view := summaryView{Result: res, ExpiresMs: s.expiresMs(run), MadeMs: madeMs(run)}
	d := buildExport(&view)
	d.ID = pid
	// 雑まとめ only when the owner turned it on, as on the page
	if settingsOf(auth.account).Zatsu {
		d.Zatsu = res.Zatsu
		d.ZatsuShorts = res.ZatsuShorts
	}
	writeAPIJSON(w, http.StatusOK, d)
}
