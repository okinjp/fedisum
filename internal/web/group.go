package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/pipeline"
	"gitlab.com/okin-jp-group/fedisum/internal/secret"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// Groups link one person's several accounts so their chosen
// timelines (each member home / local / both) summarize
// together (docs/GROUP_DESIGN.md). Linking is
// a proof of ownership: while logged in as one account, the user
// authorizes another; that authorization — and only that path —
// also asks for the mute-list permission (read:mutes), because a
// group run applies every member's mutes to every source. A plain
// login never asks for it. The intent is recorded on the server,
// on the sign-in the linking starts, with the initiator's account
// and login session (store.GroupIntent); finishLogin acts on it only
// while this browser still holds that live session, and only the
// linking path ever records one.

const groupIntentCookie = "fedisum_group" // the old intent cookie: deleted unread (the intent is on the sign-in now)

// GroupPermissions is the MiAuth permission set of the linking /
// re-authorization login: the plain login's plus the mute list.
func GroupPermissions() []string {
	return []string{"read:account", "read:mutes"}
}

// groupEnabled is the server switch (config group_enabled,
// default on). Off: no group page, linking, settings, target
// or instant switching is offered or accepted, and group daily
// summaries do not fire (pipeline.ScheduleDailyGroups).
// Existing groups and their summaries stay readable by their
// members (canView is unchanged), so turning it back on
// restores everything as it was.
func (s *Server) groupEnabled() bool { return s.Cfg.IsGroupEnabled() }

// groupOff answers a group route while the feature is off.
func (s *Server) groupOff(w http.ResponseWriter) bool {
	if s.groupEnabled() {
		return false
	}
	http.NotFound(w, nil)
	return true
}

// groupMaxMembers is the configured member cap (0 = no cap).
func (s *Server) groupMaxMembers() int {
	switch n := s.Cfg.GroupMaxMembers; {
	case n == 0:
		return 20 // hand-built config; Load already defaults it
	case n < 0:
		return 0
	default:
		return n
	}
}

// canView: a summary belongs to its account, and a group summary
// to every member of the group (deleting stays the owner's).
func (s *Server) canView(ctx context.Context, a *store.Account, run *store.Run) bool {
	if s.owns(a, run) {
		return true
	}
	return a != nil && run.GroupID != "" && s.Store.IsGroupMember(ctx, run.GroupID, a.ID)
}

type groupMemberView struct {
	Acct    string
	ID      string // for the target form's field name
	Target  string // "htl" / "ltl" / "both"
	Owner   bool
	Self    bool
	MutesOK bool
}

type groupView struct {
	AppName string
	Account *store.Account
	CSRF    string
	InGroup bool
	Owner   bool // the viewer is the group's owner account
	Members []groupMemberView
	// Estimate is the rough time a group run takes at this size.
	Estimate string
	// Sources is how many timelines the members' targets make
	// (the group run's slot count).
	Sources int
	// CapNote says the member cap when one is set.
	CapNote string
	Full    bool
	// Zatsu settings of the group (owner-editable); ZatsuSet says
	// the group has its own, else the owner account's apply.
	ZatsuSet  bool
	ZatsuOn   bool
	ZatsuMode string
	// DailyHour is the group daily summary's hour (-1 = off);
	// Hours is the select's choices.
	DailyHour int
	Hours     []int
	Notice    string
	Error     string
}

// groupEstimate is the displayed rough duration of a group run
// over n sources: fetching is serial per timeline (up to about
// a minute each at the cap) and the summary grows with the total.
func groupEstimate(n int) string {
	if n <= 1 {
		return ""
	}
	return fmt.Sprintf("%dタイムライン分を順に読むため、取得だけで最大で約%d分、要約も対象数に比例して長くなります。", n, n)
}

