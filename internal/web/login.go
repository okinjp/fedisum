package web

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/apierr"
	"gitlab.com/okin-jp-group/fedisum/internal/mastodon"
	"gitlab.com/okin-jp-group/fedisum/internal/misskey"
	"gitlab.com/okin-jp-group/fedisum/internal/netguard"
	"gitlab.com/okin-jp-group/fedisum/internal/pipeline"
	"gitlab.com/okin-jp-group/fedisum/internal/secret"
	"gitlab.com/okin-jp-group/fedisum/internal/signin"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// The login form takes @user@host (or a host, or a profile URL): signin
// reads the server from it and probes how to sign in there, MiAuth for
// Misskey and OAuth 2.0 (authorization code, PKCE when offered) for the
// Mastodon API. Either way the token only reads.

const (
	oauthStateCookie = "fedisum_ostate" // signed OAuth state: binds /oauth/callback to this browser
	deviceCookie     = "fedisum_dev"    // signed device id: one token per device (store.PutDeviceToken)
	hostCookie       = "fedisum_host"   // the host of the last login, the form's initial value
	deviceDays       = 400              // browsers cap cookie lifetimes at 400 days
)

// oauthPending is the sealed blob in an OAuth state: the PKCE
// verifier, and the client credentials of the registration in
// use (the group one is not stored in oauth_apps).
type oauthPending struct {
	Verifier        string `json:"v"`
	ClientID        string `json:"cid"`
	ClientSecretEnc string `json:"cse"`
	TokenEndpoint   string `json:"te"`
	Group           bool   `json:"g,omitempty"` // the unstored group registration
}

// logServerErr logs a failed call to a user's server at Warn; the error
// string carries at most 200 runes of the server's own text, the full
// text (apierr.DetailOf) goes to Debug only.
func (s *Server) logServerErr(msg, host string, err error) {
	s.Log.Warn(msg, "host", host, "err", err)
	if d := apierr.DetailOf(err); d != "" {
		s.Log.Debug(msg+": server error text", "host", host, "text", d)
	}
}

// loginPerMinute is POST /login's rate per client IP (a burst of as many,
// then one every 3 s), taken by the same IP as the access log
// (web.client_ip_header).
const loginPerMinute = 20

// msgLoginBusy answers a login refused by the rate limit or by the cap
// on sign-ins in progress (store.ErrTooManyPending).
const msgLoginBusy = "ただいまログインが混み合っています。少し待ってからもう一度お試しください。"

// loginTimeout bounds POST /login's outbound work (probing the server and,
// for the Mastodon API, registering fedisum there); loginWriteMargin is
// what extendWrite adds for rendering the answer.
const (
	loginTimeout     = 30 * time.Second
	loginWriteMargin = 30 * time.Second
)

// The login form's two error messages (the only ones it shows).
const (
	msgUnknownServer = "入力内容からあなたのサーバーを判別できませんでした"
	msgUnsupported   = "あなたのサーバーは、対応していません"
)

// loginErrors are the messages of /?login_error=..., set by a callback that
// could not finish (the form shows them above itself).
var loginErrors = map[string]string{
	"denied":   "ログインが許可されませんでした。",
	"failed":   "ログインを完了できませんでした。もう一度お試しください。",
	"reregist": "あなたのサーバーで fedisum の登録が無効になっていたため、登録し直します。もう一度ログインしてください。",
}

// mastodonScopes is what fedisum asks a Mastodon API server for: reading
// only (no write scope: the bot sends the DMs).
var mastodonScopes = []string{"read:accounts", "read:statuses", "read:notifications", "read:filters"}

// groupMastodonScopes adds the mute list, asked only on the
// group linking / re-authorization path.
var groupMastodonScopes = append(slices.Clone(mastodonScopes), "read:mutes")

// scopesFor picks the scope string for a server: the granular read scopes,
// or plain "read" when the server lists its scopes and lacks one of them.
// The group variant adds read:mutes (plain "read" already covers it).
func scopesFor(o *signin.OAuth, group bool) string {
	want := mastodonScopes
	if group {
		want = groupMastodonScopes
	}
	if len(o.Scopes) > 0 {
		for _, sc := range want {
			if !slices.Contains(o.Scopes, sc) {
				if slices.Contains(o.Scopes, "read") {
					return "read"
				}
				break
			}
		}
	}
	return strings.Join(want, " ")
}

