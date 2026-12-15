// Package fold keeps the read models in step with the log (ADR-015, ADR-016;
// issues #14, #15, #16).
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
//     a rebuild.
//
// Each tenant's view also records the revision of the definition its rows were
// built with. Definitions are shared by every tenant, so when one changes,
// every tenant's view of it is stale until rebuilt (#16): in the background,
// and at the latest before a query reads it.
//
// A rebuild folds the log into a table beside the view, in short transactions,
// and swaps the rows in under the tenant's fold lock: a query sees the old view
// or the new one, never a partial one, an append that races it is in the view
// afterwards (#15), and a long replay never holds the database's writer.
//
// Iron rule 1 is unchanged: the append commits first, and a fold failure never
// fails an append. One instance per app (ADR-004); the fold lock also holds in
// the database, so a second instance would wait rather than double-fold.
package fold

import (
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/dotlabshq/foldbase/internal/dialect"
	"github.com/dotlabshq/foldbase/internal/obs"
	"github.com/dotlabshq/foldbase/internal/readmodel"
	"github.com/dotlabshq/foldbase/internal/store"
)

// pageSize bounds how many events a catch-up or a rebuild reads at once, and
// how long one rebuild transaction holds the writer (#21 for these two paths).
var pageSize int64 = 1000

// keepSkipped is how many skipped globalSeqs a tenant remembers, so an append
// whose events another request folded can still say whether they were folded.
const keepSkipped = 4096

// Folder folds the log into the read models. Safe for concurrent use.
type Folder struct {
	db  *dialect.Conn
	reg *readmodel.Registry

	mu       sync.Mutex
	tenants  map[string]*tenantState
	sweeping bool
	again    bool
}

type tenantState struct {
	fold    sync.Mutex // one fold transaction per tenant at a time, in this process
	rebuild sync.Mutex // one rebuild per tenant at a time

	mu      sync.Mutex // guards the fields below; never held across a transaction
	skipped map[int64]bool
	order   []int64
	views   map[string]string // projection → revision its rows were built with; nil until loaded
}

// New returns a Folder over db. Run Init once at boot first.
func New(db *dialect.Conn, reg *readmodel.Registry) *Folder {
	return &Folder{db: db, reg: reg, tenants: map[string]*tenantState{}}
}

