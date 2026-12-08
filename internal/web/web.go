// Package web serves the login flow, the run trigger and the summary pages.
package web

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/config"
	"gitlab.com/okin-jp-group/fedisum/internal/mastodon"
	"gitlab.com/okin-jp-group/fedisum/internal/mfm"
	"gitlab.com/okin-jp-group/fedisum/internal/misskey"
	"gitlab.com/okin-jp-group/fedisum/internal/pipeline"
	"gitlab.com/okin-jp-group/fedisum/internal/secret"
	"gitlab.com/okin-jp-group/fedisum/internal/signin"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

//go:embed templates/*.html
var tmplFS embed.FS

// staticFS holds the logo and icons (the same mark: a wave narrowed into a
// short line, white on a purple-to-green tile). icon.png is also the MiAuth
// app icon when icon_url is unset.
//
//go:embed static
var staticFS embed.FS

// staticFiles maps public paths to embedded files and their types.
var staticFiles = map[string][2]string{
	"/favicon.ico":          {"static/favicon.ico", "image/x-icon"},
	"/logo.svg":             {"static/logo.svg", "image/svg+xml"},
	"/apple-touch-icon.png": {"static/apple-touch-icon.png", "image/png"},
	"/icon.png":             {"static/icon.png", "image/png"},
}

func serveStatic(w http.ResponseWriter, r *http.Request) {
	f, ok := staticFiles[r.URL.Path]
	if !ok {
		http.NotFound(w, r)
		return
	}
	b, err := staticFS.ReadFile(f[0])
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", f[1])
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.Write(b)
}

const (
	cookieName  = "fedisum_sess"  // signed login session id (web_sessions row)
	nextCookie  = "fedisum_next"  // signed "/s/{id}" to return to after MiAuth
	stateCookie = "fedisum_state" // signed MiAuth session: binds the callback to this browser
)

// Permissions asked through MiAuth. The user's token only reads: the summary
// arrives as a direct note from the bot (without a bot nobody is notified,
// and the summary is on the web page).
func Permissions() []string {
	return []string{"read:account"}
}

type Server struct {
	Cfg       *config.Config
	Store     *store.Store
	Box       *secret.Box
	NewClient func(host, token string) *misskey.Client
	// MiAuthBase overrides "https://{host}" in tests.
	MiAuthURL func(host, session string) string
	// MiAuthURLPerms is MiAuthURL with an explicit permission set
	// (the group linking login); nil = built from Cfg like the
	// default MiAuthURL, with the given permissions.
	MiAuthURLPerms func(host, session string, permissions []string) string
	Log            *slog.Logger
	// LimitsFunc returns the current run limits (serve: reloaded on
	// SIGHUP); nil = Cfg's values.
	LimitsFunc func() pipeline.Limits
	// BotUsername returns the bot account's username for /about ("" until
	// the bot has read it); nil = no bot link.
	BotUsername func() string
	// Detect probes how to sign a host's users in (nil: internal/signin
	// with the SSRF guard); tests replace it.
	Detect func(ctx context.Context, host string) (*signin.Result, error)
	// NewMastodon builds Mastodon API clients (nil: guarded, https).
	NewMastodon func(host, token string) *mastodon.Client
	// Notify sends the user a DM from the bot (nil without a bot): the
	// notice of a login from a new device.
	Notify func(ctx context.Context, acc *store.Account, text string) error
	api    *apiBuckets
	// loginLimit is POST /login's per-IP rate limit (loginPerMinute).
	loginLimit *rateBucket
	tmpl       *template.Template
	// tmplFrozen is tmpl with "frozen" true: pages rendered while the
	// server is frozen disable the buttons that change data.
	tmplFrozen *template.Template
	maint      maintCache
}

