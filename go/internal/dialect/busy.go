package dialect

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"net/url"
	"strings"
	"time"

	"github.com/dotlabshq/foldbase/internal/obs"
)

// A SQLite database takes one writer at a time. A second one is refused with
// SQLITE_BUSY ("database is locked"), at once and whatever busy_timeout says
// when a transaction that has already read tries to write over a newer commit.
// sqld/libsql is the same engine behind a network. A refused statement did not
// run and a refused transaction did not commit, so both can be run again.

const (
	busyBudget      = 2 * time.Second // how long retries go on
	busyMinAttempts = 3               // even if one attempt used the budget up
	busyFirstDelay  = 5 * time.Millisecond
	busyMaxDelay    = 200 * time.Millisecond
	busyTimeoutMS   = 1000 // embedded SQLite's own wait for a lock
)

// IsBusy reports whether err is SQLite refusing a lock: SQLITE_BUSY or
// SQLITE_LOCKED, as modernc ("database is locked (5) (SQLITE_BUSY)") and
// libsql ("SQLite error: database is locked") word it. PostgreSQL errors
// never match.
func IsBusy(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	for _, s := range []string{"database is locked", "database table is locked", "SQLITE_BUSY", "SQLITE_LOCKED"} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

// RetryBusy runs fn until it does anything but fail on a lock, backing off with
// jitter. fn must be all or nothing: one statement, or one whole transaction
// including whatever it reads to decide what to write. Any other error, one
// that leaves the outcome unknown included, is returned at once.
func RetryBusy(op string, fn func() error) error {
	start := time.Now()
	delay := busyFirstDelay
	for attempt := 1; ; attempt++ {
		err := fn()
		if !IsBusy(err) {
			if err == nil && attempt > 1 {
				obs.Warnf("%s: database was locked, succeeded on attempt %d after %s",
					op, attempt, time.Since(start).Round(time.Millisecond))
			}
			return err
		}
		if attempt >= busyMinAttempts && time.Since(start) >= busyBudget {
			return fmt.Errorf("still locked after %d attempts over %s: %w",
				attempt, time.Since(start).Round(time.Millisecond), err)
		}
		time.Sleep(delay/2 + rand.N(delay/2+1))
		delay = min(delay*2, busyMaxDelay)
	}
}

// sqlState is what pgx's errors carry.
type sqlState interface{ SQLState() string }

// LogText is err as it may be written to a log. Payloads can hold personal
// data, and PostgreSQL's data exceptions (class 22) and constraint violations
// quote the offending value, so those are reduced to their SQLSTATE. SQLite
// and libsql name tables and columns, never values.
func LogText(err error) string {
	var pg sqlState
	if errors.As(err, &pg) {
		code := pg.SQLState()
		if strings.HasPrefix(code, "22") || strings.HasPrefix(code, "23") {
			return "SQLSTATE " + code + " (message withheld: it may quote a value)"
		}
	}
	return err.Error()
}

// SQLiteDSN adds to a file path what an embedded database needs when another
// process holds it: a wait for the lock, and transactions that take the write
// lock when they begin, so one cannot be refused halfway between its read and
// its write. A setting already in the path is left as it is.
func SQLiteDSN(path string) string {
	_, query, _ := strings.Cut(path, "?")
	q, err := url.ParseQuery(query)
	if err != nil {
		return path
	}
	var add []string
	if !strings.Contains(strings.Join(q["_pragma"], " "), "busy_timeout") {
		add = append(add, fmt.Sprintf("_pragma=busy_timeout(%d)", busyTimeoutMS))
	}
	if q.Get("_txlock") == "" {
		add = append(add, "_txlock=immediate")
	}
	if len(add) == 0 {
		return path
	}
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	return path + sep + strings.Join(add, "&")
}

// IsDataError reports whether err is the database refusing a value or a
// constraint: Postgres SQLSTATE class 22 (data exception) or 23 (integrity
// constraint), SQLite "constraint failed" or "datatype mismatch". Such an error
// is deterministic: the same statement with the same values fails again, so a
// fold treats it like a rule that cannot be applied, not like an outage.
func IsDataError(err error) bool {
	if err == nil {
		return false
	}
	var pg sqlState
	if errors.As(err, &pg) {
		code := pg.SQLState()
		return strings.HasPrefix(code, "22") || strings.HasPrefix(code, "23")
	}
	msg := err.Error()
	return strings.Contains(msg, "constraint failed") ||
		strings.Contains(msg, "SQLITE_CONSTRAINT") ||
		strings.Contains(msg, "datatype mismatch") ||
		strings.Contains(msg, "SQLITE_MISMATCH")
}
