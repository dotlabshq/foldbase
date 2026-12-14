// Package fold keeps the read models in step with the log (issues #14, #15).
//
// Each tenant has a checkpoint: the globalSeq up to which every registered
// projection has been folded. Folding means catching up from the checkpoint to
// the log head, in globalSeq order, in one transaction that also moves the
// checkpoint. So:
//
//   - the live fold applies events in the order a rebuild does, and a view
//     always equals a fresh rebuild (#14);
//   - each event is folded exactly once: the rows and the checkpoint commit
//     together, so an `inc` is never counted twice or lost;
//   - an event whose fold failed on an outage, or whose append returned before
//     its fold (a crash), is folded by the next catch-up instead of waiting for
//     a rebuild;
//   - a rebuild runs in one transaction under the same lock: a query sees the
//     old view or the new one, never a partial one, and an append that races it
//     is folded after it (#15).
//
// Iron rule 1 is unchanged: the append commits first, and a fold failure never
// fails an append. One instance per app (ADR-004); the lock below also holds
// in the database, so a second instance would wait rather than double-fold.
package fold

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/dotlabshq/foldbase/internal/dialect"
	"github.com/dotlabshq/foldbase/internal/readmodel"
	"github.com/dotlabshq/foldbase/internal/store"
)

// pageSize bounds how many events a catch-up or a rebuild holds in memory at
// once (#21 for these two paths).
var pageSize int64 = 1000

// keepSkipped is how many skipped globalSeqs a tenant remembers, so an append
// whose events another request folded can still say whether they were folded.
const keepSkipped = 4096

// Folder folds the log into the read models. Safe for concurrent use.
type Folder struct {
	db  *dialect.Conn
	reg *readmodel.Registry

	mu      sync.Mutex
	tenants map[string]*tenantState
}

type tenantState struct {
	sync.Mutex // one fold or rebuild per tenant at a time, in this process
	skipped    map[int64]bool
	order      []int64
}

// New returns a Folder over db. Run Init once at boot first.
func New(db *dialect.Conn, reg *readmodel.Registry) *Folder {
	return &Folder{db: db, reg: reg, tenants: map[string]*tenantState{}}
}

