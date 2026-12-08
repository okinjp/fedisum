package pipeline

import (
	"context"
	"errors"
	"fmt"
	"time"

	"gitlab.com/okin-jp-group/fedisum/internal/fedi"
	"gitlab.com/okin-jp-group/fedisum/internal/misskey"
	"gitlab.com/okin-jp-group/fedisum/internal/store"
)

// msgLinkLost is the bot's one DM when an account has no working token
// left (design memo §12): the registration is deleted, as before.
const msgLinkLost = "fedisum との連携が切れたため、まとめを止めて登録データを削除しました。Web から再ログインすると再開できます: "

// tokenWorked records that the run's token answered (at most once a
// minute per token), so runs keep choosing it and accounts.token_enc keeps
// a working copy for a rollback.
func (e *Engine) tokenWorked(ctx context.Context, s *runSource) {
	seen := map[string]bool{}
	for i := range s.specs {
		tk := s.specs[i].tok
		if tk == nil || seen[tk.ID] {
			continue
		}
		seen[tk.ID] = true
		if tk.TokenHash != "" && store.Now()-tk.LastOKMs < 60_000 {
			continue
		}
		if err := e.Store.TokenWorked(ctx, tk, s.specs[i].hash); err != nil {
			e.Log.Warn("token: record success", "account", tk.AccountID, "err", err)
		}
	}
}

// tokenRejected handles a 401 to the run's token. A token replaced or
// dropped since the step began is not held against the account: the step
// runs again at once with the current best token (§11 A-2). Otherwise the
// token is dropped (with the sessions using it) and the step retried with
// another token; with none left the run fails, the bot tells the user once
// and the registration is deleted.
func (e *Engine) tokenRejected(ctx context.Context, r *store.Run, s *runSource) error {
	cur, err := e.Store.Token(ctx, s.tok.ID)
	if errors.Is(err, store.ErrNotFound) || (err == nil && cur.TokenHash != "" && cur.TokenHash != s.hash) {
		e.Log.Info("token replaced during the step; retrying", "run", r.ID)
		return e.Store.Defer(ctx, r.ID, store.Now(), "token replaced; retrying")
	}
	if err != nil {
		return err
	}
	left, err := e.Store.DropToken(ctx, s.tok)
	if err != nil {
		return err
	}
	if left > 0 {
		e.Log.Info("token rejected (401); dropped, another token left", "run", r.ID, "left", left)
		return e.Store.Defer(ctx, r.ID, store.Now(), "token rejected; trying another")
	}
	failed, err := e.Store.Fail(ctx, r.ID, "user token rejected by server (revoked?)", store.Now(), 1)
	if err != nil {
		return err
	}
	if failed {
		e.notifyFailed(ctx, r.ID, msgLinkLost+RegisterURL(e.Opt.BaseURL, s.acc.Host, ""))
	}
	// the notice needs the account to find the recipient: delete after it
	e.Log.Info("no working token left; account deleted", "run", r.ID)
	return e.Store.DeleteAccount(ctx, s.acc.ID)
}

// DMAccount sends a direct (specified) note from the bot to a registered
// user (Misskey or, federated, Mastodon).
func DMAccount(ctx context.Context, bot *misskey.Client, acc *store.Account, text string) error {
	u, err := bot.UserByName(ctx, acc.Username, acc.Host)
	if err != nil {
		return fmt.Errorf("resolve %s@%s on bot server: %w", acc.Username, acc.Host, err)
	}
	return SendDM(ctx, bot, misskey.NoteCreate{Visibility: "specified", Text: u.Acct() + " " + text, VisibleUserIDs: []string{u.ID}})
}

// Revocation retry: 1, 2, 4 ... minutes, at most an hour apart; given up
// after store.RevokeKeep.
func revokeBackoff(attempts int) time.Duration {
	d := time.Minute << min(attempts, 6)
	return min(d, time.Hour)
}

// RevokeTokens revokes the tokens waiting in token_revocations whose time
// has come (replaced at a login, evicted, ended, or of a deleted account).
// A token still in use by an account is never revoked. A server that
// refuses (the token already invalid, revocation not supported: 4xx) ends
// the attempt; network errors, 429 and 5xx are retried until RevokeKeep.
// It returns how many it handled.
func (e *Engine) RevokeTokens(ctx context.Context) (int, error) {
	e.defaults()
	// hashes of tokens copied by the schema migration (needed to tell a
	// token in use from one to revoke)
	if un, err := e.Store.UnhashedTokens(ctx, 50); err == nil {
		for _, t := range un {
			if tok, err := e.Box.Open(t.TokenEnc); err == nil {
				_ = e.Store.SetTokenHash(ctx, t.ID, store.TokenHash(tok))
			}
		}
	}
	due, err := e.Store.DueRevocations(ctx, store.Now(), 20)
	if err != nil {
		return 0, err
	}
	for _, rv := range due {
		tok, err := e.Box.Open(rv.TokenEnc)
		if err != nil {
			e.Log.Warn("revoke: cannot decrypt; dropped", "host", rv.Host)
			_ = e.Store.DoneRevocation(ctx, rv.ID)
			continue
		}
		hash := rv.TokenHash
		if hash == "" {
			hash = store.TokenHash(tok)
		}
		if inUse, err := e.Store.TokenInUse(ctx, rv.Host, hash); err != nil {
			return 0, err
		} else if inUse {
			_ = e.Store.DoneRevocation(ctx, rv.ID) // §11 A-4: never the current token
			continue
		}
		rctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		err = e.revoke(rctx, rv, tok)
		cancel()
		switch {
		case err == nil:
			_ = e.Store.DoneRevocation(ctx, rv.ID)
		case isClientRefusal(err):
			e.Log.Info("revoke: refused by the server; given up", "host", rv.Host, "api", rv.API, "err", err)
			_ = e.Store.DoneRevocation(ctx, rv.ID)
		case store.Now()-rv.CreatedMs > store.RevokeKeep.Milliseconds():
			e.Log.Warn("revoke: still failing; given up", "host", rv.Host, "err", err)
			_ = e.Store.DoneRevocation(ctx, rv.ID)
		default:
			_ = e.Store.RetryRevocation(ctx, rv.ID, time.Now().Add(revokeBackoff(rv.Attempts)).UnixMilli())
		}
	}
	return len(due), nil
}

var errNoApp = errors.New("no OAuth registration for the host")

func (e *Engine) revoke(ctx context.Context, rv store.Revocation, tok string) error {
	switch rv.API {
	case store.APIMastodon:
		app, err := e.Store.OAuthAppOf(ctx, rv.Host)
		if err != nil {
			return errNoApp
		}
		sec, err := e.Box.Open(app.ClientSecretEnc)
		if err != nil {
			return errNoApp
		}
		return e.NewMastodon(rv.Host, "").RevokeToken(ctx, app.RevokeEndpoint, app.ClientID, sec, tok)
	default:
		// Misskey: a third-party token may revoke itself (develop as of
		// 2026-12; older releases answer 4xx, which ends the attempt)
		return e.NewClient(rv.Host, tok).RevokeToken(ctx, tok)
	}
}

// isClientRefusal: a 4xx other than 429 (the token is already invalid, or
// the server does not let it be revoked this way), or no registration to
// revoke with.
func isClientRefusal(err error) bool {
	if errors.Is(err, errNoApp) {
		return true
	}
	if _, limited := fedi.RetryAfter(err); limited {
		return false
	}
	var se interface{ HTTPStatus() int }
	if errors.As(err, &se) {
		s := se.HTTPStatus()
		return s >= 400 && s < 500
	}
	return false
}
