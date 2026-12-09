package fedi

import (
	"context"
	"errors"
	"time"
)

// DefaultMutePageDelay is the pause between two pages of a mute list
// (review M6): a long list is many requests to the user's own server.
const DefaultMutePageDelay = 300 * time.Millisecond

// ErrMutesTruncated is returned by Reader.Mutes, with the entries read
// so far, when the list is longer than the pages it reads: the list is
// incomplete.
var ErrMutesTruncated = errors.New("mute list longer than the pages read")

// MutePacing is how a Reader waits between mute-list pages. Delay 0 is
// DefaultMutePageDelay and a negative one none; Sleep waits (nil: a
// timer that gives up when ctx ends). Tests and the engine inject both.
type MutePacing struct {
	Delay time.Duration
	Sleep func(ctx context.Context, d time.Duration) error
}

// Wait pauses before the next page.
func (p MutePacing) Wait(ctx context.Context) error {
	d := p.Delay
	if d == 0 {
		d = DefaultMutePageDelay
	}
	if d < 0 {
		return ctx.Err()
	}
	if p.Sleep != nil {
		return p.Sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
