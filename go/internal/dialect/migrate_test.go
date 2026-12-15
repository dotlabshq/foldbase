package dialect

import (
	"database/sql"
	"errors"
	"testing"

	_ "modernc.org/sqlite"
)

func TestIsDuplicateColumn(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`CREATE TABLE t (a TEXT)`); err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`ALTER TABLE t ADD COLUMN a TEXT`)
	if !IsDuplicateColumn(err) {
		t.Errorf("SQLite duplicate column not recognised: %v", err)
	}
	_, err = db.Exec(`ALTER TABLE missing ADD COLUMN a TEXT`)
	if err == nil || IsDuplicateColumn(err) {
		t.Errorf("a missing table is not a duplicate column: %v", err)
	}
	for _, e := range []error{
		errors.New(`ERROR: column "stream_type" of relation "events" already exists (SQLSTATE 42701)`),
		errors.New(`SQLite error: duplicate column name: stream_type`),
	} {
		if !IsDuplicateColumn(e) {
			t.Errorf("not recognised: %v", e)
		}
	}
	for _, e := range []error{nil, errors.New("database is locked"), errors.New(`relation "events" already exists (SQLSTATE 42P07)`)} {
		if IsDuplicateColumn(e) {
			t.Errorf("wrongly recognised: %v", e)
		}
	}
}
