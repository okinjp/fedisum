package norm

import (
	"strings"

	"gitlab.com/okin-jp-group/fedisum/internal/htmltext"
	"gitlab.com/okin-jp-group/fedisum/internal/mastodon"
	"gitlab.com/okin-jp-group/fedisum/internal/mfm"
)

// MastodonVis maps a Mastodon API visibility to fedisum's (Misskey's)
// names. kmyblue's public_unlisted counts as home; its login (visible to
// the server's logged-in users) is kept as "login" (summarized like home,
// but the page then needs the owner's login). limited, mutual and unknown
// values are returned as they are, and Decide excludes them.
func MastodonVis(v string) string {
	switch v {
	case "public":
		return "public"
	case "unlisted", "public_unlisted":
		return "home"
	case "private":
		return "followers"
	case "direct":
		return "specified"
	case "login":
		return "login"
	}
	if v == "" {
		return "unknown"
	}
	return v
}

// HasNoBotHTML is HasNoBot for an HTML profile note (Mastodon API).
func HasNoBotHTML(note string) bool {
	t := htmltext.Text(note)
	return HasNoBot(&t)
}

// FromStatus normalizes a Mastodon API status. A boost is folded into the
// boosted status with RenotedBy set. A status hidden by one of the user's
// filters (filter_action "hide") is unusable; a "warn" (or "blur") filter
// makes it a CW labelled with the filter's title. Quotes are ordinary
// statuses with their own text, like Misskey's quote renotes.
func FromStatus(s mastodon.Status) (NormNote, bool) {
	src := s
	var renotedBy []string
	if s.Reblog != nil {
		src = *s.Reblog
		renotedBy = []string{"@" + s.Account.Acct}
	}
	cw := src.SpoilerText
	filterTitle, filtered := "", false
	for _, f := range append(append([]mastodon.FilterResult{}, s.Filtered...), src.Filtered...) {
		if f.Filter.FilterAction == "hide" {
			return NormNote{}, false
		}
		filtered = true
		if filterTitle == "" {
			filterTitle = f.Filter.Title
		}
	}
	if cw == "" && filtered { // warn / blur: hidden behind the filter's title
		cw = filterTitle
		if cw == "" {
			cw = "filtered"
		}
	}
	body := htmltext.Text(src.Content)
	raw := cw
	if body != "" {
		raw += "\n" + body
	}
	var alts []string
	for _, m := range src.Media {
		if m.Description != nil && *m.Description != "" {
			if alt := mfm.Truncate(mfm.Strip(*m.Description), 80); alt != "" {
				alts = append(alts, alt)
			}
		}
	}
	reactions := src.FavouritesCount
	for _, r := range src.EmojiReactions {
		reactions += r.Count
	}
	url := src.URI
	if src.URL != nil && *src.URL != "" {
		url = *src.URL
	}
	nn := NormNote{
		ID:         src.ID,
		CreatedMs:  src.CreatedAt.UnixMilli(),
		AuthorID:   src.Account.ID,
		Author:     "@" + src.Account.Acct,
		IsBot:      src.Account.Bot,
		Text:       mfm.Truncate(mfm.Strip(body), MaxTextRunes),
		Vis:        MastodonVis(src.Visibility),
		FilesAlt:   strings.Join(alts, " / "),
		Reactions:  reactions,
		Renotes:    src.ReblogsCount,
		Replies:    src.RepliesCount,
		RenotedBy:  renotedBy,
		OnlyRenote: renotedBy != nil,
		URL:        url,
		Raw:        truncRunes(strings.TrimSpace(raw), MaxRawRunes),
	}
	if src.InReplyToID != nil {
		nn.ReplyID = *src.InReplyToID
	}
	if cw != "" {
		nn.HasCW = true
		nn.CW = mfm.Truncate(mfm.Strip(cw), 60)
	}
	if nn.ID == "" || src.Account.ID == "" {
		return nn, false
	}
	nn.LowSignal = isLowSignal(nn)
	return nn, true
}