func (s *Server) groupPage(w http.ResponseWriter, r *http.Request) {
	if s.groupOff(w) {
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	a := s.account(r)
	if a == nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	s.attachSession(w, r, a)
	view := groupView{AppName: s.Cfg.AppName, Account: a, CSRF: s.csrfToken(r), ZatsuMode: "long", DailyHour: -1, Hours: hours}
	switch r.URL.Query().Get("notice") {
	case "linked":
		view.Notice = "アカウントを紐付けました。"
	case "reauth":
		view.Notice = "ミュート一覧の権限を再認可しました。"
	case "left":
		view.Notice = "グループから離脱しました。アカウントと個別のまとめはそのまま残ります。"
	}
	switch r.URL.Query().Get("error") {
	case "in_group":
		view.Error = "そのアカウントは既に別のグループに入っているため、紐付けられませんでした。先にそちらを離脱してください。"
	case "full":
		view.Error = "グループの人数が上限に達しているため、追加できませんでした。"
	case "same":
		view.Error = "同じアカウントは紐付けられません。別のアカウントで認可してください。"
	case "failed":
		view.Error = "紐付けを完了できませんでした。もう一度お試しください。"
	case "daily_quota":
		view.Error = "残り回数が足りないため、グループの毎日のまとめを設定できませんでした(今の設定のままです)。"
	case "target_quota":
		view.Error = "残り回数が足りないため、対象を変更できませんでした(今の設定のままです)。毎日のまとめの確保分が増える変更は、回数が戻ってから選び直してください。"
	}
	if cap := s.groupMaxMembers(); cap > 0 {
		view.CapNote = fmt.Sprintf("1グループは最大%dアカウントまでです。", cap)
	}
	g, members, err := s.Store.GroupOf(r.Context(), a.ID)
	if err == nil {
		view.InGroup = true
		view.Owner = g.OwnerAccountID == a.ID
		if g.DailyHour.Valid {
			view.DailyHour = int(g.DailyHour.Int64)
		}
		view.Sources = pipeline.GroupSourceCount(members)
		view.Estimate = groupEstimate(view.Sources)
		view.Full = s.groupMaxMembers() > 0 && len(members) >= s.groupMaxMembers()
		for _, m := range members {
			view.Members = append(view.Members, groupMemberView{
				Acct:    "@" + m.Account.Username + "@" + m.Account.Host,
				ID:      m.Account.ID,
				Target:  store.NormalizeMemberTarget(m.Target),
				Owner:   m.Account.ID == g.OwnerAccountID,
				Self:    m.Account.ID == a.ID,
				MutesOK: pipeline.MutesOK(m.Account),
			})
		}
		var gs struct {
			Zatsu     *bool  `json:"zatsu"`
			ZatsuMode string `json:"zatsu_mode"`
		}
		_ = json.Unmarshal([]byte(g.SettingsJSON), &gs)
		if gs.Zatsu != nil {
			view.ZatsuSet, view.ZatsuOn = true, *gs.Zatsu
			if gs.ZatsuMode == "short" {
				view.ZatsuMode = "short"
			}
		}
	} else if !errors.Is(err, store.ErrNotFound) {
		s.Log.Error("group page", "account", a.ID, "err", err)
		http.Error(w, "internal error", 500)
		return
	}
	s.render(w, r, "group.html", view)
}

func (s *Server) groupCSRF(w http.ResponseWriter, r *http.Request) *store.Account {
	a := s.account(r)
	if a == nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return nil
	}
	if v, ok := s.Box.Verify(r.FormValue("csrf")); !ok || v != "unregister:"+s.sessionID(r) {
		http.Error(w, "フォームが古いか不正です。グループ画面から操作し直してください", http.StatusForbidden)
		return nil
	}
	return a
}

