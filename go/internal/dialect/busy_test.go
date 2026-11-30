package dialect

import (
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	_ "modernc.org/sqlite"
)

func TestIsBusy(t *testing.T) {
	busy := []string{
		// libsql over Hrana, as seen in production
		"failed to execute SQL:\nSQLite error: database is locked",
		"SQLite error: database is locked",
		"SQLite error: database table is locked",
		"error code SQLITE_BUSY: database is locked",
		// modernc
		"database is locked (5) (SQLITE_BUSY)",
		"database is locked (517)",
		"database table is locked (6) (SQLITE_LOCKED)",
	}
	for _, s := range busy {
		if !IsBusy(fmt.Errorf("append: %w", errors.New(s))) {
			t.Errorf("not seen as busy: %q", s)
		}
	}
	other := []error{
		nil,
		errors.New("SQLite error: UNIQUE constraint failed: events.tenant, events.stream_id, events.version"),
		errors.New("failed to execute SQL:\nSQLite error: no such table: events"),
		errors.New("stream is closed: driver: bad connection"),
		&pgconn.PgError{Severity: "ERROR", Code: "40P01", Message: "deadlock detected"},
		&pgconn.PgError{Severity: "ERROR", Code: "55P03", Message: "canceling statement due to lock timeout"},
	}
	for _, err := range other {
		if IsBusy(err) {
			t.Errorf("wrongly seen as busy: %v", err)
		}
	}
}

// The string the driver really produces, not one remembered.
func TestIsBusyOnARealLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.db")
	a, _ := sql.Open("sqlite", path)
	b, _ := sql.Open("sqlite", path)
	defer a.Close()
	defer b.Close()
	if _, err := a.Exec(`CREATE TABLE t (x)`); err != nil {
		t.Fatal(err)
	}
	tx, err := a.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback() //nolint:errcheck
	if _, err := tx.Exec(`INSERT INTO t VALUES (1)`); err != nil {
		t.Fatal(err)
	}
	_, err = b.Exec(`INSERT INTO t VALUES (2)`)
	if !IsBusy(err) {
		t.Fatalf("want a busy error, got %v", err)
	}

	// Conn.Exec waits the lock out, and the statement runs exactly once.
	go func() {
		time.Sleep(100 * time.Millisecond)
		tx.Commit() //nolint:errcheck
	}()
	if _, err := New(b, Dialect{Kind: SQLite}).Exec(`INSERT INTO t VALUES (?)`, 3); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := b.QueryRow(`SELECT COUNT(*) FROM t WHERE x = 3`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("rows = %d, %v", n, err)
	}
}

func TestRetryBusy(t *testing.T) {
	locked := errors.New("SQLite error: database is locked")

	calls := 0
	if err := RetryBusy("t", func() error {
		if calls++; calls < 4 {
			return locked
		}
		return nil
	}); err != nil || calls != 4 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}

	calls = 0
	other := errors.New("disk I/O error")
	if err := RetryBusy("t", func() error { calls++; return other }); err != other || calls != 1 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}

	calls = 0
	start := time.Now()
	err := RetryBusy("t", func() error { calls++; return locked })
	if took := time.Since(start); took < busyBudget || took > busyBudget+time.Second {
		t.Errorf("gave up after %s", took)
	}
	if !errors.Is(err, locked) || !strings.Contains(err.Error(), "still locked after") || calls < 10 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
}

func TestLogTextWithholdsQuotedValues(t *testing.T) {
	err := fmt.Errorf("projection p: %w", &pgconn.PgError{
		Severity: "ERROR", Code: "22P02", Message: `invalid input syntax for type bigint: "jane@example.com"`})
	if got := LogText(err); strings.Contains(got, "jane") || !strings.Contains(got, "22P02") {
		t.Fatalf("log text = %q", got)
	}
	plain := errors.New("SQLite error: database is locked")
	if LogText(plain) != plain.Error() {
		t.Fatalf("log text = %q", LogText(plain))
	}
}

func TestSQLiteDSN(t *testing.T) {
	for in, want := range map[string]string{
		"a.db":                                           "a.db?_pragma=busy_timeout(1000)&_txlock=immediate",
		"a.db?_pragma=journal_mode(WAL)":                 "a.db?_pragma=journal_mode(WAL)&_pragma=busy_timeout(1000)&_txlock=immediate",
		"a.db?_pragma=busy_timeout(9000)":                "a.db?_pragma=busy_timeout(9000)&_txlock=immediate",
		"a.db?_txlock=deferred":                          "a.db?_txlock=deferred&_pragma=busy_timeout(1000)",
		"a.db?_txlock=immediate&_pragma=busy_timeout(1)": "a.db?_txlock=immediate&_pragma=busy_timeout(1)",
	} {
		if got := SQLiteDSN(in); got != want {
			t.Errorf("SQLiteDSN(%q) = %q, want %q", in, got, want)
		}
	}
	db, err := sql.Open("sqlite", SQLiteDSN(filepath.Join(t.TempDir(), "x.db")))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var ms int
	if err := db.QueryRow(`PRAGMA busy_timeout`).Scan(&ms); err != nil || ms != 1000 {
		t.Fatalf("busy_timeout = %d, %v", ms, err)
	}
}
