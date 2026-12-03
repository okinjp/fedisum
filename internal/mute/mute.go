// Package mute applies a user's own Misskey mutes to fedisum's summary
// pages: muted and blocked users, muted instances, (soft and hard) muted
// words, renote mutes and channel mutes. Passive runs are built without the
// user's token, so their note lists are filtered when the user views them,
// using lists read with the token they registered (read:account,
// read:mutes, read:blocks, read:channels).
package mute

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"

	"gitlab.com/okin-jp-group/fedisum/internal/misskey"
)

// Filters is stored as JSON on the account (accounts.filters_json).
type Filters struct {
	Words     [][]string `json:"words,omitempty"`     // each entry: all keywords must appear
	Regexps   []string   `json:"regexps,omitempty"`   // "/re/flags" as Misskey stores them
	Instances []string   `json:"instances,omitempty"` // muted hosts, lowercase
	Users     []string   `json:"users,omitempty"`     // muted or blocked, "user@host" lowercase
	// RenoteMuted: users whose renotes are muted ("user@host" lowercase).
	RenoteMuted []string `json:"renote_muted,omitempty"`
	// Channels: muted channel ids. NoChannels is set when the token cannot
	// read them (registered before read:channels was asked for).
	Channels   []string `json:"channels,omitempty"`
	NoChannels bool     `json:"no_channels,omitempty"`

	res []*regexp.Regexp
}

// maxPages bounds mute/list and blocking/list paging (100 per page).
const maxPages = 20

// Fetch reads the token owner's filters. home is the user's own server; it
// is the host of users Misskey reports with host null.
func Fetch(ctx context.Context, c *misskey.Client, home string) (*Filters, error) {
	me, err := c.MeFilters(ctx)
	if err != nil {
		return nil, err
	}
	f := &Filters{}
	for _, list := range [][]json.RawMessage{me.MutedWords, me.HardMutedWords} {
		for _, raw := range list {
			var words []string
			var re string
			switch {
			case json.Unmarshal(raw, &words) == nil:
				var clean []string
				for _, w := range words {
					if w != "" {
						clean = append(clean, w)
					}
				}
				if len(clean) > 0 {
					f.Words = append(f.Words, clean)
				}
			case json.Unmarshal(raw, &re) == nil && re != "":
				f.Regexps = append(f.Regexps, re)
			}
		}
	}
	for _, h := range me.MutedInstances {
		f.Instances = append(f.Instances, strings.ToLower(strings.TrimSpace(h)))
	}
	muted, err := c.MuteList(ctx, maxPages)
	if err != nil {
		return nil, err
	}
	blocked, err := c.BlockingList(ctx, maxPages)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, u := range append(muted, blocked...) {
		a := Canon(u.Acct(), home)
		if !seen[a] {
			seen[a] = true
			f.Users = append(f.Users, a)
		}
	}
	rmuted, err := c.RenoteMuteList(ctx, maxPages)
	if err != nil {
		return nil, err
	}
	seen = map[string]bool{}
	for _, u := range rmuted {
		a := Canon(u.Acct(), home)
		if !seen[a] {
			seen[a] = true
			f.RenoteMuted = append(f.RenoteMuted, a)
		}
	}
	chs, err := c.ChannelMuteList(ctx)
	var ae *misskey.APIError
	switch {
	case err == nil:
		for _, ch := range chs {
			f.Channels = append(f.Channels, ch.ID)
		}
	case misskey.IsAuthError(err), errors.As(err, &ae) && ae.Status == 404:
		// Token without read:channels (registered earlier) or a server
		// without channel mutes: the rest of the filters still apply.
		f.NoChannels = true
	default:
		return nil, err
	}
	return f, nil
}

// Note is what the page knows about a listed note.
type Note struct {
	Acct string // author, canonical "user@host"
	Text string // cw + "\n" + text, raw
	// RenotedBy (canonical accts) and OnlyRenote: the note reached the
	// timeline only through these users' pure renotes.
	RenotedBy  []string
	OnlyRenote bool
	Channel    string // channel id, if posted to a channel
}

// HidesNote is Hides plus renote and channel mutes: a note that is on the
// timeline only as renotes is hidden when every renoter is renote-muted (or
// muted / blocked), and a note in a muted channel is hidden.
func (f *Filters) HidesNote(n Note) bool {
	if f == nil {
		return false
	}
	if f.Hides(n.Acct, n.Text) {
		return true
	}
	if n.Channel != "" && slices.Contains(f.Channels, n.Channel) {
		return true
	}
	if n.OnlyRenote && len(n.RenotedBy) > 0 {
		for _, r := range n.RenotedBy {
			if !slices.Contains(f.RenoteMuted, r) && !slices.Contains(f.Users, r) {
				return false
			}
		}
		return true
	}
	return false
}

// Parse loads stored filters.
func Parse(s string) (*Filters, error) {
	var f Filters
	if err := json.Unmarshal([]byte(s), &f); err != nil {
		return nil, err
	}
	return &f, nil
}

func (f *Filters) JSON() string {
	b, _ := json.Marshal(f)
	return string(b)
}

// Canon turns "@user" / "@user@host" (as seen from server `local`) into
// "user@host", lowercase.
func Canon(acct, local string) string {
	a := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(acct), "@"))
	if a == "" {
		return ""
	}
	if !strings.Contains(a, "@") {
		a += "@" + strings.ToLower(local)
	}
	return a
}

var reLiteral = regexp.MustCompile(`^/(.+)/(.*)$`)

func (f *Filters) compile() {
	if f.res != nil || len(f.Regexps) == 0 {
		return
	}
	f.res = []*regexp.Regexp{}
	for _, s := range f.Regexps {
		m := reLiteral.FindStringSubmatch(s)
		if m == nil {
			continue
		}
		flags := ""
		for _, c := range m[2] {
			if c == 'i' || c == 'm' || c == 's' {
				flags += string(c)
			}
		}
		expr := m[1]
		if flags != "" {
			expr = "(?" + flags + ")" + expr
		}
		// Misskey uses RE2 too, so the syntax carries over; skip anything
		// Go cannot compile rather than failing the page.
		if re, err := regexp.Compile(expr); err == nil {
			f.res = append(f.res, re)
		}
	}
}

// Hides reports whether a note by canonical acct with text (cw + "\n" +
// text) should be hidden.
func (f *Filters) Hides(acct, text string) bool {
	if f == nil {
		return false
	}
	for _, u := range f.Users {
		if u == acct {
			return true
		}
	}
	if i := strings.LastIndexByte(acct, '@'); i >= 0 {
		host := acct[i+1:]
		for _, h := range f.Instances {
			if h == host {
				return true
			}
		}
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return false
	}
	for _, ws := range f.Words {
		all := true
		for _, w := range ws {
			if !strings.Contains(text, w) {
				all = false
				break
			}
		}
		if all {
			return true
		}
	}
	f.compile()
	for _, re := range f.res {
		if re.MatchString(text) {
			return true
		}
	}
	return false
}
