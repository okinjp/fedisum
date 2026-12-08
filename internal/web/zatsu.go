package web

import (
	"encoding/json"
	"net/http"
	"net/url"

	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// 雑まとめ settings live in accounts.settings_json: {"zatsu":bool,
// "zatsu_mode":"long"|"short"}. Generation always happens at finish
// time; the setting only opens display and sharing on the summary page,
// so older summaries can show it once turned on.
type accountSettings struct {
	Zatsu     bool   `json:"zatsu"`
	ZatsuMode string `json:"zatsu_mode"`
	// LastTarget is the target chosen for the last manual run
	// ("htl" / "ltl" / "both"), the top page's initial selection.
	LastTarget string `json:"last_target,omitempty"`
	// DailyTarget is the daily summary's target (stage 2).
	DailyTarget string `json:"daily_target,omitempty"`
}

func settingsOf(a *store.Account) accountSettings {
	var st accountSettings
	if a != nil {
		_ = json.Unmarshal([]byte(a.SettingsJSON), &st)
	}
	if st.ZatsuMode != "short" {
		st.ZatsuMode = "long"
	}
	if st.DailyTarget != store.TargetLTL && st.DailyTarget != store.TargetBoth {
		st.DailyTarget = store.TargetHTL
	}
	return st
}

// setZatsuSettings saves the 雑まとめ on/off and shape preference.
func (s *Server) setZatsuSettings(w http.ResponseWriter, r *http.Request) {
	a := s.account(r)
	if a == nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	if v, ok := s.Box.Verify(r.FormValue("csrf")); !ok || v != "unregister:"+s.sessionID(r) {
		http.Error(w, "フォームが古いか不正です。トップページから操作し直してください", http.StatusForbidden)
		return
	}
	mode := r.FormValue("mode")
	if mode != "short" {
		mode = "long"
	}
	// Merge into the existing blob so unknown keys survive.
	blob := map[string]json.RawMessage{}
	_ = json.Unmarshal([]byte(a.SettingsJSON), &blob)
	blob["zatsu"], _ = json.Marshal(r.FormValue("zatsu") == "on")
	blob["zatsu_mode"], _ = json.Marshal(mode)
	out, _ := json.Marshal(blob)
	if err := s.Store.SetSettingsJSON(r.Context(), a.ID, string(out)); err != nil {
		http.Error(w, "internal error", 500)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// zatsuItem is one 雑まとめ text as shown in the side card.
type zatsuItem struct {
	Text      string
	ShareText string // copyable form ("雑まとめ: …")
	ShareURL  string // owner's server share form; "" unless the viewer owns the summary
}

// fillZatsu decides whether the side card shows: the summary owner's
// setting must be on. The shape is the owner's preference, overridable
// per view with ?zatsu=long|short (the 大盛り一杯 / 小鉢三つ switch).
// Share links go only to the owner, logged in; the share text carries
// no summary URL (the public id is a secret link).
func (s *Server) fillZatsu(view *summaryView, r *http.Request, run *store.Run) {
	if view.Zatsu == "" && len(view.ZatsuShorts) == 0 {
		return
	}
	owner, _ := s.Store.GetAccount(r.Context(), run.AccountID)
	st := settingsOf(owner)
	// a group summary follows the group's setting when it has
	// one, else the owner account's
	if run.GroupID != "" {
		if g, err := s.Store.GetGroup(r.Context(), run.GroupID); err == nil {
			var gs struct {
				Zatsu     *bool  `json:"zatsu"`
				ZatsuMode string `json:"zatsu_mode"`
			}
			if json.Unmarshal([]byte(g.SettingsJSON), &gs) == nil && gs.Zatsu != nil {
				st.Zatsu = *gs.Zatsu
				if gs.ZatsuMode == "short" || gs.ZatsuMode == "long" {
					st.ZatsuMode = gs.ZatsuMode
				}
			}
		}
	}
	if owner == nil || !st.Zatsu {
		return
	}
	mode := st.ZatsuMode
	if q := r.URL.Query().Get("zatsu"); q == "long" || q == "short" {
		mode = q
	}
	if mode == "short" && len(view.ZatsuShorts) == 0 {
		mode = "long"
	}
	if mode == "long" && view.Zatsu == "" {
		mode = "short"
	}
	texts := []string{view.Zatsu}
	if mode == "short" {
		texts = view.ZatsuShorts
	}
	viewer := s.account(r)
	// any member who can see the summary may share the 雑まとめ
	// to their own server (it carries no summary URL)
	isOwner := s.canView(r.Context(), viewer, run)
	view.ZatsuOn = true
	view.ZatsuMode = mode
	view.ZatsuHasShorts = len(view.ZatsuShorts) > 0
	for _, t := range texts {
		it := zatsuItem{Text: t, ShareText: "雑まとめ: " + t}
		if isOwner {
			q := url.Values{"text": {it.ShareText}, "visibility": {"home"}}
			it.ShareURL = "https://" + viewer.Host + "/share?" + q.Encode()
		}
		view.ZatsuItems = append(view.ZatsuItems, it)
	}
}
