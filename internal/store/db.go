package store

import (
	"context"
	"database/sql"
	"time"
)

// DB wraps the *sql.DB behind a Store. Every statement in this package is
// written once, with ? placeholders and backtick-quoted identifiers (the
// SQLite/MySQL form); the wrapper rewrites each statement for the store's
// dialect just before it reaches the driver (Dialect.rebind: PostgreSQL
// gets $1, $2, ... and double-quoted identifiers, the other dialects get
// the text unchanged). Keeping the rewrite here, in the one type all
// statements pass through, means no call site can forget it.
//
// The method set mirrors the parts of *sql.DB this package and its tests
// use, so s.DB.ExecContext and friends read as before. SQLDB is the escape
// hatch to the raw handle; statements sent through it are not rewritten.
type DB struct {
	db      *sql.DB
	dialect Dialect
}

func wrapDB(db *sql.DB, d Dialect) *DB { return &DB{db: db, dialect: d} }

// SQLDB returns the wrapped *sql.DB, for the embedder that opened it.
// Queries sent through it bypass the dialect rewrite.
func (d *DB) SQLDB() *sql.DB { return d.db }

func (d *DB) Close() error { return d.db.Close() }

func (d *DB) PingContext(ctx context.Context) error { return d.db.PingContext(ctx) }

func (d *DB) SetMaxOpenConns(n int) { d.db.SetMaxOpenConns(n) }

func (d *DB) SetMaxIdleConns(n int) { d.db.SetMaxIdleConns(n) }

func (d *DB) SetConnMaxLifetime(dur time.Duration) { d.db.SetConnMaxLifetime(dur) }

func (d *DB) ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error) {
	return d.db.ExecContext(ctx, d.dialect.rebind(q), args...)
}

func (d *DB) Exec(q string, args ...any) (sql.Result, error) {
	return d.ExecContext(context.Background(), q, args...)
}

func (d *DB) QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	return d.db.QueryContext(ctx, d.dialect.rebind(q), args...)
}

func (d *DB) Query(q string, args ...any) (*sql.Rows, error) {
	return d.QueryContext(context.Background(), q, args...)
}

func (d *DB) QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row {
	return d.db.QueryRowContext(ctx, d.dialect.rebind(q), args...)
}

func (d *DB) QueryRow(q string, args ...any) *sql.Row {
	return d.QueryRowContext(context.Background(), q, args...)
}

// PrepareContext prepares the rewritten statement; the returned *sql.Stmt
// needs no further rewriting.
func (d *DB) PrepareContext(ctx context.Context, q string) (*sql.Stmt, error) {
	return d.db.PrepareContext(ctx, d.dialect.rebind(q))
}

func (d *DB) Prepare(q string) (*sql.Stmt, error) {
	return d.PrepareContext(context.Background(), q)
}

func (d *DB) BeginTx(ctx context.Context, opts *sql.TxOptions) (*Tx, error) {
	tx, err := d.db.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &Tx{tx: tx, dialect: d.dialect}, nil
}

// Conn reserves one connection, as *sql.DB.Conn does; statements on it are
// rewritten the same way (the export snapshot runs on one connection).
func (d *DB) Conn(ctx context.Context) (*Conn, error) {
	conn, err := d.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	return &Conn{conn: conn, dialect: d.dialect}, nil
}

// Tx wraps a *sql.Tx the way DB wraps a *sql.DB.
type Tx struct {
	tx      *sql.Tx
	dialect Dialect
}

func (t *Tx) ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error) {
	return t.tx.ExecContext(ctx, t.dialect.rebind(q), args...)
}

func (t *Tx) Exec(q string, args ...any) (sql.Result, error) {
	return t.ExecContext(context.Background(), q, args...)
}

func (t *Tx) QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	return t.tx.QueryContext(ctx, t.dialect.rebind(q), args...)
}

func (t *Tx) Query(q string, args ...any) (*sql.Rows, error) {
	return t.QueryContext(context.Background(), q, args...)
}

func (t *Tx) QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row {
	return t.tx.QueryRowContext(ctx, t.dialect.rebind(q), args...)
}

func (t *Tx) QueryRow(q string, args ...any) *sql.Row {
	return t.QueryRowContext(context.Background(), q, args...)
}

func (t *Tx) PrepareContext(ctx context.Context, q string) (*sql.Stmt, error) {
	return t.tx.PrepareContext(ctx, t.dialect.rebind(q))
}

func (t *Tx) Prepare(q string) (*sql.Stmt, error) {
	return t.PrepareContext(context.Background(), q)
}

func (t *Tx) Commit() error { return t.tx.Commit() }

func (t *Tx) Rollback() error { return t.tx.Rollback() }

// Conn wraps a *sql.Conn the way DB wraps a *sql.DB.
type Conn struct {
	conn    *sql.Conn
	dialect Dialect
}

func (c *Conn) ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error) {
	return c.conn.ExecContext(ctx, c.dialect.rebind(q), args...)
}

func (c *Conn) QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	return c.conn.QueryContext(ctx, c.dialect.rebind(q), args...)
}

func (c *Conn) QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row {
	return c.conn.QueryRowContext(ctx, c.dialect.rebind(q), args...)
}

func (c *Conn) PrepareContext(ctx context.Context, q string) (*sql.Stmt, error) {
	return c.conn.PrepareContext(ctx, c.dialect.rebind(q))
}

func (c *Conn) BeginTx(ctx context.Context, opts *sql.TxOptions) (*Tx, error) {
	tx, err := c.conn.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &Tx{tx: tx, dialect: c.dialect}, nil
}

func (c *Conn) PingContext(ctx context.Context) error { return c.conn.PingContext(ctx) }

func (c *Conn) Close() error { return c.conn.Close() }
