package web

import (
	"errors"
	"net/http"
	"slices"

	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// Sessions: every login gets its own token on its device (the signed
// device cookie, store.PutDeviceToken). /sessions lists the account's
// devices; ending one deletes its login sessions and revokes its token on
// the user's server, except the account's last token, which stays for the
// scheduled summaries (the device is shown as logged out).

// sessionView is one line of /sessions.
type sessionView struct {
	ID         string
	Label      string
	CreatedMs  int64
	LastUsedMs int64
	Current    bool // this browser's device
	Ended      bool // logged out, kept as the last token
	Legacy     bool // from before per-device tokens, no device yet
	Sessions   int
}

// attachSession binds a login session from before per-device tokens to
// this browser's device (issuing the device cookie) and records the page
// view on the session's token.
func (s *Server) attachSession(w http.ResponseWriter, r *http.Request, a *store.Account) string {
	sid := s.sessionID(r)
	if sid == "" {
		return ""
	}
	tok, err := s.Store.SessionToken(r.Context(), sid)
	if err != nil {
		return ""
	}
	if tok == "" {
		if m, err := s.readMaintenance(r.Context()); err == nil && m.On {
			return "" // frozen: write nothing
		}
		if tok, err = s.Store.AttachSession(r.Context(), sid, a.ID, s.device(w, r)); err != nil {
			s.Log.Warn("attach session", "account", a.ID, "err", err)
			return ""
		}
	}
	if tok != "" {
		_ = s.Store.TouchToken(r.Context(), tok)
	}
	return tok
}

func (s *Server) sessions(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	a := s.account(r)
	if a == nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	cur := s.attachSession(w, r, a)
	toks, err := s.Store.Tokens(r.Context(), a.ID)
	if err != nil {
		http.Error(w, "internal error", 500)
		return
	}
	counts, _ := s.Store.SessionCount(r.Context(), a.ID)
	var list []sessionView
	// this device first, then the most recently used
	slices.SortStableFunc(toks, func(x, y *store.AccountToken) int {
		switch {
		case x.ID == cur && y.ID != cur:
			return -1
		case y.ID == cur && x.ID != cur:
			return 1
		}
		return 0
	})
	for _, t := range toks {
		list = append(list, sessionView{ID: t.ID, Label: labelOrUnknown(t.Label), CreatedMs: t.CreatedMs, LastUsedMs: t.LastUsedMs,
			Current: t.ID == cur, Ended: t.Ended, Legacy: !t.DeviceID.Valid, Sessions: counts[t.ID]})
	}
	s.render(w, r, "sessions.html", map[string]any{"AppName": s.Cfg.AppName, "Account": a, "List": list, "Last": len(list) <= 1,
		"CSRF": s.csrfToken(r), "Ended": r.URL.Query().Get("ended"), "Max": store.MaxDeviceTokens, "BotDM": s.Cfg.Bot != nil})
}

// endSession ends one device from /sessions.
func (s *Server) endSession(w http.ResponseWriter, r *http.Request) {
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
	id := r.FormValue("id")
	cur, _ := s.Store.SessionToken(r.Context(), s.sessionID(r))
	revoked, err := s.Store.EndToken(r.Context(), a, id)
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.Log.Error("end session", "account", a.ID, "err", err)
		http.Error(w, "internal error", 500)
		return
	}
	if id == cur {
		_ = s.Store.DeleteWebSession(r.Context(), s.sessionID(r))
		http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/", MaxAge: -1})
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	res := "kept"
	if revoked {
		res = "revoked"
	}
	http.Redirect(w, r, "/sessions?ended="+res, http.StatusSeeOther)
}

// logout ends this browser's login: the session goes (a copied cookie
// stops working too) and the device's token is revoked, unless it is the
// account's last token (store.EndToken). While the server is frozen only
// the session is deleted. A session borrowed by an instant switch is only
// deleted too: the token it used belongs to the account's own login, and
// nothing of the account's other sessions or devices is touched.
func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	dropOldIntentCookie(w, r)
	if sid := s.sessionID(r); sid != "" {
		// a linking started from this session must not outlive it
		s.clearIntents(r)
		frozen := false
		if m, err := s.readMaintenance(r.Context()); err == nil && m.On {
			frozen = true
		}
		borrowed, _ := s.Store.SessionBorrowed(r.Context(), sid)
		if tok, err := s.Store.SessionToken(r.Context(), sid); err == nil && tok != "" && !frozen && !borrowed {
			if a := s.account(r); a != nil {
				if _, err := s.Store.EndToken(r.Context(), a, tok); err != nil && !errors.Is(err, store.ErrNotFound) {
					s.Log.Warn("logout: end token", "err", err)
				}
			}
		}
		if err := s.Store.DeleteWebSession(r.Context(), sid); err != nil {
			s.Log.Warn("logout", "err", err)
		}
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/", MaxAge: -1})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}
