package readmodel

import (
	"database/sql"
	"errors"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/dotlabshq/foldbase/internal/dialect"
)

func tableDef(name, table string) *ProjectionDef {
	return &ProjectionDef{
		Name: name, Table: table,
		Columns: map[string]string{"title": "text"},
		On:      map[string]OpRule{"Added": {Op: "upsert", Set: map[string]any{"title": "$.title"}}},
	}
}

// A projection's rows are deleted and rewritten by every rebuild, so its table
// must never be the log, a system table, or foldbase's own bookkeeping.
func TestReservedTableNamesAreRefused(t *testing.T) {
	for _, table := range []string{
		"events", "sqlite_master", "sqlite_sequence", "pg_class", "pg_catalog",
		"information_schema", "libsql_wasm_func_table",
	} {
		err := ValidateProjection(tableDef("p", table))
		var ve *ValidationError
		if !errors.As(err, &ve) {
			t.Errorf("table %q: err %v, want a ValidationError", table, err)
		}
	}
	for _, table := range []string{"", "read_p", "tasks", "event_log", "pgroups"} {
		if err := ValidateProjection(tableDef("p", table)); err != nil {
			t.Errorf("table %q refused: %v", table, err)
		}
	}
	// The name itself cannot be turned into one either: read_<name> is always
	// under the read_ prefix.
	if got := tableDef("events", "").TableOf(); got != "read_events" {
		t.Errorf("default table of projection events: %q", got)
	}
}

// Two projections folding into one table would delete each other's rows.
func TestTableOfAnotherProjectionIsRefused(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	reg := NewRegistry(db, dialect.Dialect{Kind: dialect.SQLite})
	if err := reg.Init(); err != nil {
		t.Fatal(err)
	}
	if err := reg.SaveProjection(tableDef("tasks", "")); err != nil { // read_tasks
		t.Fatal(err)
	}
	if err := reg.SaveProjection(tableDef("board", "shared")); err != nil {
		t.Fatal(err)
	}
	for _, d := range []*ProjectionDef{
		tableDef("other", "read_tasks"), // another projection's default table
		tableDef("third", "shared"),     // another projection's own table
		tableDef("shared", ""),          // read_shared is free: allowed
	} {
		err := reg.SaveProjection(d)
		var ve *ValidationError
		want := d.Name != "shared"
		if got := errors.As(err, &ve); got != want {
			t.Errorf("%s → table %s: err %v, refused=%v want %v", d.Name, d.TableOf(), err, got, want)
		}
	}
	// The same projection may keep, or be registered again with, its own table.
	if err := reg.SaveProjection(tableDef("board", "shared")); err != nil {
		t.Errorf("re-registering board: %v", err)
	}
}

// A definition stored by a version that accepted a reserved table is not
// loaded, so no fold or rebuild ever touches that table.
func TestStoredDefinitionOnReservedTableIsIgnored(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	reg := NewRegistry(db, dialect.Dialect{Kind: dialect.SQLite})
	if err := reg.Init(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO _projections (name, def, updated_at) VALUES ('grab', '{"name":"grab","table":"events","columns":{},"on":{"Added":{"op":"upsert"}}}', 1)`); err != nil {
		t.Fatal(err)
	}
	if err := reg.Reload(); err != nil {
		t.Fatal(err)
	}
	if reg.GetProjection("grab") != nil || len(reg.DefsForEvent("Added")) != 0 {
		t.Fatal("a stored definition on the events table was loaded")
	}
}
