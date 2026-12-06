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
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/config"
	"gitlab.com/okin-jp-group/fedisum/internal/mfm"
	"gitlab.com/okin-jp-group/fedisum/internal/misskey"
	"gitlab.com/okin-jp-group/fedisum/internal/mute"
	"gitlab.com/okin-jp-group/fedisum/internal/pipeline"
	"gitlab.com/okin-jp-group/fedisum/internal/secret"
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

// filterTTL is how long stored mute/block filters are used before the page
// reads them again with the user's token.
const filterTTL = 10 * time.Minute

// Permissions asked through MiAuth. With a bot account the summary arrives as
// a direct note from the bot, so the user's token only needs to read. With
// passive mode, the summary pages of passive runs are filtered by the user's
// own mutes and blocks, which need read:mutes (mutes and renote mutes),
// read:blocks and read:channels (channel mutes).
func Permissions(withBot, passive bool) []string {
	if !withBot {
		return []string{"read:account", "write:notifications"}
	}
	if passive {
		return []string{"read:account", "read:mutes", "read:blocks", "read:channels"}
	}
	return []string{"read:account"}
}

func (s *Server) passive() bool {
	return s.Cfg.Bot != nil && (s.Cfg.Bot.Passive == nil || *s.Cfg.Bot.Passive)
}

type Server struct {
	Cfg       *config.Config
	Store     *store.Store
	Box       *secret.Box
	NewClient func(host, token string) *misskey.Client
	// MiAuthBase overrides "https://{host}" in tests.
	MiAuthURL func(host, session string) string
	Log       *slog.Logger
	// LimitsFunc returns the current run limits (serve: reloaded on
	// SIGHUP); nil = Cfg's values.
	LimitsFunc func() pipeline.Limits
	// BotUsername returns the bot account's username for /about ("" until
	// the bot has read it); nil = no bot link.
	BotUsername func() string
	tmpl        *template.Template
	// tmplFrozen is tmpl with "frozen" true: pages rendered while the
	// server is frozen disable the buttons that change data.
	tmplFrozen *template.Template
	maint      maintCache
}

func (s *Server) Handler() http.Handler {
	funcs := template.FuncMap{
		"ms":       func(ms int64) string { return time.UnixMilli(ms).In(time.Local).Format("2006-01-02 15:04") },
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
		s.NewClient = misskey.New
	}
	if s.MiAuthURL == nil {
		s.MiAuthURL = func(host, session string) string {
			icon := s.Cfg.IconURL
			if icon == "" {
				icon = strings.TrimSuffix(s.Cfg.BaseURL, "/") + "/icon.png"
			}
			return misskey.MiAuthURL(host, session, s.Cfg.AppName, icon, strings.TrimSuffix(s.Cfg.BaseURL, "/")+"/callback", Permissions(s.Cfg.Bot != nil, s.passive()))
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.index)
	mux.HandleFunc("POST /login", s.login)
	mux.HandleFunc("GET /callback", s.callback)
	mux.HandleFunc("POST /logout", s.logout)
	mux.HandleFunc("POST /unregister", s.unregister)
	mux.HandleFunc("POST /run", s.startRun)
	mux.HandleFunc("POST /daily", s.setDaily)
	mux.HandleFunc("POST /zatsu-settings", s.setZatsuSettings)
	mux.HandleFunc("POST /theme", s.setTheme)
	mux.HandleFunc("GET /run/{id}", s.runStatus)
	mux.HandleFunc("GET /s/{pid}", s.summary)
	mux.HandleFunc("GET /about", s.about)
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
		if r.Method == http.MethodPost { // CSRF: same-origin POSTs only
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
		h.ServeHTTP(w, r)
	})
}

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
	data := map[string]any{"Deleted": r.URL.Query().Get("deleted") == "1", "Account": nil, "AppName": s.Cfg.AppName, "Host": r.URL.Query().Get("host"), "Next": next, "Passive": s.passive(),
		"ResultDays": s.resultDays()}
	if a := s.account(r); a != nil {
		if next != "" {
			http.Redirect(w, r, next, http.StatusSeeOther)
			return
		}
		data["Account"] = a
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
		data["ZatsuOn"] = zst.Zatsu
		data["ZatsuMode"] = zst.ZatsuMode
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
			}
		}
	}
	s.render(w, r, "index.html", data)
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
	Passive          bool
	Daily            bool // the daily summary; otherwise started by hand (page, period or mention)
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
		out = append(out, recentItem{URL: "/s/" + run.PublicID.String, Headline: res.Headline,
			SinceMs: run.SinceMs, UntilMs: run.UntilMs, Passive: run.Mode == store.ModePassive,
			Daily: run.PeriodKind == store.PeriodDaily})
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

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	host, err := misskey.NormalizeHost(r.FormValue("host"))
	if err != nil || !s.allowed(host) {
		http.Error(w, "サーバー名が不正か、このインスタンスでは許可されていません", http.StatusBadRequest)
		return
	}
	session := secret.RandomID(18)
	if err := s.Store.PutSession(r.Context(), session, host); err != nil {
		http.Error(w, "internal error", 500)
		return
	}
	if next := r.FormValue("next"); validNext(next) {
		http.SetCookie(w, &http.Cookie{Name: nextCookie, Value: s.Box.Sign(next), Path: "/", HttpOnly: true, Secure: s.secureCookies(), SameSite: http.SameSiteLaxMode, MaxAge: 15 * 60})
	}
	// Login CSRF: the callback must come back to the browser that started
	// this MiAuth session (SameSite=Lax cookies ride on the top-level GET
	// redirect from the Misskey server).
	http.SetCookie(w, &http.Cookie{Name: stateCookie, Value: s.Box.Sign(session), Path: "/callback", HttpOnly: true, Secure: s.secureCookies(), SameSite: http.SameSiteLaxMode, MaxAge: 15 * 60})
	http.Redirect(w, r, s.MiAuthURL(host, session), http.StatusSeeOther)
}

