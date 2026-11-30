package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/tursodatabase/libsql-client-go/libsql"
	_ "modernc.org/sqlite"

	"github.com/dotlabshq/foldbase/internal/dialect"
)

// fileStore returns a store on a file database with no busy_timeout and
// deferred transactions, so a lock is refused at once as sqld refuses it, and
// a second handle on the same file to hold locks with.
func fileStore(t *testing.T) (*Store, *sql.DB) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "events.db")
	open := func() *sql.DB {
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		return db
	}
	db := open()
	d := dialect.Dialect{Kind: dialect.SQLite}
	for _, stmt := range splitSemis(d.EventsSchema()) {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	return New(dialect.New(db, d)), open()
}

// hold writes one event of stream s on its own connection and commits it only
// after a while, so that an Append meanwhile finds the database locked.
func hold(t *testing.T, db *sql.DB, s string) (done func()) {
	t.Helper()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO events (id, tenant, stream_id, version, type, actor, payload, metadata, recorded_at)
		VALUES ('held', 'acme', ?, 1, 'AThing', 't', '{}', '{}', 0)`, s); err != nil {
		t.Fatal(err)
	}
	released := make(chan error, 1)
	go func() {
		time.Sleep(150 * time.Millisecond)
		released <- tx.Commit()
	}()
	return func() {
		if err := <-released; err != nil {
			t.Fatal(err)
		}
	}
}

// The attempt that was refused read version 0. The retry has to read again and
// see that the other writer got there: 409, not a second event.
func TestRetriedAppendKeepsExpectedVersion(t *testing.T) {
	s, other := fileStore(t)
	done := hold(t, other, "s1")
	_, err := s.Append("acme", "s1", "", 0, []NewEvent{ev("BThing")})
	done()
	var ce *ConcurrencyError
	if !errors.As(err, &ce) || ce.Actual != 1 {
		t.Fatalf("want ConcurrencyError{Actual:1}, got %v", err)
	}
	if all, _ := s.ReadStream("acme", "s1", 0, 0); len(all) != 1 {
		t.Fatalf("stream holds %d events, want only the other writer's", len(all))
	}
}

func TestRetriedAppendWritesOnce(t *testing.T) {
	s, other := fileStore(t)
	done := hold(t, other, "elsewhere")
	start := time.Now()
	res, err := s.Append("acme", "s1", "", 0, []NewEvent{ev("AThing"), ev("BThing")})
	done()
	if err != nil || res.Version != 2 {
		t.Fatalf("%+v %v", res, err)
	}
	if time.Since(start) < 100*time.Millisecond {
		t.Fatal("the append did not have to wait: the lock was not exercised")
	}
	if all, _ := s.ReadStream("acme", "s1", 0, 0); len(all) != 2 {
		t.Fatalf("stream holds %d events, want 2", len(all))
	}
}

// In rollback-journal mode a reader lets the inserts through and refuses the
// COMMIT, which leaves SQLite's transaction open. It has to be rolled back, or
// the retry finds "a transaction within a transaction" on the same connection.
func TestRefusedCommitIsRolledBackAndRetried(t *testing.T) {
	s, other := fileStore(t)
	s.db.DB.SetMaxOpenConns(1)
	reader, err := other.Begin()
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err := reader.QueryRow(`SELECT COUNT(*) FROM events`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`CREATE TABLE probe (x)`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); !dialect.IsBusy(err) {
		t.Fatalf("setup: want COMMIT refused as busy, got %v", err)
	}
	go func() {
		time.Sleep(150 * time.Millisecond)
		reader.Rollback() //nolint:errcheck
	}()
	res, err := s.Append("acme", "s1", "", 0, []NewEvent{ev("AThing")})
	if err != nil || res.Version != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	if all, _ := s.ReadStream("acme", "s1", 0, 0); len(all) != 1 {
		t.Fatalf("stream holds %d events, want 1", len(all))
	}
}

// fakeSqld answers the libsql driver's Hrana pipeline, refusing the first
// statement that starts with refuse. It records each statement and the stream
// (baton) it came on.
type fakeSqld struct {
	mu      sync.Mutex
	refuse  string
	always  bool
	streams int
	seen    []string
}

func (f *fakeSqld) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Baton    string `json:"baton"`
		Requests []struct {
			Type string `json:"type"`
			Stmt *struct {
				SQL string `json:"sql"`
			} `json:"stmt"`
		} `json:"requests"`
	}
	if r.URL.Path != "/v2/pipeline" || json.NewDecoder(r.Body).Decode(&req) != nil {
		http.NotFound(w, r)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if req.Baton == "" {
		f.streams++
		req.Baton = "stream-" + strconv.Itoa(f.streams)
	}
	results := []any{}
	for _, q := range req.Requests {
		if q.Stmt == nil {
			results = append(results, map[string]any{"type": "ok", "response": map[string]any{"type": q.Type}})
			continue
		}
		verb := strings.Fields(q.Stmt.SQL)[0]
		f.seen = append(f.seen, req.Baton+" "+verb)
		if verb == f.refuse {
			if !f.always {
				f.refuse = ""
			}
			results = append(results, map[string]any{"type": "error",
				"error": map[string]any{"message": "SQLite error: database is locked"}})
			continue
		}
		result := map[string]any{"cols": []any{}, "rows": []any{}, "affected_row_count": 1, "last_insert_rowid": "7"}
		if verb == "SELECT" {
			null := map[string]any{"type": "null"}
			result["cols"] = []any{map[string]any{"name": "v"}, map[string]any{"name": "t"}}
			result["rows"] = []any{[]any{null, null}}
		}
		results = append(results, map[string]any{"type": "ok",
			"response": map[string]any{"type": "execute", "result": result}})
	}
	json.NewEncoder(w).Encode(map[string]any{"baton": req.Baton, "results": results}) //nolint:errcheck
}

func libsqlStore(t *testing.T, f *fakeSqld) *Store {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	db, err := sql.Open("libsql", srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return New(dialect.New(db, dialect.Dialect{Kind: dialect.SQLite}))
}

// The real driver, with sqld's refusal at each step of the transaction: the
// whole transaction runs again, and what was refused is rolled back first, on
// the stream that holds it.
func TestAppendRetriesOverLibsql(t *testing.T) {
	for refused, want := range map[string][]string{
		"BEGIN": {"1 BEGIN", "2 BEGIN", "2 SELECT", "2 INSERT", "2 COMMIT"},
		"INSERT": {"1 BEGIN", "1 SELECT", "1 INSERT", "1 ROLLBACK",
			"2 BEGIN", "2 SELECT", "2 INSERT", "2 COMMIT"},
		"COMMIT": {"1 BEGIN", "1 SELECT", "1 INSERT", "1 COMMIT", "1 ROLLBACK",
			"2 BEGIN", "2 SELECT", "2 INSERT", "2 COMMIT"},
	} {
		t.Run(refused, func(t *testing.T) {
			f := &fakeSqld{refuse: refused}
			res, err := libsqlStore(t, f).Append("acme", "s1", "", 0, []NewEvent{ev("AThing")})
			if err != nil || res.Version != 1 || res.Events[0].GlobalSeq != 7 {
				t.Fatalf("%+v %v", res, err)
			}
			// The pool reuses a connection; the driver gives it a new stream.
			var got []string
			f.mu.Lock()
			defer f.mu.Unlock()
			for _, s := range f.seen {
				got = append(got, strings.TrimPrefix(s, "stream-"))
			}
			if !slices.Equal(got, want) {
				t.Fatalf("statements:\n got %q\nwant %q", got, want)
			}
		})
	}
}

func TestAppendGivesUpOnALockThatStays(t *testing.T) {
	f := &fakeSqld{refuse: "INSERT", always: true}
	_, err := libsqlStore(t, f).Append("acme", "s1", "", 0, []NewEvent{ev("AThing")})
	if !dialect.IsBusy(err) || !strings.Contains(err.Error(), "still locked after") {
		t.Fatalf("got %v", err)
	}
}

// A stream named like the error must not make our own verdict look busy.
func TestVerdictsAreNotRetried(t *testing.T) {
	s := newTestStore(t)
	const name = "database is locked"
	if _, err := s.Append("acme", name, "order", 0, []NewEvent{ev("AThing")}); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err := s.Append("acme", name, "invoice", 1, []NewEvent{ev("AThing")})
	if _, ok := err.(*StreamTypeError); !ok || time.Since(start) > time.Second {
		t.Fatalf("got %T %v after %s", err, err, time.Since(start))
	}
}