func (s *Server) Handler() http.Handler {
	funcs := template.FuncMap{
		"ms":       formatMs,
		"errlabel": errLabel,
		"stars":    func(n int) string { return strings.Repeat("●", n) + strings.Repeat("○", 5-n) },
		// md renders LLM text: Markdown reduced to plain text, **bold** kept (escaped HTML).
		"md": func(s string) template.HTML { return template.HTML(mfm.HTML(s)) },
		// recommended: the footer's "おすすめのサービス" (web.recommended,
		// http(s) URLs checked at startup)
		"recommended": func() []config.Link { return s.Cfg.Web.Recommended },
		// sourceURL: the footer's "source" link (web.source_url; empty = none)
		"sourceURL": func() string { return s.Cfg.Web.SourceURL },
		// relMe: <link rel="me"> targets in <head> (web.rel_me)
		"relMe": func() []string { return s.Cfg.Web.RelMe },
		// Cloudflare's Email Address Obfuscation rewrites acct strings
		// (@user@host) as "[email protected]" and our CSP blocks its decode
		// script; these markers exclude the page from it. html/template
		// drops comments written in templates, so they come from funcs.
		"emailoff": func() template.HTML { return "<!--email_off-->" },
		"emailon":  func() template.HTML { return "<!--/email_off-->" },
		// linkify: the maintenance message with its http(s) URLs as links
		"linkify": linkify,
		// frozen: whether the page is rendered while the server is frozen
		// (true only in tmplFrozen)
		"frozen": func() bool { return false },
	}
	s.tmpl = template.Must(template.New("").Funcs(funcs).ParseFS(tmplFS, "templates/*.html"))
	funcs["frozen"] = func() bool { return true }
	s.tmplFrozen = template.Must(template.New("").Funcs(funcs).ParseFS(tmplFS, "templates/*.html"))
	if s.NewClient == nil {
		allow := s.Cfg.AllowPrivateHosts
		s.NewClient = func(host, token string) *misskey.Client {
			return misskey.NewAllowPrivate(host, token, allow)
		}
	}
	if s.MiAuthURL == nil {
		s.MiAuthURL = func(host, session string) string {
			icon := s.Cfg.IconURL
			if icon == "" {
				icon = strings.TrimSuffix(s.Cfg.BaseURL, "/") + "/icon.png"
			}
			return misskey.MiAuthURL(host, session, s.Cfg.AppName, icon, strings.TrimSuffix(s.Cfg.BaseURL, "/")+"/callback", Permissions())
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.index)
	mux.HandleFunc("POST /login", s.login)
	mux.HandleFunc("GET /callback", s.callback)
	mux.HandleFunc("GET /oauth/callback", s.oauthCallback)
	mux.HandleFunc("GET /sessions", s.sessions)
	mux.HandleFunc("POST /sessions/end", s.endSession)
	mux.HandleFunc("POST /logout", s.logout)
	mux.HandleFunc("GET /group", s.groupPage)
	mux.HandleFunc("POST /group/link", s.groupLinkStart)
	mux.HandleFunc("POST /group/leave", s.groupLeave)
	mux.HandleFunc("POST /group/zatsu-settings", s.groupZatsuSettings)
	mux.HandleFunc("POST /group/daily", s.groupDailySettings)
	mux.HandleFunc("POST /group/member-targets", s.groupMemberTargets)
	mux.HandleFunc("POST /switch/instant", s.switchInstant)
	mux.HandleFunc("GET /switch", s.switchPage)
	mux.HandleFunc("POST /switch/remove", s.switchRemove)
	mux.HandleFunc("POST /unregister", s.unregister)
	mux.HandleFunc("POST /run", s.startRun)
	mux.HandleFunc("POST /daily", s.setDaily)
	mux.HandleFunc("POST /zatsu-settings", s.setZatsuSettings)
	mux.HandleFunc("POST /theme", s.setTheme)
	mux.HandleFunc("GET /run/{id}", s.runStatus)
	mux.HandleFunc("GET /s/{pid}", s.summary)
	mux.HandleFunc("GET /about", s.about)
	mux.HandleFunc("GET /tokens", s.tokensPage)
	mux.HandleFunc("POST /tokens", s.issueToken)
	mux.HandleFunc("POST /tokens/revoke", s.revokeToken)
	s.api = &apiBuckets{read: newRateBucket(60), authFail: newRateBucket(20)}
	s.loginLimit = newRateBucket(loginPerMinute)
	mux.HandleFunc("GET /api/v1/me", s.apiMe)
	mux.HandleFunc("GET /api/v1/summaries", s.apiSummaries)
	mux.HandleFunc("GET /api/v1/summaries/{pid}", s.apiSummary)
	mux.HandleFunc("/api/", s.apiNotFound)
	mux.HandleFunc("POST /s/{pid}/delete", s.deleteSummary)
	for path := range staticFiles {
		mux.HandleFunc("GET "+path, serveStatic)
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok")) })
	h := secure(s.frozen(mux), originOf(s.Cfg.BaseURL))
	if s.Cfg.Web.AccessLog != nil && *s.Cfg.Web.AccessLog && s.Log != nil {
		h = accessLog(h, s.Log, s.Cfg.Web.ClientIPHeader)
	}
	return h
}

func secure(h http.Handler, origin string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", "default-src 'none'; img-src 'self'; style-src 'unsafe-inline'; form-action 'self' https:; base-uri 'none'; frame-ancestors 'none'")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		// same-origin, not no-referrer: under no-referrer browsers send
		// "Origin: null" on POST (Fetch spec, serializing a request origin),
		// which the check below rejects. Other sites still get no referrer.
		w.Header().Set("Referrer-Policy", "same-origin")
		if r.Method == http.MethodPost && !strings.HasPrefix(r.URL.Path, "/api/") { // CSRF: same-origin POSTs only (the API uses Bearer tokens, no cookie)
			if o := r.Header.Get("Origin"); o != "" && !strings.EqualFold(o, origin) {
				// says what was expected: a base_url that does not match the
				// URL in the browser (behind a proxy, or a local test) is the
				// usual cause, and both values are public
				http.Error(w, fmt.Sprintf("bad origin: request from %q, base_url is %q", o, origin), http.StatusForbidden)
				return
			}
			if r.Header.Get("Sec-Fetch-Site") == "cross-site" {
				http.Error(w, "cross-site", http.StatusForbidden)
				return
			}
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Body != nil && r.Body != http.NoBody {
			// every form here is a few short fields (application/x-www-form-urlencoded);
			// a multipart body would be parsed with 32 MiB in memory and the
			// rest in temporary files, before any handler could refuse it
			if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt == "multipart/form-data" {
				http.Error(w, "multipart bodies are not accepted", http.StatusUnsupportedMediaType)
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
			if !strings.HasPrefix(r.URL.Path, "/api/") {
				// parse here, so a body over the limit is answered 413
				// instead of reading as an empty form in the handler
				if err := r.ParseForm(); err != nil {
					var mb *http.MaxBytesError
					if errors.As(err, &mb) {
						http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
						return
					}
					http.Error(w, "bad request body", http.StatusBadRequest)
					return
				}
			}
		}
		h.ServeHTTP(w, r)
	})
}

// maxBodyBytes caps a request body (forms; the API reads none): 64 KiB,
// far above any form here.
const maxBodyBytes = 64 << 10

// frozen answers requests that would change data with a 503 maintenance
// page while the server is frozen (fedisum freeze, spec §22.2): every POST
// except /theme (a cookie only) and /logout (deletes this server's login
// session, which export leaves behind anyway), and the MiAuth callback,
// which stores the account and a session. Pages can still be read. The
// flag is read from the database on every such request (no cache).
func (s *Server) frozen(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writes := (r.Method != http.MethodGet && r.Method != http.MethodHead && r.URL.Path != "/theme" && r.URL.Path != "/logout") || r.URL.Path == "/callback"
		if writes {
			if m, err := s.readMaintenance(r.Context()); err == nil && m.On {
				if strings.HasPrefix(r.URL.Path, "/api/") {
					w.Header().Set("Retry-After", "600")
					writeAPIError(w, http.StatusServiceUnavailable, "maintenance", "メンテナンス中です")
					return
				}
				s.maintenancePage(w, r)
				return
			}
		}
		h.ServeHTTP(w, r)
	})
}

