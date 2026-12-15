package fold

import (
	"database/sql"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"

	"github.com/dotlabshq/foldbase/internal/dialect"
	"github.com/dotlabshq/foldbase/internal/readmodel"
	"github.com/dotlabshq/foldbase/internal/store"
)

// testDB is an in-memory SQLite, or a schema of its own in the Postgres that
// FOLDBASE_TEST_PG names (`just test-go-pg`), with the log schema applied.
func testDB(t *testing.T) *dialect.Conn {
	t.Helper()
	var conn *dialect.Conn
	if url := os.Getenv("FOLDBASE_TEST_PG"); url != "" {
		admin, err := sql.Open("pgx", url)
		if err != nil {
			t.Fatal(err)
		}
		schema := fmt.Sprintf("fbfold_%d", time.Now().UnixNano())
		if _, err := admin.Exec("CREATE SCHEMA " + schema); err != nil {
			t.Fatalf("postgres: %v", err)
		}
		sep := "?"
		if strings.Contains(url, "?") {
			sep = "&"
		}
		db, err := sql.Open("pgx", url+sep+"search_path="+schema)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			db.Close()
			admin.Exec("DROP SCHEMA " + schema + " CASCADE") //nolint:errcheck
			admin.Close()
		})
		conn = dialect.New(db, dialect.Dialect{Kind: dialect.Postgres})
	} else {
		db, err := sql.Open("sqlite", ":memory:")
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		db.SetConnMaxLifetime(0)
		t.Cleanup(func() { db.Close() })
		conn = dialect.New(db, dialect.Dialect{Kind: dialect.SQLite})
	}
	for _, stmt := range strings.Split(conn.D.EventsSchema(), ";") {
		if strings.TrimSpace(stmt) != "" {
			if _, err := conn.Exec(stmt); err != nil {
				t.Fatal(err)
			}
		}
	}
	return conn
}

var counter = &readmodel.ProjectionDef{
	Name:    "counter",
	Columns: map[string]string{"n": "integer", "label": "integer"},
	On: map[string]readmodel.OpRule{
		"Hit":     {Op: "upsert", Key: "$.k", Inc: map[string]any{"n": 1}},
		"Labeled": {Op: "upsert", Key: "$.k", Set: map[string]any{"label": "$.label"}},
	},
}

func setup(t *testing.T) (*dialect.Conn, *store.Store, *readmodel.Registry, *Folder) {
	t.Helper()
	conn := testDB(t)
	reg := readmodel.NewRegistry(conn, conn.D)
	if err := reg.Init(); err != nil {
		t.Fatal(err)
	}
	if err := Init(conn); err != nil {
		t.Fatal(err)
	}
	def := *counter
	if err := reg.SaveProjection(&def); err != nil {
		t.Fatal(err)
	}
	return conn, store.New(conn), reg, New(conn, reg)
}

func hit(t *testing.T, st *store.Store, stream string, typ string, payload map[string]any) int64 {
	t.Helper()
	v, err := st.StreamVersion("acme", stream)
	if err != nil {
		t.Fatal(err)
	}
	res, err := st.Append("acme", stream, "", v, []store.NewEvent{{Type: typ, Actor: "t", Payload: payload}})
	if err != nil {
		t.Fatal(err)
	}
	return res.Events[0].GlobalSeq
}

