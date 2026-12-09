package web

import (
	"errors"
	"net/http"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/secret"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// Account switching: the logged-in top page separates ログアウト (ends
// this account's session and device token) from 切り替え (log in as
// another account without logging out first). The candidates are the
// accounts with a live token on this browser's device
// (store.DeviceAccounts), shown only while logged in, so a shared PC
// shows no account list after logout. Picking one starts the usual
// login for its host (authorization again); the current session and
// token stay until the new login succeeds, so a failed or abandoned
// switch changes nothing. When group linking arrives, linked accounts
// switch without authorization on this same page and unlinked ones
// keep going through it. Instant switching (switchInstant) is only
// to a linked account whose token was made by a login on this very
// device; a linked account without one goes through authorization
// like any other.

// switchCandidates is how many candidates the page lists.
const switchCandidates = 5

// switchData is the switching page's data for the logged-in account a.
func (s *Server) switchData(w http.ResponseWriter, r *http.Request, a *store.Account) map[string]any {
	s.attachSession(w, r, a)
	var cands []store.DeviceAccount
	if dev := s.deviceID(r); dev != "" {
		var err error
		if cands, err = s.Store.DeviceAccounts(r.Context(), dev, a.ID, switchCandidates); err != nil {
			s.Log.Warn("switch: candidates", "account", a.ID, "err", err)
		}
	}
	// linked accounts with a token on this device switch at once,
	// without authorization; they are not repeated among the device
	// candidates
	var linked []map[string]string
	linkedIDs := map[string]bool{}
	if _, members, err := s.Store.GroupOf(r.Context(), a.ID); s.groupEnabled() && err == nil {
		dev := s.deviceID(r)
		for _, m := range members {
			if m.Account.ID == a.ID {
				continue
			}
			if _, err := s.Store.DeviceToken(r.Context(), dev, m.Account.ID); err != nil {
				continue // not given to this device: authorization
			}
			linkedIDs[m.Account.ID] = true
			linked = append(linked, map[string]string{"AccountID": m.Account.ID,
				"Acct": "@" + m.Account.Username + "@" + m.Account.Host})
		}
	}
	kept := cands[:0]
	for _, c := range cands {
		if !linkedIDs[c.AccountID] {
			kept = append(kept, c)
		}
	}
	return map[string]any{"AppName": s.Cfg.AppName, "Account": a, "Candidates": kept, "Linked": linked,
		"CSRF": s.csrfToken(r), "Host": "", "LoginError": "", "Removed": r.URL.Query().Get("removed") == "1"}
}

func (s *Server) switchPage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	a := s.account(r)
	if a == nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	s.render(w, r, "switch.html", s.switchData(w, r, a))
}

// switchRemove drops one candidate from this device: that account's
// token on this device ends (store.EndDeviceToken), nothing else. The
// current account cannot be removed here (that is ログアウト).
func (s *Server) switchRemove(w http.ResponseWriter, r *http.Request) {
	a := s.account(r)
	if a == nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	if v, ok := s.Box.Verify(r.FormValue("csrf")); !ok || v != "unregister:"+s.sessionID(r) {
		http.Error(w, "フォームが古いか不正です。切り替え画面から操作し直してください", http.StatusForbidden)
		return
	}
	target := r.FormValue("account")
	if target == "" || target == a.ID {
		http.Error(w, "このアカウントは候補から消せません", http.StatusBadRequest)
		return
	}
	dev := s.deviceID(r)
	if dev == "" {
		http.Redirect(w, r, "/switch", http.StatusSeeOther)
		return
	}
	if _, err := s.Store.EndDeviceToken(r.Context(), dev, target); err != nil && !errors.Is(err, store.ErrNotFound) {
		s.Log.Error("switch: remove candidate", "account", a.ID, "err", err)
		http.Error(w, "internal error", 500)
		return
	}
	http.Redirect(w, r, "/switch?removed=1", http.StatusSeeOther)
}

// switchInstant switches to a group-linked account without
// authorization: the linking already proved both accounts are
// the same person's. The new session binds to the target's token
// made by a login on this device (no new token is minted, and a
// token of another device is never borrowed); without one the
// switch goes through authorization. The current session stays,
// so switching back is the same one tap. The new session is marked
// borrowed: its ログアウト ends that session only, leaving the token
// and the account's other sessions and devices alone. Anyone outside
// the group is refused — they keep the authorization path.
func (s *Server) switchInstant(w http.ResponseWriter, r *http.Request) {
	if s.groupOff(w) {
		return
	}
	a := s.account(r)
	if a == nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	if v, ok := s.Box.Verify(r.FormValue("csrf")); !ok || v != "unregister:"+s.sessionID(r) {
		http.Error(w, "フォームが古いか不正です。切り替え画面から操作し直してください", http.StatusForbidden)
		return
	}
	target := r.FormValue("account")
	if target == "" || target == a.ID {
		http.Error(w, "切り替え先が不正です", http.StatusBadRequest)
		return
	}
	if same, err := s.Store.SameGroup(r.Context(), a.ID, target); err != nil || !same {
		http.Error(w, "グループに紐付けられたアカウント同士でだけ、再認可なしに切り替えられます", http.StatusForbidden)
		return
	}
	tok, err := s.Store.DeviceToken(r.Context(), s.deviceID(r), target)
	if err != nil {
		// no token of this device: the authorization path
		http.Redirect(w, r, "/switch", http.StatusSeeOther)
		return
	}
	// leaving this session: a linking it started ends here
	s.clearIntents(r)
	sid := secret.RandomID(24)
	// a borrowed session: logging out of it ends it alone, not
	// the token (the account's own login on this device)
	if err := s.Store.CreateBorrowedSession(r.Context(), sid, target, tok.ID, s.sessionTTL()); err != nil {
		http.Error(w, "internal error", 500)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: s.Box.Sign(sid), Path: "/", HttpOnly: true,
		Secure: s.secureCookies(), SameSite: http.SameSiteLaxMode, MaxAge: int(s.sessionTTL() / time.Second)})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}