// Init creates the fold tables. Run before serving requests.
//
// When the checkpoint table is created on a database that already holds
// events, every tenant starts at its log head, so nothing is folded twice. The
// views of such a database have no recorded revision: all are stale, and each
// is rebuilt once (the background sweep, or the first query).
func Init(db *dialect.Conn) error {
	seq := db.D.ColumnType("integer")
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS _fold_views (tenant TEXT NOT NULL, projection TEXT NOT NULL, rev TEXT NOT NULL, updated_at ` + seq + ` NOT NULL, PRIMARY KEY (tenant, projection))`); err != nil {
		return fmt.Errorf("fold views: %w", err)
	}
	var n int64
	if err := db.QueryRow(`SELECT COUNT(*) FROM _fold_checkpoints`).Scan(&n); err == nil {
		return nil // exists: never reseed
	}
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
		obs.Infof("fold checkpoints created: %d tenant(s) start at their log head; their views are rebuilt once", n)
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
	t.mu.Lock()
	defer t.mu.Unlock()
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

func (t *tenantState) noteBuilt(built []*readmodel.ProjectionDef) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.views == nil {
		return // not loaded yet: the next reader loads what was just committed
	}
	for _, d := range built {
		t.views[d.Name] = d.Rev
	}
}

// ── staleness ─────────────────────────────────────────────────────────────────

// stale lists the projections whose rows for this tenant were built with
// another revision of their definition, or never built.
func (f *Folder) stale(t *tenantState, tenant string) ([]*readmodel.ProjectionDef, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.views == nil {
		rows, err := f.db.Query(`SELECT projection, rev FROM _fold_views WHERE tenant = ?`, tenant)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		views := map[string]string{}
		for rows.Next() {
			var p, rev string
			if err := rows.Scan(&p, &rev); err != nil {
				return nil, err
			}
			views[p] = rev
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		t.views = views
	}
	var out []*readmodel.ProjectionDef
	for _, d := range f.reg.ListProjections() {
		if t.views[d.Name] != d.Rev {
			out = append(out, d)
		}
	}
	return out, nil
}

// IsStale reports whether the tenant's view of a projection was built with
// another revision of its definition (or not at all).
func (f *Folder) IsStale(tenant, name string) (bool, error) {
	st, err := f.stale(f.tenant(tenant), tenant)
	if err != nil {
		return false, err
	}
	for _, d := range st {
		if d.Name == name {
			return true, nil
		}
	}
	return false, nil
}

// Ensure makes the tenant's view of a projection current before it is read:
// if it is stale, every stale view of the tenant is rebuilt first, in one pass
// over its log. An unknown projection is left to the caller.
func (f *Folder) Ensure(tenant, name string) error {
	if is, err := f.IsStale(tenant, name); err != nil || !is {
		return err
	}
	_, err := f.rebuildStale(tenant)
	return err
}

// rebuildStale rebuilds the tenant's stale views, if any, and reports whether
// it rebuilt anything.
func (f *Folder) rebuildStale(tenant string) (bool, error) {
	t := f.tenant(tenant)
	t.rebuild.Lock()
	defer t.rebuild.Unlock()
	st, err := f.stale(t, tenant) // again: a rebuild we waited for may have done it
	if err != nil || len(st) == 0 {
		return false, err
	}
	_, _, err = f.rebuildLocked(t, tenant, st)
	return err == nil, err
}

// Sweep rebuilds every stale view of every tenant that has been folded, one
// tenant at a time, and returns how many tenants it rebuilt. A tenant that
// fails is logged and left for the next sweep or its next query.
func (f *Folder) Sweep() (int, error) {
	rows, err := f.db.Query(`SELECT tenant FROM _fold_checkpoints ORDER BY tenant`)
	if err != nil {
		return 0, err
	}
	var tenants []string
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			rows.Close()
			return 0, err
		}
		tenants = append(tenants, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	n := 0
	for _, tenant := range tenants {
		did, err := f.rebuildStale(tenant)
		if err != nil {
			obs.Errorf("sweep: tenant=%q: %s", tenant, dialect.LogText(err))
			continue
		}
		if did {
			n++
		}
	}
	return n, nil
}

// Kick runs a Sweep in the background; a kick during a sweep runs one more
// after it. Call it at boot and after a definition changes.
func (f *Folder) Kick() {
	f.mu.Lock()
	if f.sweeping {
		f.again = true
		f.mu.Unlock()
		return
	}
	f.sweeping = true
	f.mu.Unlock()
	go func() {
		for {
			n, err := f.Sweep()
			if err != nil {
				obs.Errorf("sweep: %s", dialect.LogText(err))
			} else if n > 0 {
				obs.Infof("sweep: rebuilt the stale views of %d tenant(s)", n)
			}
			f.mu.Lock()
			if !f.again {
				f.sweeping = false
				f.mu.Unlock()
				return
			}
			f.again = false
			f.mu.Unlock()
		}
	}()
}

// ── live fold ─────────────────────────────────────────────────────────────────

// CatchUp folds the tenant's events after its checkpoint, up to the log head,
// and returns the new checkpoint. On an error nothing of this catch-up is kept
// and the checkpoint stays: the next catch-up starts from the same place.
//
// It never rebuilds: a stale view is folded into as it is (its rows are
// replaced when its rebuild swaps in), and a sweep is started for it.
func (f *Folder) CatchUp(tenant string) (int64, error) {
	t := f.tenant(tenant)
	var through int64
	var skipped []int64
	var built []*readmodel.ProjectionDef
	t.fold.Lock()
	err := f.run("fold", tenant, true, func(tx *dialect.Tx, bad badSet) (err error) {
		through, skipped, built, err = f.catchUp(tx, tenant, bad)
		return err
	})
	t.fold.Unlock()
	if err != nil {
		return 0, err
	}
	t.noteSkipped(skipped)
	t.noteBuilt(built)
	if st, err := f.stale(t, tenant); err == nil && len(st) > 0 {
		f.Kick()
	}
	return through, nil
}

// Folded reports whether all of seqs are at or below through and none of them
// was skipped by a rule that could not be applied.
func (f *Folder) Folded(tenant string, through int64, seqs []int64) bool {
	t := f.tenant(tenant)
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, s := range seqs {
		if s > through || t.skipped[s] {
			return false
		}
	}
	return true
}

func (f *Folder) catchUp(tx *dialect.Tx, tenant string, bad badSet) (int64, []int64, []*readmodel.ProjectionDef, error) {
	from, err := checkpoint(tx, tenant)
	if err != nil {
		return 0, nil, nil, err
	}
	// A tenant folded for the first time: everything below is its whole log,
	// folded with the current definitions, so its views are current by
	// construction. The list is taken before the pass; a definition that
	// changes during it leaves its view marked with the older revision.
	var fresh []*readmodel.ProjectionDef
	if from == 0 {
		fresh = f.reg.ListProjections()
	}
	cp := from
	var skipped []int64
	for {
		evs, err := store.ReadLog(tx, tenant, cp, pageSize)
		if err != nil {
			return 0, nil, nil, err
		}
		for _, e := range evs {
			for _, def := range f.reg.DefsForEvent(e.Type) {
				s, err := apply(tx, def, e, bad)
				if err != nil {
					return 0, nil, nil, err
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
	if cp == from {
		return cp, skipped, nil, nil
	}
	if err := setCheckpoint(tx, tenant, cp); err != nil {
		return 0, nil, nil, err
	}
	for _, d := range fresh {
		if err := setView(tx, tenant, d); err != nil {
			return 0, nil, nil, err
		}
	}
	return cp, skipped, fresh, nil
}

// ── rebuild ───────────────────────────────────────────────────────────────────

// Rebuild refolds the named projections (all of them when names is empty) for
// a tenant from the start of its log, whether or not they are stale. It
// returns how many of the tenant's events were replayed and how many folds
// into the rebuilt projections were skipped.
func (f *Folder) Rebuild(tenant string, names []string) (replayed int, skipped int, err error) {
	var targets []*readmodel.ProjectionDef
	if len(names) == 0 {
		targets = f.reg.ListProjections()
	}
	for _, n := range names {
		if d := f.reg.GetProjection(n); d != nil {
			targets = append(targets, d)
		}
	}
	t := f.tenant(tenant)
	t.rebuild.Lock()
	defer t.rebuild.Unlock()
	return f.rebuildLocked(t, tenant, targets)
}

// rebuildLocked rebuilds targets for a tenant; the caller holds t.rebuild.
//
// The log is folded into each target's shadow table in pages, one short
// transaction each, without the fold lock: appends and their folds go on. Then,
// under the fold lock and in one transaction, the events that arrived meanwhile
// are folded in, the other projections are caught up, and the shadow rows
// replace the view's.
func (f *Folder) rebuildLocked(t *tenantState, tenant string, targets []*readmodel.ProjectionDef) (int, int, error) {
	if len(targets) == 0 {
		return 0, 0, nil
	}
	shadows := make([]*readmodel.ProjectionDef, len(targets))
	isTarget := map[string]bool{}
	for i, d := range targets {
		sh, err := f.reg.Shadow(d)
		if err != nil {
			return 0, 0, fmt.Errorf("projection %s: %w", d.Name, err)
		}
		shadows[i] = sh
		isTarget[d.Name] = true
	}
	// Rows a rebuild that did not finish left behind.
	if err := f.run("rebuild", tenant, false, func(tx *dialect.Tx, _ badSet) error {
		for _, sh := range shadows {
			if err := readmodel.Clear(tx, sh, tenant); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return 0, 0, err
	}

	// foldInto folds one event into every shadow.
	foldInto := func(tx *dialect.Tx, e store.StoredEvent, bad badSet) (int, error) {
		n := 0
		for _, sh := range shadows {
			s, err := apply(tx, sh, e, bad)
			if err != nil {
				return 0, err
			}
			if s {
				n++
			}
		}
		return n, nil
	}

	head, err := store.Head(f.db, tenant)
	if err != nil {
		return 0, 0, err
	}
	replayed, skipped := 0, 0
	var cp int64 // the shadows hold the log up to here
	for cp < head {
		var n, sk int
		var last int64
		err := f.run("rebuild", tenant, false, func(tx *dialect.Tx, bad badSet) error {
			n, sk, last = 0, 0, cp
			evs, err := store.ReadLog(tx, tenant, cp, pageSize)
			if err != nil {
				return err
			}
			for _, e := range evs {
				if e.GlobalSeq > head {
					break
				}
				s, err := foldInto(tx, e, bad)
				if err != nil {
					return err
				}
				n, sk, last = n+1, sk+s, e.GlobalSeq
			}
			return nil
		})
		if err != nil {
			return 0, 0, err
		}
		if n == 0 {
			break
		}
		replayed, skipped, cp = replayed+n, skipped+sk, last
	}

	var n, sk int
	var others []int64
	t.fold.Lock()
	err = f.run("rebuild", tenant, true, func(tx *dialect.Tx, bad badSet) error {
		n, sk, others = 0, 0, nil
		from, err := checkpoint(tx, tenant)
		if err != nil {
			return err
		}
		head, err := store.Head(tx, tenant)
		if err != nil {
			return err
		}
		cur := min(cp, from)
		for cur < head {
			evs, err := store.ReadLog(tx, tenant, cur, pageSize)
			if err != nil {
				return err
			}
			if len(evs) == 0 {
				break
			}
			for _, e := range evs {
				if e.GlobalSeq > head {
					cur = head
					break
				}
				if e.GlobalSeq > cp {
					s, err := foldInto(tx, e, bad)
					if err != nil {
						return err
					}
					n, sk = n+1, sk+s
				}
				if e.GlobalSeq > from {
					for _, def := range f.reg.DefsForEvent(e.Type) {
						if isTarget[def.Name] {
							continue
						}
						s, err := apply(tx, def, e, bad)
						if err != nil {
							return err
						}
						if s {
							others = append(others, e.GlobalSeq)
						}
					}
				}
				cur = e.GlobalSeq
			}
		}
		for i, d := range targets {
			if err := readmodel.Swap(tx, d, shadows[i], tenant); err != nil {
				return err
			}
			if err := setView(tx, tenant, d); err != nil {
				return err
			}
		}
		if head != from {
			return setCheckpoint(tx, tenant, head)
		}
		return nil
	})
	t.fold.Unlock()
	if err != nil {
		return 0, 0, err
	}
	t.noteSkipped(others)
	t.noteBuilt(targets)
	obs.Rebuilds.Inc()
	return replayed + n, skipped + sk, nil
}

// ── transactions ──────────────────────────────────────────────────────────────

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

// run runs fn in one transaction: again when SQLite or sqld refuse it on a
// lock, and again without any fold the database refused on its values. fn must
// reset whatever it reports at its start. With lock, the transaction holds the
// tenant's fold lock in the database.
func (f *Folder) run(op, tenant string, lock bool, fn func(*dialect.Tx, badSet) error) error {
	bad := badSet{}
	for {
		err := dialect.RetryBusy(op, func() error {
			tx, err := f.db.Begin()
			if err != nil {
				return err
			}
			defer tx.Rollback() //nolint:errcheck
			if lock && f.db.D.Kind == dialect.Postgres {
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
			obs.Warnf("%s: tenant=%q skipping projection %s at globalSeq %d: %s",
				op, tenant, de.proj, de.seq, dialect.LogText(de.err))
			obs.FoldSkipped.Inc()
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
		obs.FoldSkipped.Inc()
		obs.Warnf("fold: tenant=%q skipping %s at globalSeq %d (stream %q): %v",
			e.Tenant, e.Type, e.GlobalSeq, e.StreamID, err)
		return true, nil
	}
	if dialect.IsDataError(err) {
		return false, &dataError{badFold{e.GlobalSeq, def.Name}, err}
	}
	return false, err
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

// setView records the revision a tenant's rows of a projection were built with.
func setView(tx *dialect.Tx, tenant string, d *readmodel.ProjectionDef) error {
	_, err := tx.Exec(`INSERT INTO _fold_views (tenant, projection, rev, updated_at) VALUES (?, ?, ?, ?)
		ON CONFLICT (tenant, projection) DO UPDATE SET rev = excluded.rev, updated_at = excluded.updated_at`,
		tenant, d.Name, d.Rev, time.Now().UnixMilli())
	return err
}

func eventLike(e store.StoredEvent) readmodel.EventLike {
	return readmodel.EventLike{Type: e.Type, StreamID: e.StreamID, Tenant: e.Tenant, Payload: e.Payload}
}