func count(t *testing.T, conn *dialect.Conn, k string) int64 {
	t.Helper()
	var n sql.NullInt64
	err := conn.QueryRow(`SELECT n FROM read_counter WHERE tenant = ? AND id = ?`, "acme", k).Scan(&n)
	if err == sql.ErrNoRows {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return n.Int64
}

// An outage during a fold keeps nothing and moves nothing; the next catch-up
// folds every event the failed one missed, each exactly once.
func TestCatchUpAfterOutageFoldsExactlyOnce(t *testing.T) {
	conn, st, reg, f := setup(t)
	hit(t, st, "s1", "Hit", map[string]any{"k": "a"})
	if _, err := f.CatchUp("acme"); err != nil {
		t.Fatal(err)
	}

	// The outage: the read table is gone, so the fold's write fails with an
	// error that is not about a value.
	if _, err := conn.Exec(`DROP TABLE read_counter`); err != nil {
		t.Fatal(err)
	}
	last := hit(t, st, "s2", "Hit", map[string]any{"k": "a"})
	hit(t, st, "s3", "Hit", map[string]any{"k": "a"})
	if _, err := f.CatchUp("acme"); err == nil {
		t.Fatal("catch-up over a missing table succeeded")
	}

	// Recovery: the table is back (empty), the log is rebuilt into it, and
	// further appends keep counting from there.
	def := *counter
	if err := reg.SaveProjection(&def); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.Rebuild("acme", []string{"counter"}); err != nil {
		t.Fatal(err)
	}
	if got := count(t, conn, "a"); got != 3 {
		t.Fatalf("after rebuild: n=%d, want 3", got)
	}
	hit(t, st, "s4", "Hit", map[string]any{"k": "a"})
	through, err := f.CatchUp("acme")
	if err != nil {
		t.Fatal(err)
	}
	if through <= last {
		t.Fatalf("checkpoint %d did not pass %d", through, last)
	}
	if got := count(t, conn, "a"); got != 4 {
		t.Fatalf("n=%d, want 4 (an event was folded twice or not at all)", got)
	}
}

// A catch-up that fails leaves the checkpoint where it was: the events are
// folded later, not lost (they were lost until a rebuild before #14).
func TestFailedCatchUpIsRetried(t *testing.T) {
	conn, st, _, f := setup(t)
	if _, err := conn.Exec(`ALTER TABLE read_counter RENAME TO read_counter_away`); err != nil {
		t.Fatal(err)
	}
	hit(t, st, "s1", "Hit", map[string]any{"k": "a"})
	hit(t, st, "s2", "Hit", map[string]any{"k": "a"})
	if _, err := f.CatchUp("acme"); err == nil {
		t.Fatal("catch-up over a missing table succeeded")
	}
	if _, err := conn.Exec(`ALTER TABLE read_counter_away RENAME TO read_counter`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.CatchUp("acme"); err != nil {
		t.Fatal(err)
	}
	if got := count(t, conn, "a"); got != 2 {
		t.Fatalf("n=%d, want 2", got)
	}
}

// A rule that cannot be applied, or a value the database refuses, is skipped:
// it never stops the tenant's fold, and the append is reported unfolded.
func TestUnfoldableEventIsSkipped(t *testing.T) {
	conn, st, _, f := setup(t)
	bad := hit(t, st, "s1", "Hit", map[string]any{}) // no key: a FoldError
	// Postgres refuses text in an integer column (SQLSTATE 22P02); SQLite
	// stores it. Either way the fold must go on.
	refused := hit(t, st, "s2", "Labeled", map[string]any{"k": "a", "label": "not a number"})
	good := hit(t, st, "s3", "Hit", map[string]any{"k": "a"})
	through, err := f.CatchUp("acme")
	if err != nil {
		t.Fatal(err)
	}
	if through != good {
		t.Fatalf("checkpoint %d, want %d", through, good)
	}
	if f.Folded("acme", through, []int64{bad}) {
		t.Error("an event without its key reported folded")
	}
	if !f.Folded("acme", through, []int64{good}) {
		t.Error("a good event reported unfolded")
	}
	if conn.D.Kind == dialect.Postgres && f.Folded("acme", through, []int64{refused}) {
		t.Error("a refused value reported folded")
	}
	if got := count(t, conn, "a"); got != 1 {
		t.Fatalf("n=%d, want 1", got)
	}
	// A rebuild skips the same folds and ends in the same view.
	_, skipped, err := f.Rebuild("acme", nil)
	if err != nil {
		t.Fatal(err)
	}
	want := 1
	if conn.D.Kind == dialect.Postgres {
		want = 2
	}
	if skipped != want {
		t.Errorf("rebuild skipped %d, want %d", skipped, want)
	}
	if got := count(t, conn, "a"); got != 1 {
		t.Fatalf("after rebuild n=%d, want 1", got)
	}
}

// A database written by a foldbase without checkpoints: its views are taken
// as current at the log head, so the first catch-up folds nothing twice.
func TestInitSeedsExistingDatabaseAtHead(t *testing.T) {
	conn := testDB(t)
	reg := readmodel.NewRegistry(conn, conn.D)
	if err := reg.Init(); err != nil {
		t.Fatal(err)
	}
	def := *counter
	if err := reg.SaveProjection(&def); err != nil {
		t.Fatal(err)
	}
	st := store.New(conn)
	// The old version folded these itself.
	for i := 0; i < 3; i++ {
		e := hit(t, st, fmt.Sprintf("s%d", i), "Hit", map[string]any{"k": "a"})
		if err := readmodel.ApplyEvent(conn, reg, readmodel.EventLike{Type: "Hit", StreamID: fmt.Sprint(e), Tenant: "acme", Payload: map[string]any{"k": "a"}}); err != nil {
			t.Fatal(err)
		}
	}

	if err := Init(conn); err != nil { // the upgrade's first boot
		t.Fatal(err)
	}
	if err := Init(conn); err != nil { // and a second boot: no reseed
		t.Fatal(err)
	}
	f := New(conn, reg)
	if _, err := f.CatchUp("acme"); err != nil {
		t.Fatal(err)
	}
	if got := count(t, conn, "a"); got != 3 {
		t.Fatalf("n=%d after upgrade, want 3 (events folded twice)", got)
	}
	hit(t, st, "s9", "Hit", map[string]any{"k": "a"})
	if _, err := f.CatchUp("acme"); err != nil {
		t.Fatal(err)
	}
	if got := count(t, conn, "a"); got != 4 {
		t.Fatalf("n=%d, want 4", got)
	}
	// A new tenant starts at 0.
	if _, err := st.Append("beta", "b1", "", 0, []store.NewEvent{{Type: "Hit", Actor: "t", Payload: map[string]any{"k": "z"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.CatchUp("beta"); err != nil {
		t.Fatal(err)
	}
	var n int64
	if err := conn.QueryRow(`SELECT n FROM read_counter WHERE tenant = 'beta' AND id = 'z'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("new tenant: n=%d err=%v, want 1", n, err)
	}
}

// Paging: a catch-up and a rebuild larger than one page fold everything.
func TestPagedCatchUpAndRebuild(t *testing.T) {
	old := pageSize
	pageSize = 3
	t.Cleanup(func() { pageSize = old })
	conn, st, _, f := setup(t)
	for i := 0; i < 10; i++ {
		hit(t, st, fmt.Sprintf("s%d", i), "Hit", map[string]any{"k": "a"})
	}
	if _, err := f.CatchUp("acme"); err != nil {
		t.Fatal(err)
	}
	if got := count(t, conn, "a"); got != 10 {
		t.Fatalf("catch-up n=%d, want 10", got)
	}
	replayed, _, err := f.Rebuild("acme", nil)
	if err != nil {
		t.Fatal(err)
	}
	if replayed != 10 || count(t, conn, "a") != 10 {
		t.Fatalf("rebuild replayed %d, n=%d; want 10, 10", replayed, count(t, conn, "a"))
	}
}

// #16. A database from a version without view revisions: nobody knows which
// definition built its rows, so every view is stale and one sweep rebuilds
// each tenant from its log; a second sweep finds nothing to do.
func TestSweepRebuildsEveryStaleTenant(t *testing.T) {
	conn := testDB(t)
	reg := readmodel.NewRegistry(conn, conn.D)
	if err := reg.Init(); err != nil {
		t.Fatal(err)
	}
	def := *counter
	if err := reg.SaveProjection(&def); err != nil {
		t.Fatal(err)
	}
	st := store.New(conn)
	// Events the old version never folded for these tenants (the view was
	// registered by another tenant after they were written).
	for _, tenant := range []string{"org-a", "org-b"} {
		for i := 0; i < 3; i++ {
			if _, err := st.Append(tenant, fmt.Sprintf("s%d", i), "", 0, []store.NewEvent{{Type: "Hit", Actor: "t", Payload: map[string]any{"k": "a"}}}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := Init(conn); err != nil {
		t.Fatal(err)
	}
	f := New(conn, reg)
	n, err := f.Sweep()
	if err != nil || n != 2 {
		t.Fatalf("sweep rebuilt %d tenants (err %v), want 2", n, err)
	}
	for _, tenant := range []string{"org-a", "org-b"} {
		var got int64
		if err := conn.QueryRow(`SELECT n FROM read_counter WHERE tenant = ? AND id = 'a'`, tenant).Scan(&got); err != nil || got != 3 {
			t.Errorf("%s: n=%d err=%v, want 3", tenant, got, err)
		}
	}
	if n, err := f.Sweep(); err != nil || n != 0 {
		t.Fatalf("second sweep rebuilt %d tenants (err %v), want 0", n, err)
	}
	// A changed definition makes them stale again; an append meanwhile is
	// folded and survives the rebuild.
	changed := *counter
	changed.On = map[string]readmodel.OpRule{"Hit": {Op: "upsert", Key: "$.k", Inc: map[string]any{"n": 10}}}
	if err := reg.SaveProjection(&changed); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Append("org-a", "s9", "", 0, []store.NewEvent{{Type: "Hit", Actor: "t", Payload: map[string]any{"k": "a"}}}); err != nil {
		t.Fatal(err)
	}
	if err := f.Ensure("org-a", "counter"); err != nil {
		t.Fatal(err)
	}
	var got int64
	if err := conn.QueryRow(`SELECT n FROM read_counter WHERE tenant = 'org-a' AND id = 'a'`).Scan(&got); err != nil || got != 40 {
		t.Errorf("org-a after the change: n=%d err=%v, want 40", got, err)
	}
	if stale, _ := f.IsStale("org-b", "counter"); !stale {
		t.Error("org-b not stale after the definition changed")
	}
}
