package web

import (
	"context"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/signin"
)

// detectAs is a Server.Detect that finds method on every host.
func detectAs(method string) func(context.Context, string) (*signin.Result, error) {
	return func(_ context.Context, host string) (*signin.Result, error) {
		api := "misskey"
		if method == signin.MethodMastodonOAuth {
			api = "mastodon"
		}
		return &signin.Result{Host: host, API: api, Method: method}, nil
	}
}

func timeAfter() <-chan time.Time { return time.After(10 * time.Millisecond) }
