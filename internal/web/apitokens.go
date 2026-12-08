package web

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"gitlab.com/okin-jp-group/fedisum/internal/secret"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// API token management (/tokens, docs/API_DESIGN.md): issue, list and
// revoke personal access tokens for the user API. The plaintext is shown
// once, on the issue response; only its SHA-256 hash is stored. Issuing
// and revoking need a login session and CSRF, so a token cannot mint or
// revoke tokens itself.

type apiTokenView struct {
	ID         string
	Name       string
	Prefix     string
	CreatedMs  int64
	ExpiresMs  int64 // 0 = no expiry
	LastUsedMs int64 // 0 = never
	Expired    bool
	Revoked    bool
}

type tokensPageData struct {
	AppName  string
	Account  *store.Account
	List     []apiTokenView
	CSRF     string
	Max      int
	NewToken string // shown once, right after issuing
	Error    string
}

func (s *Server) tokensData(r *http.Request, a *store.Account) (tokensPageData, error) {
	toks, err := s.Store.APITokens(r.Context(), a.ID)
	if err != nil {
		return tokensPageData{}, err
	}
	now := store.Now()
	d := tokensPageData{AppName: s.Cfg.AppName, Account: a, CSRF: s.csrfToken(r), Max: store.MaxAPITokens}
	for _, t := range toks {
		v := apiTokenView{ID: t.ID, Name: t.Name, Prefix: t.Prefix, CreatedMs: t.CreatedMs,
			Revoked: t.RevokedMs.Valid,
			Expired: t.ExpiresMs.Valid && t.ExpiresMs.Int64 <= now}
		if t.ExpiresMs.Valid {
			v.ExpiresMs = t.ExpiresMs.Int64
		}
		if t.LastUsedMs.Valid {
			v.LastUsedMs = t.LastUsedMs.Int64
		}
		d.List = append(d.List, v)
	}
	return d, nil
}

func (s *Server) tokensPage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	a := s.account(r)
	if a == nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	d, err := s.tokensData(r, a)
	if err != nil {
		http.Error(w, "internal error", 500)
		return
	}
	s.render(w, r, "tokens.html", d)
}

func (s *Server) issueToken(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	a := s.account(r)
	if a == nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	if v, ok := s.Box.Verify(r.FormValue("csrf")); !ok || v != "unregister:"+s.sessionID(r) {
		http.Error(w, "フォームが古いか不正です。トップページから操作し直してください", http.StatusForbidden)
		return
	}
	fail := func(status int, msg string) {
		d, err := s.tokensData(r, a)
		if err != nil {
			http.Error(w, "internal error", 500)
			return
		}
		d.Error = msg
		s.renderStatus(w, r, status, "tokens.html", d)
	}
	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" || utf8.RuneCountInString(name) > 64 {
		fail(http.StatusBadRequest, "名前を入れてください(64文字まで)")
		return
	}
	days, err := strconv.Atoi(r.FormValue("days"))
	if err != nil || (days != 0 && days != 30 && days != 90 && days != 365) {
		fail(http.StatusBadRequest, "期限の選択が不正です")
		return
	}
	var expiresMs int64
	if days > 0 {
		expiresMs = store.Now() + int64(days)*24*int64(time.Hour/time.Millisecond)
	}
	plain := "fds_" + secret.RandomID(32)
	sum := sha256.Sum256([]byte(plain))
	if _, err := s.Store.CreateAPIToken(r.Context(), a.ID, name, hex.EncodeToString(sum[:]), plain[:8], "read", expiresMs); err != nil {
		if errors.Is(err, store.ErrAPITokenLimit) {
			fail(http.StatusConflict, "有効なトークンが上限("+strconv.Itoa(store.MaxAPITokens)+"本)に達しています。使っていないものを失効してください")
			return
		}
		s.Log.Error("issue api token", "account", a.ID, "err", err)
		http.Error(w, "internal error", 500)
		return
	}
	d, err := s.tokensData(r, a)
	if err != nil {
		http.Error(w, "internal error", 500)
		return
	}
	d.NewToken = plain
	s.render(w, r, "tokens.html", d)
}

func (s *Server) revokeToken(w http.ResponseWriter, r *http.Request) {
	a := s.account(r)
	if a == nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	if v, ok := s.Box.Verify(r.FormValue("csrf")); !ok || v != "unregister:"+s.sessionID(r) {
		http.Error(w, "フォームが古いか不正です。トップページから操作し直してください", http.StatusForbidden)
		return
	}
	if err := s.Store.RevokeAPIToken(r.Context(), a.ID, r.FormValue("id")); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		s.Log.Error("revoke api token", "account", a.ID, "err", err)
		http.Error(w, "internal error", 500)
		return
	}
	http.Redirect(w, r, "/tokens", http.StatusSeeOther)
}
