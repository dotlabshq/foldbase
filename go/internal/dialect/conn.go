package dialect

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
)

// Conn wraps *sql.DB and rewrites `?` placeholders per dialect on every call, so
// the engine (which always emits `?`) stays dialect-blind. Satisfies the
// readmodel SQLDB interface (Exec/Query/QueryRow).
type Conn struct {
	DB *sql.DB
	D  Dialect
}

func New(db *sql.DB, d Dialect) *Conn { return &Conn{DB: db, D: d} }

// Exec runs one statement in autocommit, again if the database is locked: a
// refused statement did not run.
func (c *Conn) Exec(q string, args ...any) (sql.Result, error) {
	var res sql.Result
	err := RetryBusy("statement", func() (err error) {
		res, err = c.DB.Exec(c.D.Rewrite(q), args...)
		return err
	})
	return res, err
}

func (c *Conn) Query(q string, args ...any) (*sql.Rows, error) { return c.DB.Query(c.D.Rewrite(q), args...) }
func (c *Conn) QueryRow(q string, args ...any) *sql.Row        { return c.DB.QueryRow(c.D.Rewrite(q), args...) }
func (c *Conn) Close() error                                   { return c.DB.Close() }

// Begin returns a rewriting transaction (used by the store's append path). The
// transaction keeps hold of its connection so that a refused COMMIT can still
// be rolled back on it.
func (c *Conn) Begin() (*Tx, error) {
	ctx := context.Background()
	for attempt := 1; ; attempt++ {
		conn, err := c.DB.Conn(ctx)
		if err != nil {
			return nil, err
		}
		tx, err := conn.BeginTx(ctx, nil)
		if err == nil {
			return &Tx{conn: conn, tx: tx, d: c.D}, nil
		}
		conn.Close() //nolint:errcheck
		// A pooled connection that has gone stale is dropped and another one
		// tried, as DB.Begin does by itself.
		if !errors.Is(err, driver.ErrBadConn) || attempt >= 3 {
			return nil, err
		}
	}
}

// Tx is a rewriting transaction wrapper.
type Tx struct {
	conn *sql.Conn
	tx   *sql.Tx
	d    Dialect
}

func (t *Tx) Exec(q string, args ...any) (sql.Result, error) { return t.tx.Exec(t.d.Rewrite(q), args...) }
func (t *Tx) Query(q string, args ...any) (*sql.Rows, error) { return t.tx.Query(t.d.Rewrite(q), args...) }
func (t *Tx) QueryRow(q string, args ...any) *sql.Row        { return t.tx.QueryRow(t.d.Rewrite(q), args...) }

// Commit commits and gives the connection back. SQLite leaves a transaction
// open when it refuses a COMMIT, while database/sql considers it finished, so
// it is rolled back here: otherwise it would go on holding its locks.
func (t *Tx) Commit() error {
	err := t.tx.Commit()
	if err != nil && t.d.Kind == SQLite {
		_, _ = t.conn.ExecContext(context.Background(), "ROLLBACK")
	}
	t.conn.Close() //nolint:errcheck
	return err
}

// Rollback abandons the transaction; after Commit it does nothing.
func (t *Tx) Rollback() error {
	err := t.tx.Rollback()
	t.conn.Close() //nolint:errcheck
	return err
}