func (s *Server) detect(ctx context.Context, host string) (*signin.Result, error) {
	if s.Detect != nil {
		return s.Detect(ctx, host)
	}
	d := &signin.Detector{HTTP: netguard.HTTPClient(10*time.Second, s.Cfg.AllowPrivateHosts), UserAgent: misskey.UserAgent}
	return d.Detect(ctx, host)
}

func (s *Server) newMastodon(host, token string) *mastodon.Client {
	if s.NewMastodon != nil {
		return s.NewMastodon(host, token)
	}
	return mastodon.NewAllowPrivate(host, token, s.Cfg.AllowPrivateHosts)
}

// loginFormError shows the login form again with one of its two messages,
// the input kept as typed.
func (s *Server) loginFormError(w http.ResponseWriter, r *http.Request, status int, input, msg string) {
	if groupLogin(r) != nil {
		s.Log.Info("group link login failed", "err", msg)
		http.Redirect(w, r, "/group?error=failed", http.StatusSeeOther)
		return
	}
	if r.FormValue("from") == "switch" {
		if a := s.account(r); a != nil {
			// a failed switch lands back on the switching page; the
			// current login is untouched
			data := s.switchData(w, r, a)
			data["Host"], data["LoginError"] = input, msg
			s.renderStatus(w, r, status, "switch.html", data)
			return
		}
	}
	next := r.FormValue("next")
	if !validNext(next) {
		next = ""
	}
	data := s.loggedOutData(r)
	data["Host"], data["Next"], data["LoginError"] = input, next, msg
	s.renderStatus(w, r, status, "index.html", data)
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	input := strings.TrimSpace(r.FormValue("host"))
	if groupLogin(r) == nil {
		// a plain login (or a switch) from this browser ends any
		// linking it had started
		s.clearIntents(r)
	}
	// each login probes the named server (and may register fedisum
	// there and store a pending sign-in): limited per client IP
	if ok, wait := s.loginLimit.allow(clientIP(r, s.Cfg.Web.ClientIPHeader), time.Now()); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(wait.Seconds()))))
		s.loginFormError(w, r, http.StatusTooManyRequests, input, msgLoginBusy)
		return
	}
	host, err := signin.LoginHost(input)
	if err != nil {
		s.loginFormError(w, r, http.StatusBadRequest, input, msgUnknownServer)
		return
	}
	if !s.allowed(host) {
		s.loginFormError(w, r, http.StatusBadRequest, input, msgUnsupported)
		return
	}
	// the body is read by now (FormValue above); the probe and the
	// registration below get their own window, so a slow body plus a slow
	// server cannot run past the server's WriteTimeout
	extendWrite(w, loginTimeout+loginWriteMargin)
	ctx, cancel := context.WithTimeout(r.Context(), loginTimeout)
	defer cancel()
	res, err := s.detect(ctx, host)
	switch {
	case err != nil || res.Undetermined || res.RedirectTo != "" && res.Method == "":
		// not reachable, refused (non-public), cut off, or the host only
		// redirects elsewhere: we cannot tell what server this is
		if err != nil {
			s.Log.Info("login: detect", "host", host, "err", err)
		}
		s.loginFormError(w, r, http.StatusBadRequest, input, msgUnknownServer)
		return
	case res.Method == signin.MethodMiAuth:
		s.startMiAuth(w, r, host)
	case res.Method == signin.MethodMastodonOAuth:
		s.startOAuth(w, r, ctx, host, input, res.OAuth)
	default:
		s.loginFormError(w, r, http.StatusBadRequest, input, msgUnsupported)
	}
}

func (s *Server) setNextCookie(w http.ResponseWriter, r *http.Request) {
	if next := r.FormValue("next"); validNext(next) {
		http.SetCookie(w, &http.Cookie{Name: nextCookie, Value: s.Box.Sign(next), Path: "/", HttpOnly: true, Secure: s.secureCookies(), SameSite: http.SameSiteLaxMode, MaxAge: 15 * 60})
	}
}