// groupLinkStart begins the linking (or mute re-authorization)
// login: it runs the ordinary login probe with the mute permission
// added, and the sign-in it starts (the MiAuth session or OAuth
// state, on the server) records the intent: this account, from this
// login session (store.GroupIntent). Nothing is recorded when the
// probe fails. The form's host names the account to add — or the
// viewer's own, to re-authorize.
func (s *Server) groupLinkStart(w http.ResponseWriter, r *http.Request) {
	if s.groupOff(w) {
		return
	}
	a := s.groupCSRF(w, r)
	if a == nil {
		return
	}
	in := &store.GroupIntent{Initiator: a.ID, Session: s.sessionID(r)}
	r = r.WithContext(context.WithValue(r.Context(), groupLoginKey{}, in))
	s.login(w, r)
}

type groupLoginKey struct{}

// groupLogin is the linking intent of a login being started by
// groupLinkStart (nil for a plain login).
func groupLogin(r *http.Request) *store.GroupIntent {
	v, _ := r.Context().Value(groupLoginKey{}).(*store.GroupIntent)
	return v
}

// dropOldIntentCookie deletes the linking intent cookie of the
// builds before the intent moved to the server (review H1). It is
// never read: a leftover one must not link anything.
func dropOldIntentCookie(w http.ResponseWriter, r *http.Request) {
	if _, err := r.Cookie(groupIntentCookie); err == nil {
		http.SetCookie(w, &http.Cookie{Name: groupIntentCookie, Value: "", Path: "/", MaxAge: -1})
	}
}

// clearIntents drops the linking intents started from this
// browser's login session (logout, switching, a plain login).
func (s *Server) clearIntents(r *http.Request) {
	if err := s.Store.ClearGroupIntents(r.Context(), s.sessionID(r)); err != nil {
		s.Log.Warn("clear group intents", "err", err)
	}
}

// intentHolds reports whether a linking intent taken with a
// sign-in may be acted on in this request: the browser finishing
// the sign-in still carries the initiator's live login session that
// started it (the store already checked the session is alive and
// the initiator's).
func (s *Server) intentHolds(r *http.Request, in *store.GroupIntent) bool {
	if in == nil {
		return false
	}
	sid := s.sessionID(r)
	if sid == "" || sid != in.Session {
		return false
	}
	a := s.account(r)
	return a != nil && a.ID == in.Initiator
}

// groupLeave leaves the group. The account, its tokens and its
// own summaries stay; the group's summaries stay with the group.
func (s *Server) groupLeave(w http.ResponseWriter, r *http.Request) {
	if s.groupOff(w) {
		return
	}
	a := s.groupCSRF(w, r)
	if a == nil {
		return
	}
	if err := s.Store.LeaveGroup(r.Context(), a.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
		s.Log.Error("group leave", "account", a.ID, "err", err)
		http.Error(w, "internal error", 500)
		return
	}
	http.Redirect(w, r, "/group?notice=left", http.StatusSeeOther)
}

// groupZatsuSettings saves the group's 雑まとめ setting (owner
// only). Unset, the owner account's own setting applies.
func (s *Server) groupZatsuSettings(w http.ResponseWriter, r *http.Request) {
	if s.groupOff(w) {
		return
	}
	a := s.groupCSRF(w, r)
	if a == nil {
		return
	}
	g, _, err := s.Store.GroupOf(r.Context(), a.ID)
	if err != nil || g.OwnerAccountID != a.ID {
		http.Error(w, "グループの主アカウントだけが変更できます", http.StatusForbidden)
		return
	}
	blob := map[string]json.RawMessage{}
	_ = json.Unmarshal([]byte(g.SettingsJSON), &blob)
	if r.FormValue("unset") == "1" {
		delete(blob, "zatsu")
		delete(blob, "zatsu_mode")
	} else {
		mode := r.FormValue("mode")
		if mode != "short" {
			mode = "long"
		}
		blob["zatsu"], _ = json.Marshal(r.FormValue("zatsu") == "on")
		blob["zatsu_mode"], _ = json.Marshal(mode)
	}
	out, _ := json.Marshal(blob)
	if err := s.Store.SetGroupSettingsJSON(r.Context(), g.ID, string(out)); err != nil {
		http.Error(w, "internal error", 500)
		return
	}
	http.Redirect(w, r, "/group", http.StatusSeeOther)
}