func (s *Server) callback(w http.ResponseWriter, r *http.Request) {
	session := r.URL.Query().Get("session")
	c, err := r.Cookie(stateCookie)
	if err != nil {
		http.Error(w, "このブラウザで始めたログインではありません。もう一度ログインしてください", http.StatusBadRequest)
		return
	}
	if v, ok := s.Box.Verify(c.Value); !ok || v != session {
		http.Error(w, "このブラウザで始めたログインではありません。もう一度ログインしてください", http.StatusBadRequest)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: stateCookie, Value: "", Path: "/callback", MaxAge: -1})
	host, err := s.Store.TakeSession(r.Context(), session)
	if err != nil {
		http.Error(w, "セッションが無効か期限切れです", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	res, err := s.NewClient(host, "").MiAuthCheck(ctx, session)
	if err != nil {
		http.Error(w, "認可を確認できませんでした", http.StatusBadGateway)
		return
	}
	enc, err := s.Box.Seal(res.Token)
	if err != nil {
		http.Error(w, "internal error", 500)
		return
	}
	id, err := s.Store.UpsertAccount(r.Context(), store.Account{ID: secret.RandomID(12), Host: host, RemoteUserID: res.User.ID, Username: res.User.Username, TokenEnc: enc})
	if err != nil {
		http.Error(w, "internal error", 500)
		return
	}
	// Read the user's mutes and blocks now, so a passive summary page can be
	// filtered right away. Best effort: the page retries when it is viewed.
	if acc, err := s.Store.GetAccount(r.Context(), id); err == nil && s.passive() {
		fctx, fcancel := context.WithTimeout(r.Context(), 20*time.Second)
		if _, err := s.fetchFilters(fctx, acc); err != nil {
			s.Log.Warn("filters at registration", "account", id, "err", err)
		}
		fcancel()
	}
	sid := secret.RandomID(24)
	if err := s.Store.CreateWebSession(r.Context(), sid, id, s.sessionTTL()); err != nil {
		http.Error(w, "internal error", 500)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: s.Box.Sign(sid), Path: "/", HttpOnly: true, Secure: s.secureCookies(), SameSite: http.SameSiteLaxMode, MaxAge: int(s.sessionTTL() / time.Second)})
	dest := "/"
	if c, err := r.Cookie(nextCookie); err == nil {
		if v, ok := s.Box.Verify(c.Value); ok && validNext(v) {
			dest = v
		}
		http.SetCookie(w, &http.Cookie{Name: nextCookie, Value: "", Path: "/", MaxAge: -1})
	}
	http.Redirect(w, r, dest, http.StatusSeeOther)
}

func (s *Server) secureCookies() bool { return strings.HasPrefix(s.Cfg.BaseURL, "https://") }

var reNext = regexp.MustCompile(`^/s/[A-Za-z0-9_-]{1,64}$`)

// validNext accepts only summary page paths (no open redirects).
func validNext(p string) bool { return reNext.MatchString(p) }