func (s *Server) startMiAuth(w http.ResponseWriter, r *http.Request, host string) {
	session := secret.RandomID(18)
	var err error
	if in := groupLogin(r); in != nil {
		err = s.Store.PutGroupSession(r.Context(), session, host, *in)
	} else {
		err = s.Store.PutSession(r.Context(), session, host)
	}
	if err != nil {
		s.pendingFailed(w, r, err)
		return
	}
	s.setNextCookie(w, r)
	// Login CSRF: the callback must come back to the browser that started
	// this MiAuth session (SameSite=Lax cookies ride on the top-level GET
	// redirect from the Misskey server).
	http.SetCookie(w, &http.Cookie{Name: stateCookie, Value: s.Box.Sign(session), Path: "/callback", HttpOnly: true, Secure: s.secureCookies(), SameSite: http.SameSiteLaxMode, MaxAge: 15 * 60})
	if groupLogin(r) != nil {
		// the linking login also asks for the mute list
		if s.MiAuthURLPerms != nil {
			http.Redirect(w, r, s.MiAuthURLPerms(host, session, GroupPermissions()), http.StatusSeeOther)
			return
		}
		icon := s.Cfg.IconURL
		if icon == "" {
			icon = strings.TrimSuffix(s.Cfg.BaseURL, "/") + "/icon.png"
		}
		http.Redirect(w, r, misskey.MiAuthURL(host, session, s.Cfg.AppName, icon, strings.TrimSuffix(s.Cfg.BaseURL, "/")+"/callback", GroupPermissions()), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, s.MiAuthURL(host, session), http.StatusSeeOther)
}

// pendingFailed answers a sign-in that could not be stored: 503 with the
// login form's busy message when too many are in progress, else 500.
func (s *Server) pendingFailed(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, store.ErrTooManyPending) {
		s.Log.Warn("login: too many sign-ins in progress", "max", store.MaxPendingSignins)
		w.Header().Set("Retry-After", "60")
		s.loginFormError(w, r, http.StatusServiceUnavailable, strings.TrimSpace(r.FormValue("host")), msgLoginBusy)
		return
	}
	http.Error(w, "internal error", 500)
}

func (s *Server) redirectURI() string {
	return strings.TrimSuffix(s.Cfg.BaseURL, "/") + "/oauth/callback"
}