// finishGroupLogin completes a linking login in finishLogin: the
// authorized account acc joins the initiator's group (created
// with the initiator as owner when there is none), its mute
// permission is recorded, and the browser stays logged in as the
// initiator. It reports whether it handled the login; false
// means fall through to the plain login (the initiator is gone).
func (s *Server) finishGroupLogin(w http.ResponseWriter, r *http.Request, initiatorID string, acc *store.Account) bool {
	if !s.groupEnabled() {
		return false // turned off meanwhile: a plain login
	}
	ctx := r.Context()
	initiator, err := s.Store.GetAccount(ctx, initiatorID)
	if err != nil {
		return false
	}
	// the token just authorized asked for the mute permission
	if err := pipeline.SetMutesOK(ctx, s.Store, acc, true); err != nil {
		s.Log.Warn("record mutes_ok", "account", acc.ID, "err", err)
	}
	dest := "/group?notice=linked"
	switch {
	case acc.ID == initiator.ID:
		dest = "/group?notice=reauth"
	default:
		_, err := s.Store.LinkAccount(ctx, secret.RandomID(12), initiator.ID, acc.ID, s.groupMaxMembers())
		switch {
		case err == nil:
			s.notifyLinked(initiator, acc, r.UserAgent())
		case errors.Is(err, store.ErrGroupFull):
			dest = "/group?error=full"
		case errors.Is(err, store.ErrInGroup):
			// already in this very group (re-authorizing another
			// member) is a success; another group is not
			if same, _ := s.Store.SameGroup(ctx, initiator.ID, acc.ID); same {
				dest = "/group?notice=reauth"
			} else {
				dest = "/group?error=in_group"
			}
		default:
			s.Log.Error("group link", "initiator", initiator.ID, "account", acc.ID, "err", err)
			dest = "/group?error=failed"
		}
	}
	// both accounts' individual daily summaries stop firing
	// while in the group, so their daily both reservations are
	// released (re-taken by the scheduler if they leave)
	_ = s.Store.ReleaseDailyReserve(ctx, initiator.ID)
	_ = s.Store.ReleaseDailyReserve(ctx, acc.ID)
	// stay logged in as the initiator: their session was never
	// replaced, and the new account's device token is stored
	// (it becomes a switching candidate on this device)
	http.Redirect(w, r, dest, http.StatusSeeOther)
	return true
}

// notifyLinked tells the account just linked, by bot DM, that it
// joined the initiator's group (like the new-device notice; nothing
// is sent without a bot).
func (s *Server) notifyLinked(initiator, acc *store.Account, ua string) {
	if s.Notify == nil {
		return
	}
	text := fmt.Sprintf("%s で、このアカウントが @%s@%s のグループに紐付けられました(%s、%s)。紐付けたアカウントからは、再認可なしにこのアカウントへ切り替えられます。心当たりがなければ、このアカウントでログインし、グループ画面から離脱してください: %s/group",
		s.Cfg.AppName, initiator.Username, initiator.Host, time.Now().Format("2006-01-02 15:04 MST"), labelOrUnknown(deviceLabel(ua)), strings.TrimSuffix(s.Cfg.BaseURL, "/"))
	go func(acc store.Account) {
		nctx, ncancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer ncancel()
		if err := s.Notify(nctx, &acc, text); err != nil {
			s.Log.Warn("group link notice", "account", acc.ID, "err", err)
		}
	}(*acc)
}

