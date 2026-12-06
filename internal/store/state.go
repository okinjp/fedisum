package store

import (
	"context"
	"database/sql"
	"errors"

	"gitlab.com/okin-jp-group/fedisum/internal/llm"
)

// Store is an llm.StateStore: each provider's rate-limit state is one small
// JSON value ({"until":…,"fails":…}) in llm_state, so a restart or the next
// cron "work" process sees it, and concurrent processes update it one at a
// time. It is written only when a 429/401/403 arrives and on the first
// success after unexplained 429s.
var _ llm.StateStore = (*Store)(nil)

// UpdateLLMState reads the provider's state, applies fn and writes it back
// in one transaction. The transaction starts with a write (insert-or-ignore
// of the row), which takes SQLite's write lock (waiting up to busy_timeout)
// or MySQL's and PostgreSQL's row lock before the read, so two processes
// never both read the old state and overwrite each other. (On PostgreSQL a
// concurrent first insert makes the insert-or-ignore wait, and the
// SELECT ... FOR UPDATE after it then reads the winner's row.)
func (s *Store) UpdateLLMState(ctx context.Context, provider string, fn func(*llm.State) error) (err error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()
	if _, err = tx.ExecContext(ctx, s.stateInitSQL(), provider, "{}"); err != nil {
		return err
	}
	var raw string
	if err = tx.QueryRowContext(ctx, s.stateReadSQL(), provider).Scan(&raw); err != nil {
		return err
	}
	st, err := llm.ParseState(raw)
	if err != nil {
		st = llm.State{} // a corrupt value must not wedge the provider forever
	}
	if err = fn(&st); err != nil {
		return err
	}
	out, err := llm.MarshalState(st)
	if err != nil {
		return err
	}
	if out != raw {
		if _, err = tx.ExecContext(ctx, `UPDATE llm_state SET state=? WHERE provider=?`, out, provider); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// LoadLLMState returns the stored state of a provider (zero if none). It
// only reads: checking a provider before each request writes nothing.
func (s *Store) LoadLLMState(ctx context.Context, provider string) (llm.State, error) {
	var raw string
	err := s.DB.QueryRowContext(ctx, `SELECT state FROM llm_state WHERE provider=?`, provider).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return llm.State{}, nil
	}
	if err != nil {
		return llm.State{}, err
	}
	return llm.ParseState(raw)
}

func (s *Store) stateInitSQL() string {
	return s.Dialect.Upsert("llm_state", []string{"provider", "state"}, []string{"provider"})
}

func (s *Store) stateReadSQL() string {
	return `SELECT state FROM llm_state WHERE provider=?` + s.Dialect.ForUpdate()
}
