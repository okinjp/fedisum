// Package fedi is the boundary between the pipeline and the API a user's
// server speaks (Misskey now, the Mastodon API later). A Reader reads with
// the user's own token and never writes: delivery is the bot's job.
package fedi

import (
	"context"
	"errors"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/norm"
)

// Item is one entry of a timeline page. Note is nil when the entry cannot
// be summarized (norm rejected it); its time still counts for the period.
type Item struct {
	ID        string
	CreatedMs int64
	Note      *norm.NormNote
}

// Page is one page of a timeline, newest first. Next is the cursor for the
// following (older) page; Last means there is none.
type Page struct {
	Items []Item
	Next  string
	Last  bool
}

// Me is the token owner.
type Me struct {
	ID       string
	Username string
	Lang     string // the user's language setting as the server reports it ("ja-JP"), may be empty
}

// Author is what screening needs to know about a note's author.
type Author struct {
	ID    string
	NoBot bool // #nobot in the profile
}

// Timeline kinds (Reader.Timeline).
const (
	KindHTL = "htl" // the home timeline
	KindLTL = "ltl" // the local timeline of the user's server
)

// ErrUnsupportedKind is returned by Timeline for a kind the reader does
// not implement.
var ErrUnsupportedKind = errors.New("unsupported timeline kind")

// Reader reads a user's timeline with their own token.
type Reader interface {
	Me(ctx context.Context) (*Me, error)
	// Timeline returns the page of the given kind (KindHTL / KindLTL)
	// older than cursor ("" = newest).
	Timeline(ctx context.Context, kind, cursor string) (*Page, error)
	// Mentions returns the page older than cursor ("" = newest).
	Mentions(ctx context.Context, cursor string) (*Page, error)
	// Authors looks up at most 100 users; unknown ids are left out.
	Authors(ctx context.Context, ids []string) ([]Author, error)
	// Mutes lists the accounts the token owner has muted, as
	// norm.AuthorKey identities ("user@host", lower-cased; the
	// owner's own server filled in for its local users). It needs
	// the mute-list permission (Misskey read:mutes, Mastodon
	// read:mutes), which only the group-linking login asks for:
	// a token without it gets an auth error. The list is read
	// once per run, at screening, kept in memory only and never
	// stored (the group mute union, docs/COMMON_COMPONENTS_DESIGN.md
	// C6). Pages are paced (MutePacing); a list past the pages read
	// returns what was read with ErrMutesTruncated.
	Mutes(ctx context.Context) ([]string, error)
}

// statusError is implemented by API errors that carry the HTTP status.
type statusError interface{ HTTPStatus() int }

// rateLimited is implemented by errors of a 429 reply.
type rateLimited interface{ RetryAfterDuration() time.Duration }

func status(err error) int {
	var se statusError
	if errors.As(err, &se) {
		return se.HTTPStatus()
	}
	return 0
}

// IsAuthError reports that the server refused the token (401 or 403).
func IsAuthError(err error) bool { s := status(err); return s == 401 || s == 403 }

// IsTokenRevoked reports a 401: the token is no longer accepted (revoked,
// or the account is gone). A 403 (a missing permission) is not.
func IsTokenRevoked(err error) bool { return status(err) == 401 }

// RetryAfter reports a rate-limit reply and how long to wait.
func RetryAfter(err error) (time.Duration, bool) {
	var rl rateLimited
	if errors.As(err, &rl) {
		return rl.RetryAfterDuration(), true
	}
	return 0, false
}