// groupDailySettings sets the group daily summary's hour (owner
// only). Turning it on reserves sources-1 slots of the owner's cap at
// once, like daily both; with no room the setting is refused
// and the old one stays. Turning it off releases the hold.
func (s *Server) groupDailySettings(w http.ResponseWriter, r *http.Request) {
	if s.groupOff(w) {
		return
	}
	a := s.groupCSRF(w, r)
	if a == nil {
		return
	}
	g, members, err := s.Store.GroupOf(r.Context(), a.ID)
	if err != nil || g.OwnerAccountID != a.ID {
		http.Error(w, "グループの主アカウントだけが変更できます", http.StatusForbidden)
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
	ownerKey := store.OwnerKey(a.Host, a.RemoteUserID)
	created := false
	if weight := pipeline.GroupSourceCount(members) - 1; hour >= 0 && weight > 0 {
		var err error
		created, err = s.Store.AcquireGroupReserve(r.Context(), g.ID, ownerKey, s.Limits().RunsPerDay, weight)
		if errors.Is(err, store.ErrLimit) {
			http.Redirect(w, r, "/group?error=daily_quota", http.StatusSeeOther)
			return
		}
		if err != nil {
			http.Error(w, "internal error", 500)
			return
		}
	}
	if err := s.Store.SetGroupDailyHour(r.Context(), g.ID, hour); err != nil {
		if created {
			_ = s.Store.ReleaseGroupReserve(r.Context(), g.ID)
		}
		http.Error(w, "internal error", 500)
		return
	}
	if hour < 0 {
		if err := s.Store.ReleaseGroupReserve(r.Context(), g.ID); err != nil {
			s.Log.Warn("release group reserve", "group", g.ID, "err", err)
		}
	}
	http.Redirect(w, r, "/group", http.StatusSeeOther)
}

// groupMemberTargets saves each member's target (owner only):
// which of their timelines the group summary reads. When the
// group daily summary is on, a change that grows the source
// count first reserves the extra slots, like setting the daily
// summary itself; without room the change is refused whole and
// the old targets stay.
func (s *Server) groupMemberTargets(w http.ResponseWriter, r *http.Request) {
	if s.groupOff(w) {
		return
	}
	a := s.groupCSRF(w, r)
	if a == nil {
		return
	}
	g, members, err := s.Store.GroupOf(r.Context(), a.ID)
	if err != nil || g.OwnerAccountID != a.ID {
		http.Error(w, "グループの主アカウントだけが変更できます", http.StatusForbidden)
		return
	}
	next := make([]store.GroupMember, len(members))
	copy(next, members)
	for i := range next {
		next[i].Target = store.NormalizeMemberTarget(r.FormValue("target_" + next[i].Account.ID))
	}
	oldWeight := pipeline.GroupSourceCount(members) - 1
	newWeight := pipeline.GroupSourceCount(next) - 1
	ownerKey := store.OwnerKey(a.Host, a.RemoteUserID)
	created := false
	if g.DailyHour.Valid && newWeight != oldWeight {
		if newWeight > 0 {
			var err error
			created, err = s.Store.AcquireGroupReserve(r.Context(), g.ID, ownerKey, s.Limits().RunsPerDay, newWeight)
			if errors.Is(err, store.ErrLimit) {
				http.Redirect(w, r, "/group?error=target_quota", http.StatusSeeOther)
				return
			}
			if err != nil {
				http.Error(w, "internal error", 500)
				return
			}
		} else {
			// down to the free slot alone: the hold goes
			_ = s.Store.ReleaseGroupReserve(r.Context(), g.ID)
		}
	}
	for _, m := range next {
		if err := s.Store.SetGroupMemberTarget(r.Context(), g.ID, m.Account.ID, m.Target); err != nil {
			// put the reservation back as it was, best effort
			if g.DailyHour.Valid {
				switch {
				case created:
					_ = s.Store.ReleaseGroupReserve(r.Context(), g.ID)
				case oldWeight > 0:
					_, _ = s.Store.AcquireGroupReserve(r.Context(), g.ID, ownerKey, s.Limits().RunsPerDay, oldWeight)
				}
			}
			s.Log.Error("group member target", "group", g.ID, "account", m.Account.ID, "err", err)
			http.Error(w, "internal error", 500)
			return
		}
	}
	http.Redirect(w, r, "/group", http.StatusSeeOther)
}