// maintenancePage is the 503 answer to a change while frozen.
func (s *Server) maintenancePage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Retry-After", "600")
	s.renderStatus(w, r, http.StatusServiceUnavailable, "maintenance.html", nil)
}

func originOf(base string) string {
	u, err := url.Parse(base)
	if err != nil {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

func (s *Server) render(w http.ResponseWriter, r *http.Request, name string, data any) {
	s.renderStatus(w, r, http.StatusOK, name, data)
}

// account returns the logged-in account: the cookie carries a signed
// session id, and the session must still exist (logout deletes it) and be
// unexpired (session_days).
func (s *Server) account(r *http.Request) *store.Account {
	sid := s.sessionID(r)
	if sid == "" {
		return nil
	}
	id, err := s.Store.WebSession(r.Context(), sid)
	if err != nil {
		return nil
	}
	a, err := s.Store.GetAccount(r.Context(), id)
	if err != nil {
		return nil
	}
	return a
}

func (s *Server) sessionID(r *http.Request) string {
	c, err := r.Cookie(cookieName)
	if err != nil {
		return ""
	}
	sid, ok := s.Box.Verify(c.Value)
	if !ok {
		return ""
	}
	return sid
}

func (s *Server) sessionTTL() time.Duration {
	d := s.Cfg.SessionDays
	if d <= 0 {
		d = 30
	}
	return time.Duration(d) * 24 * time.Hour
}

func (s *Server) index(w http.ResponseWriter, r *http.Request) {
	next := r.URL.Query().Get("next")
	if !validNext(next) {
		next = ""
	}
	data := s.loggedOutData(r)
	data["Deleted"] = r.URL.Query().Get("deleted") == "1"
	data["Next"] = next
	if h := r.URL.Query().Get("host"); h != "" {
		data["Host"] = h
	}
	data["LoginError"] = loginErrors[r.URL.Query().Get("login_error")]
	if a := s.account(r); a != nil {
		if next != "" {
			http.Redirect(w, r, next, http.StatusSeeOther)
			return
		}
		s.attachSession(w, r, a)
		data["Account"] = a
		data["JustLoggedIn"] = r.URL.Query().Get("login") == "1"
		data["CSRF"] = s.csrfToken(r)
		if run, err := s.Store.ActiveRun(r.Context(), a.ID); err == nil {
			data["Active"] = run
		}
		data["Recent"] = s.recent(r, a)
		data["Hours"] = hours
		data["DailyHour"] = -1
		if a.DailyHour.Valid {
			data["DailyHour"] = int(a.DailyHour.Int64)
		}
		zst := settingsOf(a)
		data["DailyTarget"] = pipeline.DailyTargetOf(a)
		if r.URL.Query().Get("daily_error") == "quota" {
			data["DailyError"] = "残り回数が無いため、ホーム＋ローカルは選べません。回数が戻ってから選び直してください(今の設定のままです)。"
		}
		data["ZatsuOn"] = zst.Zatsu
		data["ZatsuMode"] = zst.ZatsuMode
		target := r.URL.Query().Get("target")
		if target != store.TargetHTL && target != store.TargetLTL && target != store.TargetBoth && target != store.TargetGroup {
			target = zst.LastTarget
		}
		// the group target exists only for members; the card
		// below is the way in
		data["GroupEnabled"] = s.groupEnabled()
		if g, members, err := s.Store.GroupOf(r.Context(), a.ID); s.groupEnabled() && err == nil {
			data["InGroup"] = true
			data["GroupMembers"] = len(members)
			data["GroupSources"] = pipeline.GroupSourceCount(members)
			data["GroupOwner"] = g.OwnerAccountID == a.ID
			data["GroupEstimate"] = groupEstimate(pipeline.GroupSourceCount(members))
		} else if target == store.TargetGroup {
			target = store.TargetHTL
		}
		if target != store.TargetLTL && target != store.TargetBoth && target != store.TargetGroup {
			target = store.TargetHTL
		}
		data["Target"] = target
		data["TZ"] = time.Now().Format("MST")
		data["BotDM"] = s.Cfg.Bot != nil
		lim := s.Limits()
		data["MaxDays"] = lim.MaxPeriodDays
		data["Now"] = time.Now().Format("2006-01-02T15:04")
		if lim.RunsPerDay > 0 {
			used, next, err := s.Store.QuotaUsage(r.Context(), store.OwnerKey(a.Host, a.RemoteUserID), lim.RunsPerDay)
			if err == nil {
				q := quotaView{Limit: lim.RunsPerDay, Used: min(used, lim.RunsPerDay), NextMs: next}
				q.Left = q.Limit - q.Used
				data["Quota"] = q
				// both takes two slots: with one left it cannot start
				data["BothBlocked"] = target == store.TargetBoth && q.Left < 2
				data["BothOneLeft"] = target == store.TargetBoth && q.Left == 1
				if n, ok := data["GroupSources"].(int); ok && target == store.TargetGroup {
					data["GroupBlocked"] = q.Left < n
				}
			}
		}
	}
	s.render(w, r, "index.html", data)
}

// loggedOutData is what the login form needs: the last login's host as
// the initial value.
func (s *Server) loggedOutData(r *http.Request) map[string]any {
	return map[string]any{"Account": nil, "AppName": s.Cfg.AppName, "Host": lastHost(r), "Next": "",
		"ResultDays": s.resultDays(), "BotDM": s.Cfg.Bot != nil}
}

// hours are the choices of the daily summary's time slot.
var hours = func() []int {
	h := make([]int, 24)
	for i := range h {
		h[i] = i
	}
	return h
}()

// recentItem is one line of the top page's list of kept summaries.
type recentItem struct {
	URL, Headline    string
	SinceMs, UntilMs int64
	Daily            bool // the daily summary; otherwise started by hand (page, period or mention)
	// TargetTag is the target's tag ("ローカル" / "ホーム＋ローカル" /
	// "グループ"); "" for the home timeline, which needs no tag.
	TargetTag string
}

// targetTag is a run target's short label; "" for htl.
func targetTag(target string) string {
	switch target {
	case store.TargetLTL:
		return "ローカル"
	case store.TargetBoth:
		return "ホーム＋ローカル"
	case store.TargetGroup:
		return "グループ"
	}
	return ""
}

// targetTagOf is targetTag with the sources in view: a group
// summary that read a local timeline says so in the list.
func targetTagOf(target string, sources []pipeline.SourceStat) string {
	if target == store.TargetGroup {
		for _, ss := range sources {
			if ss.Kind == store.SourceLTL {
				return "グループ・ローカル含む"
			}
		}
	}
	return targetTag(target)
}

// targetLabel is a run target's label for the summary page's meta list.
func targetLabel(target string) string {
	switch target {
	case store.TargetLTL:
		return "ローカルタイムライン"
	case store.TargetBoth:
		return "ホーム＋ローカル"
	case store.TargetGroup:
		return "グループ"
	}
	return "ホームタイムライン"
}

// recentLimit is how many kept summaries the top page lists.
const recentLimit = 30

func (s *Server) recent(r *http.Request, a *store.Account) []recentItem {
	runs, err := s.Store.RecentResults(r.Context(), a, recentLimit)
	if err != nil {
		return nil
	}
	out := make([]recentItem, 0, len(runs))
	for _, run := range runs {
		var res pipeline.Result
		if json.Unmarshal([]byte(run.ResultJSON.String), &res) != nil {
			continue
		}
		target := run.Target
		if res.Target != "" {
			target = res.Target
		}
		out = append(out, recentItem{URL: "/s/" + run.PublicID.String, Headline: res.Headline,
			SinceMs: run.SinceMs, UntilMs: run.UntilMs,
			Daily: run.PeriodKind == store.PeriodDaily, TargetTag: targetTagOf(target, res.Sources)})
	}
	return out
}

func (s *Server) allowed(host string) bool {
	if len(s.Cfg.AllowedHosts) == 0 {
		return true
	}
	for _, h := range s.Cfg.AllowedHosts {
		if strings.EqualFold(h, host) {
			return true
		}
	}
	return false
}

func (s *Server) secureCookies() bool { return strings.HasPrefix(s.Cfg.BaseURL, "https://") }

var reNext = regexp.MustCompile(`^/s/[A-Za-z0-9_-]{1,64}$`)

// validNext accepts only summary page paths (no open redirects).
func validNext(p string) bool { return reNext.MatchString(p) }

// csrfToken is the logged-in forms' token (unregister, sessions, switch): the session id signed with a
// purpose prefix, so it is valid only for this login session (on top of
// the Origin / Sec-Fetch-Site checks every POST passes).
func (s *Server) csrfToken(r *http.Request) string {
	sid := s.sessionID(r)
	if sid == "" {
		return ""
	}
	return s.Box.Sign("unregister:" + sid)
}

// unregister deletes the logged-in user's registration at once: the
// account with its token, every login session, and all their results and
// intermediate data (an unfinished run included). The bot's DMs stay on
// the Misskey servers; the page says how to delete them and the token.
func (s *Server) unregister(w http.ResponseWriter, r *http.Request) {
	a := s.account(r)
	if a == nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	v, ok := s.Box.Verify(r.FormValue("csrf"))
	if !ok || v != "unregister:"+s.sessionID(r) {
		http.Error(w, "フォームが古いか不正です。トップページから操作し直してください", http.StatusForbidden)
		return
	}
	if err := s.Store.DeleteAccount(r.Context(), a.ID); err != nil {
		s.Log.Error("unregister", "account", a.ID, "err", err)
		http.Error(w, "internal error", 500)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/", MaxAge: -1})
	s.render(w, r, "unregistered.html", map[string]any{"AppName": s.Cfg.AppName, "Host": a.Host})
}

func (s *Server) resultDays() int {
	if d := s.Cfg.Retention.ResultDays; d > 0 {
		return d
	}
	return 7
}

// Limits returns the current per-account run limits. A run's period is
// fixed when it starts; a later reload does not change it.
func (s *Server) Limits() pipeline.Limits {
	if s.LimitsFunc != nil {
		return s.LimitsFunc()
	}
	return pipeline.Limits{MaxPeriodDays: s.Cfg.MaxPeriodDays, RunsPerDay: s.Cfg.RunsPerDay}
}

// setDaily turns the daily summary on at the chosen hour or off, and
// sets its target (home / local / both). A both daily summary takes
// one extra slot of the daily cap, reserved here at setting time:
// with no slot free the setting is refused and the old mode (and
// hour) stays. Leaving both, or turning the daily summary off,
// releases the reservation.
func (s *Server) setDaily(w http.ResponseWriter, r *http.Request) {
	a := s.account(r)
	if a == nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	v, ok := s.Box.Verify(r.FormValue("csrf"))
	if !ok || v != "unregister:"+s.sessionID(r) {
		http.Error(w, "フォームが古いか不正です。トップページから操作し直してください", http.StatusForbidden)
		return
	}
	hour := -1
	if h := r.FormValue("hour"); h != "off" {
		n, err := strconv.Atoi(h)
		if err != nil || n < 0 || n > 23 {
			http.Error(w, "時間帯が不正です", http.StatusBadRequest)
			return
		}
		hour = n
	}
	target := r.FormValue("daily_target")
	if target != store.TargetLTL && target != store.TargetBoth {
		target = store.TargetHTL
	}
	owner := store.OwnerKey(a.Host, a.RemoteUserID)
	created := false
	// re-saving both while it is already on keeps the existing
	// hold (or the no-re-reserve marker of a failed day)
	alreadyBoth := pipeline.DailyTargetOf(a) == store.TargetBoth && a.DailyHour.Valid
	if hour >= 0 && target == store.TargetBoth && !alreadyBoth {
		var err error
		created, err = s.Store.AcquireDailyReserve(r.Context(), a.ID, owner, s.Limits().RunsPerDay)
		if errors.Is(err, store.ErrLimit) {
			http.Redirect(w, r, "/?daily_error=quota", http.StatusSeeOther)
			return
		}
		if err != nil {
			http.Error(w, "internal error", 500)
			return
		}
	}
	blob := map[string]json.RawMessage{}
	_ = json.Unmarshal([]byte(a.SettingsJSON), &blob)
	blob["daily_target"], _ = json.Marshal(target)
	out, _ := json.Marshal(blob)
	if err := s.Store.SetSettingsJSON(r.Context(), a.ID, string(out)); err != nil {
		if created {
			_ = s.Store.ReleaseDailyReserve(r.Context(), a.ID)
		}
		http.Error(w, "internal error", 500)
		return
	}
	if err := s.Store.SetDailyHour(r.Context(), a.ID, hour); err != nil {
		http.Error(w, "internal error", 500)
		return
	}
	if hour < 0 || target != store.TargetBoth {
		if err := s.Store.ReleaseDailyReserve(r.Context(), a.ID); err != nil {
			s.Log.Warn("release daily reserve", "account", a.ID, "err", err)
		}
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) startRun(w http.ResponseWriter, r *http.Request) {
	a := s.account(r)
	if a == nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	if !s.allowed(a.Host) { // allowed_hosts may have changed since registration
		http.Error(w, "このインスタンスでは、あなたのサーバーは許可されていません", http.StatusForbidden)
		return
	}
	lim := s.Limits()
	d, until, msg := parsePeriodForm(r.FormValue("since"), r.FormValue("until"), lim.MaxPeriodDays, time.Now())
	if msg != "" {
		http.Error(w, msg, http.StatusBadRequest)
		return
	}
	target := r.FormValue("target")
	if target != store.TargetLTL && target != store.TargetBoth && target != store.TargetGroup {
		target = store.TargetHTL
	}
	if target == store.TargetGroup && !s.groupEnabled() {
		http.Error(w, "このサーバーではグループ機能は無効です", http.StatusForbidden)
		return
	}
	run, _, created, err := pipeline.StartActive(r.Context(), s.Store, a, lim, nil, d, until, target)
	if err == nil && created {
		s.saveLastTarget(r, a, target)
	}
	if errors.Is(err, store.ErrFrozen) { // frozen after the middleware's check
		s.maintenancePage(w, r)
		return
	}
	if errors.Is(err, pipeline.ErrNoGroup) {
		http.Error(w, "グループに入っていないため、グループのまとめは作れません。グループ画面からアカウントを紐付けてください", http.StatusBadRequest)
		return
	}
	if errors.Is(err, pipeline.ErrLimit) {
		http.Error(w, pipeline.LimitMessage(err), http.StatusTooManyRequests)
		return
	}
	if err != nil {
		http.Error(w, "internal error", 500)
		return
	}
	http.Redirect(w, r, "/run/"+run.ID, http.StatusSeeOther)
}

// saveLastTarget remembers the target of a manual run that just
// started, as the top page's next initial selection. Best effort: a
// failure only loses the convenience.
func (s *Server) saveLastTarget(r *http.Request, a *store.Account, target string) {
	if settingsOf(a).LastTarget == target {
		return
	}
	blob := map[string]json.RawMessage{}
	_ = json.Unmarshal([]byte(a.SettingsJSON), &blob)
	blob["last_target"], _ = json.Marshal(target)
	out, _ := json.Marshal(blob)
	if err := s.Store.SetSettingsJSON(r.Context(), a.ID, string(out)); err != nil {
		s.Log.Warn("save last_target", "account", a.ID, "err", err)
	}
}

// quotaView is the top page's line on the daily run cap.
type quotaView struct {
	Limit, Used, Left int
	NextMs            int64 // when a run is accepted again, at the cap
}

// periodLayout is the value format of <input type="datetime-local">.
const periodLayout = "2006-01-02T15:04"

// parsePeriodForm reads the top page's "summarize a period" form: since and
// until in the server's time zone, until empty meaning now. Both empty is
// the plain "since the last summary" button (d = 0, until = 0). It returns
// the period length and end (Unix ms), or a message for the user.
func parsePeriodForm(sinceS, untilS string, maxDays int, now time.Time) (time.Duration, int64, string) {
	if sinceS == "" && untilS == "" {
		return 0, 0, ""
	}
	if sinceS == "" {
		return 0, 0, "開始日時を入れてください"
	}
	since, err := time.ParseInLocation(periodLayout, sinceS, time.Local)
	if err != nil {
		return 0, 0, "開始日時の形式が不正です"
	}
	until := now
	if untilS != "" {
		if until, err = time.ParseInLocation(periodLayout, untilS, time.Local); err != nil {
			return 0, 0, "終了日時の形式が不正です"
		}
		if until.After(now) {
			until = now
		}
	}
	if !since.Before(until) {
		return 0, 0, "開始日時は終了日時より前にしてください"
	}
	d := until.Sub(since)
	if maxDays > 0 && d > time.Duration(maxDays)*24*time.Hour {
		return 0, 0, fmt.Sprintf("期間は最長%d日です", maxDays)
	}
	return d, until.UnixMilli(), ""
}

// deleteSummary deletes one finished summary of the logged-in user at once
// (the run with its result). The bot's DM stays on the Misskey server, and
// the run still counts toward the daily cap.
func (s *Server) deleteSummary(w http.ResponseWriter, r *http.Request) {
	a := s.account(r)
	if a == nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	v, ok := s.Box.Verify(r.FormValue("csrf"))
	if !ok || v != "unregister:"+s.sessionID(r) {
		http.Error(w, "フォームが古いか不正です。トップページから操作し直してください", http.StatusForbidden)
		return
	}
	run, err := s.Store.GetRunByPublicID(r.Context(), r.PathValue("pid"))
	if err != nil || !s.owns(a, run) {
		http.NotFound(w, r)
		return
	}
	if r.FormValue("confirm") != "1" {
		http.Error(w, "削除の確認にチェックを入れてください(削除しても1日の実行回数は戻りません)", http.StatusBadRequest)
		return
	}
	if run.State != store.StateDone && run.State != store.StateFailed {
		http.Error(w, "送信中のまとめは削除できません。少し待ってからやり直してください", http.StatusConflict)
		return
	}
	if err := s.Store.DeleteRun(r.Context(), run.ID); err != nil {
		s.Log.Error("delete summary", "run", run.ID, "err", err)
		http.Error(w, "internal error", 500)
		return
	}
	http.Redirect(w, r, "/?deleted=1", http.StatusSeeOther)
}

// owns reports whether a is the account a run's summary belongs to.
func (s *Server) owns(a *store.Account, run *store.Run) bool {
	return a != nil && run.AccountID == a.ID
}

func (s *Server) runStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	a := s.account(r)
	run, err := s.Store.GetRun(r.Context(), r.PathValue("id"))
	if err != nil || a == nil || !s.canView(r.Context(), a, run) {
		http.NotFound(w, r)
		return
	}
	if (run.State == store.StateDone || run.State == store.StateDelivering) && run.PublicID.Valid {
		http.Redirect(w, r, "/s/"+run.PublicID.String, http.StatusSeeOther)
		return
	}
	s.render(w, r, "run.html", runView{Run: run, Notice: expiredNotice(s.maxRun()), BotDM: s.Cfg.Bot != nil})
}

// runView is /run/{id}: the run, and for a run cancelled for taking too
// long (store.ErrExpired) a notice saying so. Nobody is messaged about
// the cancellation; the recommended services are in the footer.
type runView struct {
	BotDM bool // delivered by bot DM (else a Misskey notification)
	*store.Run
	Notice string
}

// expiredNotice is /run's text for a run cancelled because it did not
// finish within maxRun (retention.max_run_hours): "1日" for 24 hours, "N日"
// for a multiple of 24, else "N時間".
func expiredNotice(maxRun time.Duration) string {
	if maxRun <= 0 {
		maxRun = store.DefaultMaxRun
	}
	h := int(maxRun.Hours())
	span := fmt.Sprintf("%d時間", h)
	if h > 0 && h%24 == 0 {
		span = fmt.Sprintf("%d日", h/24)
	}
	return "混み合っていたため、" + span + "たっても要約を作れず、取り消しました。もう一度お試しください。"
}

func (s *Server) maxRun() time.Duration {
	return time.Duration(s.Cfg.Retention.MaxRunHours) * time.Hour
}

type summaryView struct {
	pipeline.Result
	// TargetLabel is the meta list's 対象 row; MentionsOutside marks
	// the mentions section as outside the summarized target (ltl/both).
	TargetLabel     string
	MentionsOutside bool
	// FeedNote / TruncatedNote are the honest-range notes under the
	// counts (a feed that ended early; a local timeline cut at the cap).
	FeedNote      string
	TruncatedNote string
	// SourceNote is the per-source summarized counts (both/group);
	// PartialNote says a source failed; ThinnedNote says the run
	// was thinned by time buckets.
	SourceNote  string
	PartialNote string
	ThinnedNote string
	// GuaranteeNote says a source fell below its allocation
	// minimum and why that can happen (the guarantee is a floor
	// within what was fetched, not a promise to fetch deeper).
	GuaranteeNote string
	// GroupMembers is the member list of a group summary.
	GroupMembers string
	ExpiresMs    int64  // when retention deletes this result
	MadeMs       int64  // when the summary was made (run finished; created while delivering)
	DeleteURL    string // set when the viewer owns it and may delete it
	DownloadURL  string // "/s/{pid}": ?dl=md / ?dl=json download the page
	CSRF         string
	// 雑まとめ side card (see zatsu.go): shown only when the owner
	// turned it on; ZatsuMode is "long" (大盛り一杯) or "short" (小鉢三つ).
	ZatsuOn        bool
	ZatsuMode      string
	ZatsuHasShorts bool
	ZatsuItems     []zatsuItem
}

type gateView struct {
	AppName string
	Owner   string // "@user@host" the summary belongs to
	Host    string
	Next    string
	Other   string // the account logged in instead, if any
}

// formatMs is the templates' ms function: a Unix-ms time in local time.
func formatMs(ms int64) string {
	return time.UnixMilli(ms).In(time.Local).Format("2006-01-02 15:04")
}

// fillTargetView sets the summary page's target row and range notes
// from the result (falling back to the run row for old results).
func fillTargetView(view *summaryView, run *store.Run) {
	target := view.Target
	if target == "" && run != nil {
		target = run.Target
	}
	view.TargetLabel = targetLabel(target)
	view.MentionsOutside = target == store.TargetLTL || target == store.TargetBoth || target == store.TargetGroup
	// The feed ended inside the period: say from when it covers, in
	// the target's own words.
	if view.Stats.FeedFromMs > 0 {
		label := "ホーム"
		for _, ss := range view.Sources {
			if ss.FeedShort && ss.Label != "" {
				label = ss.Label
			}
		}
		view.FeedNote = label + "タイムラインに残っていなかったため含まれていません"
	}
	// A local timeline cut at the cap covers only its newest part:
	// say from when, instead of implying the whole period.
	for _, ss := range view.Sources {
		if ss.Truncated && ss.Kind == store.SourceLTL && ss.OldestMs > 0 {
			view.TruncatedNote = "ローカルは流量が多いため、" + formatMs(ss.OldestMs) + " 以降のノートだけが対象になっています"
		}
	}
	if len(view.Sources) > 1 {
		var parts []string
		for _, ss := range view.Sources {
			parts = append(parts, fmt.Sprintf("%s %d件", ss.Label, ss.Summarized))
		}
		view.SourceNote = strings.Join(parts, "・")
		if view.Stats.Deduped > 0 {
			view.SourceNote += fmt.Sprintf("、重複 %d件を除く", view.Stats.Deduped)
		}
	}
	var failed []string
	for _, ss := range view.Sources {
		if ss.Failed {
			failed = append(failed, ss.Label)
		}
	}
	if len(failed) > 0 {
		// partial success still uses its slots; say so plainly
		view.PartialNote = strings.Join(failed, "・") + "の取得に失敗したため、その分は含まれていません(途中まで読めた分は含まれます)。部分的に成功したまとめは、1日の実行回数を返却しません"
	}
	if target == store.TargetGroup {
		// "@a@x（ホーム＋ローカル）・@b@y（ローカル）": each
		// account with the timelines it brought
		var accts []string
		kinds := map[string][]string{}
		for _, ss := range view.Sources {
			if ss.Account == "" {
				continue
			}
			if _, ok := kinds[ss.Account]; !ok {
				accts = append(accts, ss.Account)
			}
			label := "ホーム"
			if ss.Kind == store.SourceLTL {
				label = "ローカル"
			}
			kinds[ss.Account] = append(kinds[ss.Account], label)
		}
		for i, acct := range accts {
			accts[i] = acct + "（" + strings.Join(kinds[acct], "＋") + "）"
		}
		view.GroupMembers = strings.Join(accts, "・")
	}
	if view.Stats.AllocatedOut > 0 {
		for _, ss := range view.Sources {
			if ss.Guarantee > 0 && !ss.Failed && ss.Summarized < ss.Guarantee {
				view.GuaranteeNote = fmt.Sprintf("%s は最低保証の%d件に届いていません(取得%d件・要約%d件)。保証は取得できた範囲での下限で、返信の連鎖を会話に畳むことや除外で会話単位の件数が減ると届かないことがあります",
					ss.Label, ss.Guarantee, ss.Fetched, ss.Summarized)
				break
			}
		}
	}
	if view.Stats.Thinned > 0 {
		view.ThinnedNote = fmt.Sprintf("流量が多いため、期間全体から時間で均して抽出したノートを対象にしています(%d件を省略)", view.Stats.Thinned)
	}
}

// summary renders /s/{public_id}. Every summary is owner-only; anyone else
// gets the gate page, and expiry is only revealed to the owner. Downloads go
// through the same check. Every summary page is sent with
// Cache-Control: private, no-store.
func (s *Server) summary(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Robots-Tag", "noindex, nofollow")
	pid := r.PathValue("pid")
	run, err := s.Store.GetRunByPublicID(r.Context(), pid)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	// Who the summary belongs to, for the gate page and the login form.
	owner, err := s.Store.GetAccount(r.Context(), run.AccountID)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	gate := gateView{AppName: s.Cfg.AppName,
		Owner: "@" + owner.Username + "@" + owner.Host, Host: owner.Host, Next: "/s/" + pid}
	a := s.account(r)
	if a == nil || !s.canView(r.Context(), a, run) {
		status := http.StatusUnauthorized
		if a != nil {
			gate.Other = "@" + a.Username + "@" + a.Host
			status = http.StatusForbidden
		}
		s.renderStatus(w, r, status, "gate.html", gate)
		return
	}
	if run.ResultExpired() {
		// the result's retention term passed: it is gone, say so (410)
		s.renderStatus(w, r, http.StatusGone, "expired.html", map[string]any{"AppName": s.Cfg.AppName, "Days": s.resultDays()})
		return
	}
	if !run.ResultJSON.Valid {
		http.NotFound(w, r)
		return
	}
	var res pipeline.Result
	if err := json.Unmarshal([]byte(run.ResultJSON.String), &res); err != nil {
		http.Error(w, "broken result", 500)
		return
	}
	view := summaryView{Result: res}
	fillTargetView(&view, run)
	end := run.FinishedMs
	if end == 0 {
		end = store.Now() // still delivering
	}
	view.ExpiresMs = end + int64(s.resultDays())*24*3600*1000
	view.MadeMs = run.FinishedMs
	if view.MadeMs == 0 {
		view.MadeMs = run.CreatedMs
	}
	if s.owns(a, run) && (run.State == store.StateDone || run.State == store.StateFailed) {
		view.DeleteURL = "/s/" + pid + "/delete"
		view.CSRF = s.csrfToken(r)
	}
	if dl := r.URL.Query().Get("dl"); dl != "" {
		if !writeExport(w, &view, dl) {
			http.Error(w, "unknown download format", http.StatusBadRequest)
		}
		return
	}
	s.fillZatsu(&view, r, run)
	view.DownloadURL = "/s/" + pid
	s.render(w, r, "summary.html", view)
}

// renderStatus renders a page with the visitor's theme on <html
// data-theme>. The pages share one head template that takes no data, so the
// attribute is put in after rendering rather than threaded through every
// page's view. While the server is frozen the page comes from tmplFrozen
// (change buttons disabled) and carries the maintenance banner.
func (s *Server) renderStatus(w http.ResponseWriter, r *http.Request, status int, name string, data any) {
	var buf bytes.Buffer
	m := s.maintenance(r)
	t := s.tmpl
	if m.On {
		t = s.tmplFrozen
	}
	if err := t.ExecuteTemplate(&buf, name, data); err != nil {
		s.Log.Error("template", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	page := bytes.Replace(buf.Bytes(), []byte(htmlOpen), []byte(`<html lang="ja" data-theme="`+themeOf(r)+`">`), 1)
	if m.On {
		page = s.withBanner(page, m)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	w.Write(page)
}

// errLabel turns a run's error/defer note into what the status page shows:
// a category, never provider or server error texts.
func errLabel(e string) string {
	switch {
	case e == "":
		return ""
	case e == store.ErrExpired:
		return "混み合っていたため、要約を作れないまま時間が過ぎたので取り消しました"
	case strings.Contains(e, "LLM budget"):
		return "要約に使うサービスの空きを待っています(自動で再開します)"
	case strings.Contains(e, "rate limited"):
		return "サーバーの混雑のため少し待っています(自動で再開します)"
	case strings.Contains(e, "user token rejected"):
		return "アクセストークンが拒否されました。ログインし直してください"
	case strings.Contains(e, "bot token rejected"):
		return "bot の設定に問題があります(運営者が確認します)"
	}
	return "一時的なエラーのため再試行しています"
}
