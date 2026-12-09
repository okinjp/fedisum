package store

import (
	"context"
	"database/sql"
	"errors"
)

// Group linking intent (review H1, 2026-12-09).
//
// "Add an account to my group" is recorded on the server, on the
// sign-in in progress that the linking started (its miauth_sessions
// or oauth_states row), as the initiator's account id and the id of
// the login session that pressed the button. Nothing about it rides
// in a cookie. The callback takes the intent with the row, and the
// store hands it back only while that session is still alive and
// still the initiator's; the web layer then also checks that the
// browser finishing the sign-in carries that very session. A plain
// login starts a row without an intent, so it can never link.
//
// Logging out, switching accounts, and starting a plain login clear
// the session's intents (ClearGroupIntents); an expired session's
// intent is dropped at the callback, and the rows themselves go
// with the sign-ins' own TTLs.

// GroupIntent is a linking intent: who pressed the button, from
// which login session.
type GroupIntent struct {
	Initiator string // account id
	Session   string // web_sessions.id of the initiator's session
}

// PutGroupSession is PutSession for a linking (or mute
// re-authorization) sign-in: the MiAuth session carries the intent.
func (s *Store) PutGroupSession(ctx context.Context, session, host string, in GroupIntent) error {
	if err := s.roomForPending(ctx, "miauth_sessions", miauthKeep); err != nil {
		return err
	}
	_, err := s.DB.ExecContext(ctx, `INSERT INTO miauth_sessions(session,host,created_ms,group_initiator,group_session) VALUES(?,?,?,?,?)`,
		session, host, Now(), in.Initiator, in.Session)
	return err
}

// PutGroupOAuthState is PutOAuthState for a linking sign-in.
func (s *Store) PutGroupOAuthState(ctx context.Context, state, host, verifierEnc string, in GroupIntent) error {
	if err := s.roomForPending(ctx, "oauth_states", OAuthStateTTL); err != nil {
		return err
	}
	_, err := s.DB.ExecContext(ctx, `INSERT INTO oauth_states(state,host,verifier_enc,created_ms,group_initiator,group_session) VALUES(?,?,?,?,?,?)`,
		state, host, verifierEnc, Now(), in.Initiator, in.Session)
	return err
}

// TakeSessionIntent is TakeSession also returning the session's
// linking intent: nil for a plain login, or when the intent was
// cleared or its login session is gone, expired or no longer the
// initiator's.
func (s *Store) TakeSessionIntent(ctx context.Context, session string) (string, *GroupIntent, error) {
	var ini, sess sql.NullString
	err := s.DB.QueryRowContext(ctx, `SELECT group_initiator, group_session FROM miauth_sessions WHERE session=?`, session).Scan(&ini, &sess)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", nil, err
	}
	host, err := s.TakeSession(ctx, session)
	if err != nil {
		return "", nil, err
	}
	return host, s.liveIntent(ctx, ini, sess), nil
}

// TakeOAuthStateIntent is TakeOAuthState also returning the linking
// intent (as TakeSessionIntent).
func (s *Store) TakeOAuthStateIntent(ctx context.Context, state string) (host, verifierEnc string, in *GroupIntent, err error) {
	var ini, sess sql.NullString
	err = s.DB.QueryRowContext(ctx, `SELECT group_initiator, group_session FROM oauth_states WHERE state=?`, state).Scan(&ini, &sess)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", "", nil, err
	}
	host, verifierEnc, err = s.TakeOAuthState(ctx, state)
	if err != nil {
		return "", "", nil, err
	}
	return host, verifierEnc, s.liveIntent(ctx, ini, sess), nil
}

// liveIntent keeps an intent only while its login session is alive
// and still the initiator's.
func (s *Store) liveIntent(ctx context.Context, ini, sess sql.NullString) *GroupIntent {
	if !ini.Valid || !sess.Valid || ini.String == "" || sess.String == "" {
		return nil
	}
	if acc, err := s.WebSession(ctx, sess.String); err != nil || acc != ini.String {
		return nil
	}
	return &GroupIntent{Initiator: ini.String, Session: sess.String}
}

// ClearGroupIntents drops the linking intents started from login
// session sessionID (logout, switching, a plain login): the sign-ins
// stay, as plain ones, so finishing one cannot link anything.
func (s *Store) ClearGroupIntents(ctx context.Context, sessionID string) error {
	if sessionID == "" {
		return nil
	}
	for _, t := range []string{"miauth_sessions", "oauth_states"} {
		if _, err := s.DB.ExecContext(ctx, `UPDATE `+t+` SET group_initiator=NULL, group_session=NULL WHERE group_session=?`, sessionID); err != nil {
			return err
		}
	}
	return nil
}

// addGroupIntentColumns (part of schema step 6): the linking intent
// columns of the sign-ins in progress. Idempotent (tables created and columns
// added unless present; the baseline and step 2 normally made the
// tables already).
func addGroupIntentColumns(ctx context.Context, s *Store, q Querier) error {
	for _, ddl := range []string{
		`CREATE TABLE IF NOT EXISTS miauth_sessions (session VARCHAR(64) PRIMARY KEY, host VARCHAR(255) NOT NULL, created_ms BIGINT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS oauth_states (state VARCHAR(64) PRIMARY KEY, host VARCHAR(255) NOT NULL, verifier_enc ` + s.Dialect.textType() + ` NOT NULL, created_ms BIGINT NOT NULL)`,
	} {
		if _, err := q.ExecContext(ctx, ddl); err != nil {
			return err
		}
	}
	for _, t := range []string{"miauth_sessions", "oauth_states"} {
		if _, err := addColumnIfMissing(ctx, s, q, t, "group_initiator", "VARCHAR(32)"); err != nil {
			return err
		}
		if _, err := addColumnIfMissing(ctx, s, q, t, "group_session", "VARCHAR(64)"); err != nil {
			return err
		}
	}
	return nil
}