// oauthApp returns fedisum's client registration on host, registering it
// when there is none or it no longer fits (another base_url, other scopes,
// moved endpoints).
func (s *Server) oauthApp(ctx context.Context, host string, o *signin.OAuth, group bool) (*store.OAuthApp, error) {
	scopes := scopesFor(o, group)
	if group {
		// a separate registration with the mute scope, not
		// stored: the stored registration stays the plain
		// login's, so a plain login never asks for mutes.
		// The credentials ride in the pending state instead.
		reg, err := s.newMastodon(host, "").RegisterApp(ctx, o.RegistrationEndpoint, s.Cfg.AppName, s.redirectURI(), scopes, strings.TrimSuffix(s.Cfg.BaseURL, "/"))
		if err != nil {
			return nil, err
		}
		enc, err := s.Box.Seal(reg.ClientSecret)
		if err != nil {
			return nil, err
		}
		return &store.OAuthApp{Host: host, ClientID: reg.ClientID, ClientSecretEnc: enc, RedirectURI: s.redirectURI(), Scopes: scopes,
			AuthEndpoint: o.AuthorizationEndpoint, TokenEndpoint: o.TokenEndpoint, RevokeEndpoint: o.RevocationEndpoint}, nil
	}
	app, err := s.Store.OAuthAppOf(ctx, host)
	if err == nil && app.RedirectURI == s.redirectURI() && app.Scopes == scopes &&
		app.AuthEndpoint == o.AuthorizationEndpoint && app.TokenEndpoint == o.TokenEndpoint {
		if app.RevokeEndpoint != o.RevocationEndpoint {
			app.RevokeEndpoint = o.RevocationEndpoint
			_ = s.Store.PutOAuthApp(ctx, *app)
		}
		return app, nil
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	reg, err := s.newMastodon(host, "").RegisterApp(ctx, o.RegistrationEndpoint, s.Cfg.AppName, s.redirectURI(), scopes, strings.TrimSuffix(s.Cfg.BaseURL, "/"))
	if err != nil {
		return nil, err
	}
	enc, err := s.Box.Seal(reg.ClientSecret)
	if err != nil {
		return nil, err
	}
	app = &store.OAuthApp{Host: host, ClientID: reg.ClientID, ClientSecretEnc: enc, RedirectURI: s.redirectURI(), Scopes: scopes,
		AuthEndpoint: o.AuthorizationEndpoint, TokenEndpoint: o.TokenEndpoint, RevokeEndpoint: o.RevocationEndpoint}
	if err := s.Store.PutOAuthApp(ctx, *app); err != nil {
		return nil, err
	}
	return app, nil
}

// startOAuth sends the browser to the server's authorization page.
func (s *Server) startOAuth(w http.ResponseWriter, r *http.Request, ctx context.Context, host, input string, o *signin.OAuth) {
	in := groupLogin(r)
	app, err := s.oauthApp(ctx, host, o, in != nil)
	if err != nil {
		s.logServerErr("login: oauth app registration", host, err)
		var rl *mastodon.RateLimitError
		if errors.As(err, &rl) {
			s.loginFormError(w, r, http.StatusServiceUnavailable, input, "あなたのサーバーが混み合っています。少し待ってからもう一度お試しください。")
			return
		}
		s.loginFormError(w, r, http.StatusBadRequest, input, msgUnsupported)
		return
	}
	state := secret.RandomID(24)
	verifier := ""
	if o.PKCES256 {
		verifier = secret.RandomID(48) // 64 characters of [A-Za-z0-9_-] (RFC 7636: 43-128)
	}
	// the pending state carries the PKCE verifier and, for the
	// group registration that is not stored, its credentials
	blob, _ := json.Marshal(oauthPending{Verifier: verifier, ClientID: app.ClientID,
		ClientSecretEnc: app.ClientSecretEnc, TokenEndpoint: app.TokenEndpoint, Group: in != nil})
	venc, err := s.Box.Seal(string(blob))
	if err != nil {
		http.Error(w, "internal error", 500)
		return
	}
	if in != nil {
		err = s.Store.PutGroupOAuthState(r.Context(), state, host, venc, *in)
	} else {
		err = s.Store.PutOAuthState(r.Context(), state, host, venc)
	}
	if err != nil {
		s.pendingFailed(w, r, err)
		return
	}
	s.setNextCookie(w, r)
	http.SetCookie(w, &http.Cookie{Name: oauthStateCookie, Value: s.Box.Sign(state), Path: "/oauth/callback", HttpOnly: true, Secure: s.secureCookies(), SameSite: http.SameSiteLaxMode, MaxAge: int(store.OAuthStateTTL / time.Second)})
	q := url.Values{"response_type": {"code"}, "client_id": {app.ClientID}, "redirect_uri": {app.RedirectURI}, "scope": {app.Scopes}, "state": {state}}
	if verifier != "" {
		sum := sha256.Sum256([]byte(verifier))
		q.Set("code_challenge", base64.RawURLEncoding.EncodeToString(sum[:]))
		q.Set("code_challenge_method", "S256")
	}
	sep := "?"
	if strings.Contains(app.AuthEndpoint, "?") {
		sep = "&"
	}
	http.Redirect(w, r, app.AuthEndpoint+sep+q.Encode(), http.StatusSeeOther)
}

// oauthCallback is where the server sends the browser back with a code
// (or an error).
func (s *Server) oauthCallback(w http.ResponseWriter, r *http.Request) {
	state := r.URL.Query().Get("state")
	c, err := r.Cookie(oauthStateCookie)
	if err != nil {
		http.Error(w, "このブラウザで始めたログインではありません。もう一度ログインしてください", http.StatusBadRequest)
		return
	}
	if v, ok := s.Box.Verify(c.Value); !ok || v != state || state == "" {
		http.Error(w, "このブラウザで始めたログインではありません。もう一度ログインしてください", http.StatusBadRequest)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: oauthStateCookie, Value: "", Path: "/oauth/callback", MaxAge: -1})
	host, venc, intent, err := s.Store.TakeOAuthStateIntent(r.Context(), state)
	if err != nil {
		http.Error(w, "セッションが無効か期限切れです", http.StatusBadRequest)
		return
	}
	back := func(code string) {
		http.Redirect(w, r, "/?"+url.Values{"host": {host}, "login_error": {code}}.Encode(), http.StatusSeeOther)
	}
	if e := r.URL.Query().Get("error"); e != "" {
		if e == "access_denied" {
			back("denied")
		} else {
			back("failed")
		}
		return
	}
	code := r.URL.Query().Get("code")
	plain, verr := s.Box.Open(venc)
	var pend oauthPending
	verifier := plain // states from before the blob form
	if json.Unmarshal([]byte(plain), &pend) == nil && pend.ClientID != "" {
		verifier = pend.Verifier
	}
	app, aerr := s.Store.OAuthAppOf(r.Context(), host)
	if pend.Group && pend.ClientID != "" {
		// the group registration: not stored, from the state
		app = &store.OAuthApp{Host: host, ClientID: pend.ClientID, ClientSecretEnc: pend.ClientSecretEnc,
			RedirectURI: s.redirectURI(), TokenEndpoint: pend.TokenEndpoint}
		aerr = nil
	}
	secretV, serr := "", error(nil)
	if aerr == nil {
		secretV, serr = s.Box.Open(app.ClientSecretEnc)
	}
	if code == "" || aerr != nil || verr != nil || serr != nil {
		back("failed")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	mc := s.newMastodon(host, "")
	token, err := mc.ExchangeCode(ctx, app.TokenEndpoint, app.ClientID, secretV, app.RedirectURI, code, verifier)
	if mastodon.IsInvalidClient(err) && !pend.Group {
		// the server forgot fedisum's registration: register again at the
		// next login (once: a new registration starts clean)
		s.Log.Warn("oauth: invalid_client, registration dropped", "host", host)
		_ = s.Store.DeleteOAuthApp(r.Context(), host)
		back("reregist")
		return
	}
	if err != nil {
		s.logServerErr("oauth: token", host, err)
		back("failed")
		return
	}
	me, err := s.newMastodon(host, token).VerifyCredentials(ctx)
	if err != nil || me.ID == "" {
		s.logServerErr("oauth: verify_credentials", host, err)
		back("failed")
		return
	}
	s.finishLogin(w, r, host, store.APIMastodon, me.ID, me.Username, token, intent)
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
	host, intent, err := s.Store.TakeSessionIntent(r.Context(), session)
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
	s.finishLogin(w, r, host, store.APIMisskey, res.User.ID, res.User.Username, res.Token, intent)
}

// finishLogin stores the account and this device's token, starts a login
// session bound to that token, and tells the user by bot DM when the login
// came from a new device. intent is the linking intent the sign-in carried
// (nil for a plain login): it links only when this browser still holds
// the initiator's live session that started it (intentHolds); otherwise
// the sign-in finishes as a plain login.
func (s *Server) finishLogin(w http.ResponseWriter, r *http.Request, host, api, remoteID, username, token string, intent *store.GroupIntent) {
	ctx := r.Context()
	dropOldIntentCookie(w, r)
	enc, err := s.Box.Seal(token)
	if err != nil {
		http.Error(w, "internal error", 500)
		return
	}
	id, err := s.Store.UpsertAccount(ctx, store.Account{ID: secret.RandomID(12), Host: host, RemoteUserID: remoteID, Username: username, TokenEnc: enc, API: api})
	if err != nil {
		http.Error(w, "internal error", 500)
		return
	}
	acc, err := s.Store.GetAccount(ctx, id)
	if err != nil {
		http.Error(w, "internal error", 500)
		return
	}
	label := deviceLabel(r.UserAgent())
	tokenID, newDevice, err := s.Store.PutDeviceToken(ctx, acc, s.device(w, r), enc, store.TokenHash(token), label)
	if err != nil {
		s.Log.Error("login: device token", "account", id, "err", err)
		http.Error(w, "internal error", 500)
		return
	}
	acc.TokenEnc = enc
	if intent != nil {
		if s.intentHolds(r, intent) {
			if s.finishGroupLogin(w, r, intent.Initiator, acc) {
				return
			}
		} else {
			s.Log.Info("group link intent dropped: the initiator's session is gone", "account", acc.ID)
		}
	}
	// a plain login's token may not carry the mute permission
	if pipeline.MutesOK(acc) {
		if err := pipeline.SetMutesOK(ctx, s.Store, acc, false); err != nil {
			s.Log.Warn("clear mutes_ok", "account", acc.ID, "err", err)
		}
	}
	if old := s.sessionID(r); old != "" {
		_ = s.Store.DeleteWebSession(ctx, old)
	}
	sid := secret.RandomID(24)
	if err := s.Store.CreateTokenSession(ctx, sid, id, tokenID, s.sessionTTL()); err != nil {
		http.Error(w, "internal error", 500)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: s.Box.Sign(sid), Path: "/", HttpOnly: true, Secure: s.secureCookies(), SameSite: http.SameSiteLaxMode, MaxAge: int(s.sessionTTL() / time.Second)})
	http.SetCookie(w, &http.Cookie{Name: hostCookie, Value: host, Path: "/", HttpOnly: true, Secure: s.secureCookies(), SameSite: http.SameSiteLaxMode, MaxAge: deviceDays * 24 * 3600})
	if newDevice && s.Notify != nil {
		text := fmt.Sprintf("%s に新しい端末からログインがありました(%s、%s)。心当たりがなければ、ログイン中の端末の一覧から終了してください: %s/sessions",
			s.Cfg.AppName, time.Now().Format("2006-01-02 15:04 MST"), labelOrUnknown(label), strings.TrimSuffix(s.Cfg.BaseURL, "/"))
		go func(acc store.Account) {
			nctx, ncancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer ncancel()
			if err := s.Notify(nctx, &acc, text); err != nil {
				s.Log.Warn("new device notice", "account", acc.ID, "err", err)
			}
		}(*acc)
	}
	dest := "/?login=1"
	if c, err := r.Cookie(nextCookie); err == nil {
		if v, ok := s.Box.Verify(c.Value); ok && validNext(v) {
			dest = v
		}
		http.SetCookie(w, &http.Cookie{Name: nextCookie, Value: "", Path: "/", MaxAge: -1})
	}
	http.Redirect(w, r, dest, http.StatusSeeOther)
}

