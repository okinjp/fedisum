package fedi_test

import (
	"fmt"
	"testing"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/fedi"
	"gitlab.com/okin-jp-group/fedisum/internal/misskey"
)

func TestErrorClassification(t *testing.T) {
	wrap := func(err error) error { return fmt.Errorf("step: %w", err) }
	cases := []struct {
		err           error
		auth, revoked bool
		limited       bool
	}{
		{wrap(&misskey.APIError{Status: 401}), true, true, false},
		{wrap(&misskey.APIError{Status: 403}), true, false, false},
		{wrap(&misskey.APIError{Status: 404}), false, false, false},
		{wrap(&misskey.RateLimitError{RetryAfter: 3 * time.Second}), false, false, true},
		{fmt.Errorf("plain"), false, false, false},
	}
	for i, c := range cases {
		if got := fedi.IsAuthError(c.err); got != c.auth {
			t.Errorf("%d auth=%v", i, got)
		}
		if got := fedi.IsTokenRevoked(c.err); got != c.revoked {
			t.Errorf("%d revoked=%v", i, got)
		}
		d, ok := fedi.RetryAfter(c.err)
		if ok != c.limited || (ok && d != 3*time.Second) {
			t.Errorf("%d retry=%v %v", i, d, ok)
		}
	}
}