// Init creates the checkpoint table. When it is created on a database that
// already holds events, every tenant starts at its log head: the views of a
// database written by an older foldbase are taken as current, as that version
// took them, so nothing is folded twice. Run before serving requests.
func Init(db *dialect.Conn) error {
	var n int64
	if err := db.QueryRow(`SELECT COUNT(*) FROM _fold_checkpoints`).Scan(&n); err == nil {
		return nil // exists: never reseed
	}
	seq := db.D.ColumnType("integer")
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS _fold_checkpoints (tenant TEXT PRIMARY KEY, global_seq ` + seq + ` NOT NULL, updated_at ` + seq + ` NOT NULL)`); err != nil {
		return fmt.Errorf("fold checkpoints: %w", err)
	}
	res, err := db.Exec(`INSERT INTO _fold_checkpoints (tenant, global_seq, updated_at)
		SELECT tenant, MAX(global_seq), ? FROM events
		WHERE tenant NOT IN (SELECT tenant FROM _fold_checkpoints) GROUP BY tenant`, time.Now().UnixMilli())
	if err != nil {
		return fmt.Errorf("fold checkpoints: seed: %w", err)
	}
	if n, _ := res.RowsAffected(); n > 0 {
		log.Printf("[foldbase] fold checkpoints created: %d tenant(s) start at their log head", n)
	}
	return nil
}

func (f *Folder) tenant(id string) *tenantState {
	f.mu.Lock()
	defer f.mu.Unlock()
	t := f.tenants[id]
	if t == nil {
		t = &tenantState{skipped: map[int64]bool{}}
		f.tenants[id] = t
	}
	return t
}

func (t *tenantState) noteSkipped(seqs []int64) {
	for _, s := range seqs {
		if t.skipped[s] {
			continue
		}
		t.skipped[s] = true
		t.order = append(t.order, s)
	}
	for len(t.order) > keepSkipped {
		delete(t.skipped, t.order[0])
		t.order = t.order[1:]
	}
}

// CatchUp folds the tenant's events after its checkpoint, up to the log head,
// and returns the new checkpoint. On an error nothing of this catch-up is kept
// and the checkpoint stays: the next catch-up starts from the same place.
func (f *Folder) CatchUp(tenant string) (int64, error) {
	t := f.tenant(tenant)
	t.Lock()
	defer t.Unlock()
	var through int64
	var skipped []int64
	err := f.run("fold", tenant, func(tx *dialect.Tx, bad badSet) (err error) {
		through, skipped, err = f.catchUp(tx, tenant, bad)
		return err
	})
	if err != nil {
		return 0, err
	}
	t.noteSkipped(skipped)
	return through, nil
}

// Folded reports whether all of seqs are at or below through and none of them
// was skipped by a rule that could not be applied.
func (f *Folder) Folded(tenant string, through int64, seqs []int64) bool {
	t := f.tenant(tenant)
	t.Lock()
	defer t.Unlock()
	for _, s := range seqs {
		if s > through || t.skipped[s] {
			return false
		}
	}
	return true
}

// Rebuild refolds the named projections (all of them when names is empty) for
// a tenant from the start of its log, in one transaction, and brings every
// other projection up to the same point. It returns how many of the tenant's
// events were replayed and how many folds into the rebuilt projections were
// skipped.
func (f *Folder) Rebuild(tenant string, names []string) (replayed int, skipped int, err error) {
	t := f.tenant(tenant)
	t.Lock()
	defer t.Unlock()
	var others []int64
	err = f.run("rebuild", tenant, func(tx *dialect.Tx, bad badSet) (err error) {
		replayed, skipped, others, err = f.rebuild(tx, tenant, names, bad)
		return err
	})
	if err != nil {
		return 0, 0, err
	}
	t.noteSkipped(others)
	return replayed, skipped, nil
}

// badSet holds folds that the database refused on their values (a data or
// constraint error). Postgres aborts a transaction on any error, so such a
// fold is recorded here and the transaction run again without it.
type badSet map[badFold]bool

type badFold struct {
	seq  int64
	proj string
}

type dataError struct {
	badFold
	err error
}

func (e *dataError) Error() string { return e.err.Error() }

// run runs one fold transaction under the tenant's database lock, again when
// SQLite or sqld refuse it on a lock, and again without any fold the database
// refused on its values.
func (f *Folder) run(op, tenant string, fn func(*dialect.Tx, badSet) error) error {
	bad := badSet{}
	for {
		err := dialect.RetryBusy(op, func() error {
			tx, err := f.db.Begin()
			if err != nil {
				return err
			}
			defer tx.Rollback() //nolint:errcheck
			if f.db.D.Kind == dialect.Postgres {
				// Separate from the append lock ('foldbase.append'): an append
				// never waits for a fold. SQLite and sqld take one writer at a time.
				if _, err := tx.Exec(`SELECT pg_advisory_xact_lock(hashtext('foldbase.fold'), hashtext(?))`, tenant); err != nil {
					return err
				}
			}
			if err := fn(tx, bad); err != nil {
				return err
			}
			return tx.Commit()
		})
		var de *dataError
		if errors.As(err, &de) && !bad[de.badFold] {
			log.Printf("[foldbase] %s: tenant=%q skipping projection %s at globalSeq %d: %s",
				op, tenant, de.proj, de.seq, dialect.LogText(de.err))
			bad[de.badFold] = true
			continue
		}
		return err
	}
}

// apply folds one event into one projection. It reports whether the fold was
// skipped (a rule that cannot be applied, or a value the database refused);
// any other error aborts the transaction.
func apply(tx *dialect.Tx, def *readmodel.ProjectionDef, e store.StoredEvent, bad badSet) (bool, error) {
	if bad[badFold{e.GlobalSeq, def.Name}] {
		return true, nil
	}
	err := readmodel.Apply(tx, def, eventLike(e))
	if err == nil {
		return false, nil
	}
	var fe *readmodel.FoldError
	if errors.As(err, &fe) {
		log.Printf("[foldbase] fold: tenant=%q skipping %s at globalSeq %d (stream %q): %v",
			e.Tenant, e.Type, e.GlobalSeq, e.StreamID, err)
		return true, nil
	}
	if dialect.IsDataError(err) {
		return false, &dataError{badFold{e.GlobalSeq, def.Name}, err}
	}
	return false, err
}

func (f *Folder) catchUp(tx *dialect.Tx, tenant string, bad badSet) (int64, []int64, error) {
	from, err := checkpoint(tx, tenant)
	if err != nil {
		return 0, nil, err
	}
	cp := from
	var skipped []int64
	for {
		evs, err := store.ReadLog(tx, tenant, cp, pageSize)
		if err != nil {
			return 0, nil, err
		}
		for _, e := range evs {
			for _, def := range f.reg.DefsForEvent(e.Type) {
				s, err := apply(tx, def, e, bad)
				if err != nil {
					return 0, nil, err
				}
				if s {
					skipped = append(skipped, e.GlobalSeq)
				}
			}
			cp = e.GlobalSeq
		}
		if int64(len(evs)) < pageSize {
			break
		}
	}
	if cp != from {
		if err := setCheckpoint(tx, tenant, cp); err != nil {
			return 0, nil, err
		}
	}
	return cp, skipped, nil
}

func (f *Folder) rebuild(tx *dialect.Tx, tenant string, names []string, bad badSet) (int, int, []int64, error) {
	from, err := checkpoint(tx, tenant)
	if err != nil {
		return 0, 0, nil, err
	}
	head, err := store.Head(tx, tenant)
	if err != nil {
		return 0, 0, nil, err
	}
	target := map[string]bool{}
	if len(names) == 0 {
		for _, d := range f.reg.ListProjections() {
			target[d.Name] = true
		}
	}
	for _, n := range names {
		target[n] = true
	}
	for name := range target {
		if def := f.reg.GetProjection(name); def != nil {
			if err := readmodel.Clear(tx, def, tenant); err != nil {
				return 0, 0, nil, err
			}
		}
	}
	// One pass from the start: the rebuilt projections take every event, the
	// others only those after the checkpoint, so all end at the head.
	replayed, skipped := 0, 0
	var others []int64
	var cp int64
	for cp < head {
		evs, err := store.ReadLog(tx, tenant, cp, pageSize)
		if err != nil {
			return 0, 0, nil, err
		}
		if len(evs) == 0 {
			break
		}
		for _, e := range evs {
			if e.GlobalSeq > head {
				cp = head
				break
			}
			replayed++
			for _, def := range f.reg.DefsForEvent(e.Type) {
				rebuilt := target[def.Name]
				if !rebuilt && e.GlobalSeq <= from {
					continue
				}
				s, err := apply(tx, def, e, bad)
				if err != nil {
					return 0, 0, nil, err
				}
				switch {
				case s && rebuilt:
					skipped++
				case s:
					others = append(others, e.GlobalSeq)
				}
			}
			cp = e.GlobalSeq
		}
	}
	if head != from {
		if err := setCheckpoint(tx, tenant, head); err != nil {
			return 0, 0, nil, err
		}
	}
	return replayed, skipped, others, nil
}

func checkpoint(tx *dialect.Tx, tenant string) (int64, error) {
	var cp int64
	err := tx.QueryRow(`SELECT global_seq FROM _fold_checkpoints WHERE tenant = ?`, tenant).Scan(&cp)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return cp, err
}

func setCheckpoint(tx *dialect.Tx, tenant string, seq int64) error {
	_, err := tx.Exec(`INSERT INTO _fold_checkpoints (tenant, global_seq, updated_at) VALUES (?, ?, ?)
		ON CONFLICT (tenant) DO UPDATE SET global_seq = excluded.global_seq, updated_at = excluded.updated_at`,
		tenant, seq, time.Now().UnixMilli())
	return err
}

func eventLike(e store.StoredEvent) readmodel.EventLike {
	return readmodel.EventLike{Type: e.Type, StreamID: e.StreamID, Tenant: e.Tenant, Payload: e.Payload}
}