// logout revokes the session on the server (a copied cookie stops working
// too) and clears the cookie.
func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if sid := s.sessionID(r); sid != "" {
		if err := s.Store.DeleteWebSession(r.Context(), sid); err != nil {
			s.Log.Warn("logout", "err", err)
		}
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/", MaxAge: -1})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// csrfToken is the unregister form's token: the session id signed with a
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
// account with its token and mute filters, every login session, all their
// results and intermediate data (an unfinished run included), and the
// passive (no-registration) runs of the same account. The bot's DMs stay on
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
	if _, err := s.Store.DeletePassiveUserByAcct(r.Context(), a.Host, a.Username); err != nil {
		s.Log.Error("unregister: passive runs", "account", a.ID, "err", err)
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

// setDaily turns the daily summary on at the chosen hour or off.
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
	if err := s.Store.SetDailyHour(r.Context(), a.ID, hour); err != nil {
		http.Error(w, "internal error", 500)
		return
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
	run, _, _, err := pipeline.StartActive(r.Context(), s.Store, a, lim, nil, d, until)
	if errors.Is(err, store.ErrFrozen) { // frozen after the middleware's check
		s.maintenancePage(w, r)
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
	if err != nil || !s.owns(r.Context(), a, run) {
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

// owns reports whether a is the user a run's summary belongs to: the
// account itself for an active run, the same @user@host for a passive one.
func (s *Server) owns(ctx context.Context, a *store.Account, run *store.Run) bool {
	if run.Mode == store.ModePassive {
		u, err := s.Store.GetPassiveUser(ctx, run.AccountID)
		return err == nil && strings.EqualFold(a.Host, u.Host) && strings.EqualFold(a.Username, u.Username)
	}
	return run.AccountID == a.ID
}

func (s *Server) runStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	a := s.account(r)
	run, err := s.Store.GetRun(r.Context(), r.PathValue("id"))
	if err != nil || a == nil || run.AccountID != a.ID {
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
	NoChannels bool // the token cannot read channel mutes (registered before read:channels)
	pipeline.Result
	Passive      bool
	CoverageLine string
	HiddenNotes  int
	HiddenTopics int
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
	Active  bool // an active summary with followers-only notes (not a passive one)
	AppName string
	Owner   string // "@user@host" the summary belongs to
	Host    string
	Next    string
	Other   string // the account logged in instead, if any
	Reauth  bool   // logged in, but the token cannot read mutes/blocks
	Revoked bool   // the token was revoked (401): the registration was deleted
}

// summary renders /s/{public_id}. Active runs: anyone with the secret URL,
// unless followers-only notes were summarized (local LLM): then only the
// owner, logged in. Passive runs: only the requester, logged in through
// MiAuth, with their own mutes, blocks and muted words applied to the note
// lists. Every summary page is sent with Cache-Control: private, no-store.
func (s *Server) summary(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Robots-Tag", "noindex, nofollow")
	pid := r.PathValue("pid")
	run, err := s.Store.GetRunByPublicID(r.Context(), pid)
	if err == nil && run.ResultExpired() {
		// the result's retention term passed: it is gone, say so (410)
		s.renderStatus(w, r, http.StatusGone, "expired.html", map[string]any{"AppName": s.Cfg.AppName, "Days": s.resultDays()})
		return
	}
	if err != nil || !run.ResultJSON.Valid {
		http.NotFound(w, r)
		return
	}
	var res pipeline.Result
	if err := json.Unmarshal([]byte(run.ResultJSON.String), &res); err != nil {
		http.Error(w, "broken result", 500)
		return
	}
	view := summaryView{Result: res}
	end := run.FinishedMs
	if end == 0 {
		end = store.Now() // still delivering
	}
	view.ExpiresMs = end + int64(s.resultDays())*24*3600*1000
	view.MadeMs = run.FinishedMs
	if view.MadeMs == 0 {
		view.MadeMs = run.CreatedMs
	}
	if run.Mode != store.ModePassive && s.privateResult(&res) {
		owner, err := s.Store.GetAccount(r.Context(), run.AccountID)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		gate := gateView{Active: true, AppName: s.Cfg.AppName, Owner: "@" + owner.Username + "@" + owner.Host, Host: owner.Host, Next: "/s/" + pid}
		if a := s.account(r); a == nil || a.ID != owner.ID {
			status := http.StatusUnauthorized
			if a != nil {
				gate.Other = "@" + a.Username + "@" + a.Host
				status = http.StatusForbidden
			}
			s.renderStatus(w, r, status, "gate.html", gate)
			return
		}
	}
	if run.Mode == store.ModePassive {
		u, err := s.Store.GetPassiveUser(r.Context(), run.AccountID)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		gate := gateView{AppName: s.Cfg.AppName, Owner: "@" + u.Username + "@" + u.Host, Host: u.Host, Next: "/s/" + pid}
		a := s.account(r)
		if a == nil || !strings.EqualFold(a.Host, u.Host) || !strings.EqualFold(a.Username, u.Username) {
			status := http.StatusUnauthorized
			if a != nil {
				gate.Other = "@" + a.Username + "@" + a.Host
				status = http.StatusForbidden
			}
			s.renderStatus(w, r, status, "gate.html", gate)
			return
		}
		f, err := s.filters(r.Context(), a)
		if err != nil {
			if misskey.IsTokenRevoked(err) {
				// a revoked token ends the registration (spec "保持"):
				// delete the account and everything it has now
				if derr := s.Store.DeleteAccount(r.Context(), a.ID); derr != nil {
					s.Log.Error("delete account of revoked token", "account", a.ID, "err", derr)
				}
				http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/", MaxAge: -1})
				gate.Revoked = true
				s.renderStatus(w, r, http.StatusUnauthorized, "gate.html", gate)
				return
			}
			if misskey.IsAuthError(err) {
				gate.Reauth = true
				s.renderStatus(w, r, http.StatusForbidden, "gate.html", gate)
				return
			}
			s.Log.Warn("filters", "account", a.ID, "err", err)
			http.Error(w, "ミュート・ブロックの設定を読めなかったため表示できません。少し待ってから開き直してください。", http.StatusBadGateway)
			return
		}
		view.Passive = true
		view.NoChannels = f.NoChannels
		view.CoverageLine = pipeline.CoverageLine(&view.Result)
		view.HiddenNotes, view.HiddenTopics = view.Result.FilterNotes(func(n pipeline.NoteRef) bool {
			return f.HidesNote(n.MuteNote())
		})
	}
	if a := s.account(r); a != nil && (run.State == store.StateDone || run.State == store.StateFailed) && s.owns(r.Context(), a, run) {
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

// privateResult reports whether an active result contains followers-only
// notes. Results saved before 2026-11-28 have no flag; they are treated as
// private when the current configuration can summarize followers-only notes
// (include_followers with a local provider), as they may contain some.
func (s *Server) privateResult(res *pipeline.Result) bool {
	if res.Private != nil {
		return *res.Private
	}
	if !s.Cfg.IncludeFollowers {
		return false
	}
	for _, p := range s.Cfg.Providers {
		if p.Local {
			return true
		}
	}
	return false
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

// filters returns the account's mute/block filters, re-reading them with the
// user's token when the stored copy is older than filterTTL. A stale copy is
// used if the server cannot be reached, but not if the token is rejected.
func (s *Server) filters(ctx context.Context, a *store.Account) (*mute.Filters, error) {
	stored, serr := s.storedFilters(ctx, a)
	if serr == nil && a.FiltersMs.Valid && store.Now()-a.FiltersMs.Int64 < filterTTL.Milliseconds() {
		return stored, nil
	}
	fctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	f, err := s.fetchFilters(fctx, a)
	if err == nil {
		return f, nil
	}
	if !misskey.IsAuthError(err) && serr == nil {
		s.Log.Warn("filters: using stored copy", "account", a.ID, "err", err)
		return stored, nil
	}
	return nil, err
}

// storedFilters decodes accounts.filters_json, which is encrypted with the
// secret box (like the token). A plaintext copy written before 2026-11-28
// (it starts with "{") is read and re-saved encrypted, keeping its fetch
// time.
func (s *Server) storedFilters(ctx context.Context, a *store.Account) (*mute.Filters, error) {
	if !a.FiltersJSON.Valid || a.FiltersJSON.String == "" {
		return nil, store.ErrNotFound
	}
	v := a.FiltersJSON.String
	if strings.HasPrefix(v, "{") {
		f, err := mute.Parse(v)
		if err != nil {
			return nil, err
		}
		if enc, err := s.Box.Seal(v); err == nil && a.FiltersMs.Valid {
			if err := s.Store.SetFiltersAt(ctx, a.ID, enc, a.FiltersMs.Int64); err != nil {
				s.Log.Warn("filters: encrypt stored copy", "account", a.ID, "err", err)
			}
		}
		return f, nil
	}
	plain, err := s.Box.Open(v)
	if err != nil {
		return nil, err
	}
	return mute.Parse(plain)
}

func (s *Server) fetchFilters(ctx context.Context, a *store.Account) (*mute.Filters, error) {
	tok, err := s.Box.Open(a.TokenEnc)
	if err != nil {
		return nil, err
	}
	f, err := mute.Fetch(ctx, s.NewClient(a.Host, tok), a.Host)
	if err != nil {
		return nil, err
	}
	enc, err := s.Box.Seal(f.JSON())
	if err != nil {
		return nil, err
	}
	if err := s.Store.SetFilters(ctx, a.ID, enc); err != nil {
		return nil, err
	}
	return f, nil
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
	case strings.Contains(e, "following hidden"):
		return "フォロー一覧が公開されていません"
	case strings.Contains(e, "no visible followees"):
		return "見えるフォローがありません"
	}
	return "一時的なエラーのため再試行しています"
}
