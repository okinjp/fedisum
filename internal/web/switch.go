package web

import (
	"errors"
	"net/http"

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
// keep going through it.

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
	return map[string]any{"AppName": s.Cfg.AppName, "Account": a, "Candidates": cands,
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