// device returns this browser's device id, issuing the cookie when it is
// missing or forged.
// deviceID is this browser's device id from its signed cookie (""
// when there is none or it is forged); it issues nothing.
func (s *Server) deviceID(r *http.Request) string {
	if c, err := r.Cookie(deviceCookie); err == nil {
		if v, ok := s.Box.Verify(c.Value); ok && strings.HasPrefix(v, "dev:") {
			return strings.TrimPrefix(v, "dev:")
		}
	}
	return ""
}

func (s *Server) device(w http.ResponseWriter, r *http.Request) string {
	if id := s.deviceID(r); id != "" {
		return id
	}
	id := secret.RandomID(18)
	http.SetCookie(w, &http.Cookie{Name: deviceCookie, Value: s.Box.Sign("dev:" + id), Path: "/", HttpOnly: true, Secure: s.secureCookies(), SameSite: http.SameSiteLaxMode, MaxAge: deviceDays * 24 * 3600})
	return id
}

// lastHost is the host of the last login on this browser ("" if none).
func lastHost(r *http.Request) string {
	c, err := r.Cookie(hostCookie)
	if err != nil {
		return ""
	}
	h, err := signin.NormalizeHost(c.Value)
	if err != nil {
		return ""
	}
	return h
}

func labelOrUnknown(l string) string {
	if l == "" {
		return "不明な端末"
	}
	return l
}

// deviceLabel rounds a User-Agent to "browser / OS" (the full string is not
// stored).
func deviceLabel(ua string) string {
	browser := ""
	for _, b := range []struct{ key, name string }{
		{"Edg/", "Edge"}, {"OPR/", "Opera"}, {"SamsungBrowser/", "Samsung Internet"}, {"Firefox/", "Firefox"},
		{"FxiOS/", "Firefox"}, {"CriOS/", "Chrome"}, {"Chrome/", "Chrome"}, {"Safari/", "Safari"},
	} {
		if strings.Contains(ua, b.key) {
			browser = b.name
			break
		}
	}
	osName := ""
	for _, o := range []struct{ key, name string }{
		{"iPhone", "iOS"}, {"iPad", "iPadOS"}, {"Android", "Android"}, {"Windows", "Windows"},
		{"Mac OS X", "macOS"}, {"CrOS", "ChromeOS"}, {"Linux", "Linux"},
	} {
		if strings.Contains(ua, o.key) {
			osName = o.name
			break
		}
	}
	switch {
	case browser != "" && osName != "":
		return browser + " / " + osName
	case browser != "":
		return browser
	}
	return osName
}
