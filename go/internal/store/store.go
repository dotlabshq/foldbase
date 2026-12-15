// Package store is the append-only, multi-tenant event log over database/sql.
// No ORM (ADR-006): every value is a bound parameter; identifiers are constants.
package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/dotlabshq/foldbase/internal/dialect"
)

func nowMillis() int64 { return time.Now().UnixMilli() }

// newUUID returns a UUIDv7 string — a 48-bit unix-ms timestamp prefix + random
// tail, so ids are time-ordered (sequential inserts on the `id` index, readable
// creation time). Log ordering stays globalSeq's job; v7 is identity + locality.
// Backed by google/uuid rather than a hand-rolled generator.
func newUUID() string {
	id, err := uuid.NewV7()
	if err != nil {
		return uuid.NewString() // fall back to v4 if the clock/entropy read fails
	}
	return id.String()
}

// ValidID reports whether s is a well-formed UUID (any version). Clients MAY
// supply the event id (idempotency / offline / pre-linking causation); the
// server validates it here and generates one when it is absent.
func ValidID(s string) bool {
	_, err := uuid.Parse(s)
	return err == nil
}

// MigrateSQL is applied after the schema, best-effort (errors ignored): it
// upgrades a pre-stream_type database in place. Harmless (and error-ignored) on
// fresh databases and on both dialects — plain ALTER ADD COLUMN.
const MigrateSQL = `ALTER TABLE events ADD COLUMN stream_type TEXT NOT NULL DEFAULT ''`

// DecodeExact decodes JSON keeping every number as the text it was written
// with (json.Number). A payload goes through this on the way in and on the
// way back out of the log, so the log holds the number the client sent: as a
// float64 an integer past 2^53 is another number (#10, ADR-018).
func DecodeExact(r io.Reader, v any) error {
	dec := json.NewDecoder(r)
	dec.UseNumber()
	return dec.Decode(v)
}

// NewEvent is the caller-supplied intent to record a fact.
type NewEvent struct {
	// Optional client-supplied id (UUID). Absent ⇒ the server generates a v7.
	ID            string         `json:"id,omitempty"`
	Type          string         `json:"type"`
	StreamID      string         `json:"streamId"`
	Actor         string         `json:"actor"`
	Payload       map[string]any `json:"payload"`
	CausationID   *string        `json:"causationId,omitempty"`
	CorrelationID *string        `json:"correlationId,omitempty"`
	Metadata      map[string]any `json:"metadata"`
}

// StoredEvent is the immutable fact as it lives in the log.
type StoredEvent struct {
	Tenant        string         `json:"tenant"`
	ID            string         `json:"id"`
	StreamID      string         `json:"streamId"`
	StreamType    string         `json:"streamType"`
	Version       int64          `json:"version"`
	GlobalSeq     int64          `json:"globalSeq"`
	Type          string         `json:"type"`
	Actor         string         `json:"actor"`
	Payload       map[string]any `json:"payload"`
	CausationID   *string        `json:"causationId,omitempty"`
	CorrelationID *string        `json:"correlationId,omitempty"`
	Metadata      map[string]any `json:"metadata"`
	RecordedAt    int64          `json:"recordedAt"`
}

// StreamTypeError is raised when a supplied streamType conflicts with the
// stream's existing type (fixed by its first event).
type StreamTypeError struct{ StreamID, Existing, Supplied string }

func (e *StreamTypeError) Error() string {
	return fmt.Sprintf("stream %q is of type %q; cannot append as %q", e.StreamID, e.Existing, e.Supplied)
}

// ConcurrencyError is raised when the stream moved past expectedVersion.
type ConcurrencyError struct{ Actual int64 }

func (e *ConcurrencyError) Error() string {
	return fmt.Sprintf("concurrency conflict: stream is at version %d", e.Actual)
}

// DuplicateError is raised when a client-supplied event id already exists and
// the append is not an exact retry of the one that wrote it. Ids are unique
// across tenants, so it says nothing about the event that holds the id.
type DuplicateError struct{ ID string }

func (e *DuplicateError) Error() string {
	return fmt.Sprintf("duplicate event: id %s already exists", e.ID)
}

// IsUniqueViolation reports whether err is a UNIQUE constraint failure — the
// DB-level backstop behind optimistic concurrency (dialect-aware).
func IsUniqueViolation(err error) bool {
	return dialect.IsUniqueViolation(err)
}

// Store wraps a dialect-aware Conn. NowFunc/IDFunc are injectable for tests.
type Store struct {
	db      *dialect.Conn
	NowFunc func() int64
	IDFunc  func() string
}

func New(db *dialect.Conn) *Store {
	return &Store{db: db}
}

func (s *Store) now() int64 {
	if s.NowFunc != nil {
		return s.NowFunc()
	}
	return nowMillis()
}

func (s *Store) id() string {
	if s.IDFunc != nil {
		return s.IDFunc()
	}
	return newUUID()
}

// StreamVersion returns the current version of a stream (0 if none).
func (s *Store) StreamVersion(tenant, streamID string) (int64, error) {
	var v sql.NullInt64
	err := s.db.QueryRow(
		`SELECT MAX(version) FROM events WHERE tenant = ? AND stream_id = ?`,
		tenant, streamID,
	).Scan(&v)
	if err != nil {
		return 0, err
	}
	if !v.Valid {
		return 0, nil
	}
	return v.Int64, nil
}

// AppendResult mirrors the TS AppendResult.
type AppendResult struct {
	Events  []StoredEvent `json:"events"`
	Version int64         `json:"version"`
	// Replayed: nothing was written; these are the events an earlier append
	// with the same client-supplied ids stored.
	Replayed bool `json:"replayed,omitempty"`
}

// Append writes events to the end of a stream with optimistic concurrency.
// The check + insert run in a transaction; the UNIQUE index is the ultimate
// backstop under a race (surfaced as a unique violation → the caller maps 409).
// streamType fixes the stream's kind on first append; a later conflicting
// non-empty value is a StreamTypeError.
//
// A locked database is retried with the whole transaction, version check
// included: the refused attempt wrote nothing, and if another writer moved the
// stream in the meantime the retry says so with a ConcurrencyError.
func (s *Store) Append(tenant, streamID, streamType string, expectedVersion int64, events []NewEvent) (*AppendResult, error) {
	if len(events) == 0 {
		return &AppendResult{Events: []StoredEvent{}, Version: expectedVersion}, nil
	}
	var res *AppendResult
	var refused error // our own verdict, never a reason to retry
	err := dialect.RetryBusy("append", func() (err error) {
		res, err = s.appendOnce(tenant, streamID, streamType, expectedVersion, events)
		switch err.(type) {
		case *ConcurrencyError, *StreamTypeError, *DuplicateError:
			refused, err = err, nil
		}
		return err
	})
	if err != nil && IsUniqueViolation(err) {
		// Another tenant's append took one of these ids between our lookup
		// and our insert (tenants do not serialize each other on Postgres).
		if found, id, lerr := lookupIDs(s.db, events); lerr == nil && len(found) > 0 {
			return nil, &DuplicateError{ID: id}
		}
	}
	if refused != nil {
		return nil, refused
	}
	if err != nil {
		return nil, err
	}
	return res, nil
}

// appendOnce is one attempt at Append, in one transaction.
func (s *Store) appendOnce(tenant, streamID, streamType string, expectedVersion int64, events []NewEvent) (*AppendResult, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback() //nolint:errcheck

	// One append per tenant at a time, so a tenant's events commit in
	// globalSeq order and a reader never sees seq N+1 while N is still in
	// flight (issue #13). Postgres assigns an identity at insert, not at
	// commit, so it needs the lock; it is transaction-scoped and released by
	// commit, rollback or a dropped connection, so it cannot be left held.
	// SQLite and sqld already run one write transaction at a time. The
	// two-key form keeps foldbase's locks apart from anyone else's in the
	// same database; a hash collision between tenants only serializes them.
	if s.db.D.Kind == dialect.Postgres {
		if _, err := tx.Exec(`SELECT pg_advisory_xact_lock(hashtext('foldbase.append'), hashtext(?))`, tenant); err != nil {
			return nil, err
		}
	}

	// A client-supplied id that exists decides the append before the version
	// does: an exact retry gets its original result, anything else is a
	// duplicate (#17). Appends without ids pay nothing.
	if res, err := replay(tx, tenant, streamID, streamType, expectedVersion, events); res != nil || err != nil {
		return res, err
	}

	// Version + existing stream type in one aggregate query (all events of a
	// stream share one stream_type, so MAX() reads it for free).
	var cur int64
	var nv sql.NullInt64
	var nt sql.NullString
	if err := tx.QueryRow(`SELECT MAX(version), MAX(stream_type) FROM events WHERE tenant = ? AND stream_id = ?`, tenant, streamID).Scan(&nv, &nt); err != nil {
		return nil, err
	}
	if nv.Valid {
		cur = nv.Int64
	}
	if cur != expectedVersion {
		return nil, &ConcurrencyError{Actual: cur}
	}
	existing := ""
	if nt.Valid {
		existing = nt.String
	}
	if cur > 0 && streamType != "" && existing != streamType {
		return nil, &StreamTypeError{StreamID: streamID, Existing: existing, Supplied: streamType}
	}
	if cur > 0 {
		streamType = existing
	}

	now := s.now()
	stored := make([]StoredEvent, 0, len(events))
	for i, e := range events {
		version := cur + int64(i) + 1
		// Client-supplied id wins (an idempotency key, ADR-017); else generate.
		id := e.ID
		if id == "" {
			id = s.id()
		}
		payload := e.Payload
		if payload == nil {
			payload = map[string]any{}
		}
		metadata := e.Metadata
		if metadata == nil {
			metadata = map[string]any{}
		}
		pj, _ := json.Marshal(payload)
		mj, _ := json.Marshal(metadata)

		const insertSQL = `INSERT INTO events
			 (id, tenant, stream_id, stream_type, version, type, actor, payload, causation_id, correlation_id, metadata, recorded_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
		args := []any{id, tenant, streamID, streamType, version, e.Type, e.Actor, string(pj),
			nullStr(e.CausationID), nullStr(e.CorrelationID), string(mj), now}

		// Postgres has no LastInsertId; it returns the assigned global_seq.
		// SQLite reports it via LastInsertId(). Same row, two retrieval paths.
		var gs int64
		if s.db.D.Kind == dialect.Postgres {
			if err := tx.QueryRow(insertSQL+" RETURNING global_seq", args...).Scan(&gs); err != nil {
				return nil, err
			}
		} else {
			res, err := tx.Exec(insertSQL, args...)
			if err != nil {
				return nil, err
			}
			if gs, err = res.LastInsertId(); err != nil {
				return nil, err
			}
		}
		stored = append(stored, StoredEvent{
			Tenant: tenant, ID: id, StreamID: streamID, StreamType: streamType, Version: version, GlobalSeq: gs,
			Type: e.Type, Actor: e.Actor, Payload: payload,
			CausationID: e.CausationID, CorrelationID: e.CorrelationID,
			Metadata: metadata, RecordedAt: now,
		})
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &AppendResult{Events: stored, Version: cur + int64(len(events))}, nil
}

// lookupIDs reads the stored events that hold a client-supplied id of this
// batch, in any tenant (ids are unique across tenants), and names the first
// such id in batch order. An id used twice in the batch is a duplicate.
func lookupIDs(q Querier, events []NewEvent) (found map[string]StoredEvent, first string, err error) {
	ids := make([]any, 0, len(events))
	seen := map[string]bool{}
	for _, e := range events {
		if e.ID == "" {
			continue
		}
		if seen[e.ID] {
			return nil, "", &DuplicateError{ID: e.ID}
		}
		seen[e.ID] = true
		ids = append(ids, e.ID)
	}
	if len(ids) == 0 {
		return nil, "", nil
	}
	marks := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	rows, err := scanEvents(q.Query(`SELECT `+selectCols+` FROM events WHERE id IN (`+marks+`)`, ids...))
	if err != nil || len(rows) == 0 {
		return nil, "", err
	}
	found = make(map[string]StoredEvent, len(rows))
	for _, r := range rows {
		found[r.ID] = r
	}
	for _, e := range events {
		if _, ok := found[e.ID]; ok {
			return found, e.ID, nil
		}
	}
	return found, "", nil
}

// replay answers an append whose client-supplied ids already exist. It returns
// (nil, nil) when none does. When every event of the batch is stored in this
// tenant, on this stream, at the positions this append asked for and with the
// same type, actor and payload, the append is a retry of one that landed: the
// stored events are its result. Otherwise it is a DuplicateError.
func replay(q Querier, tenant, streamID, streamType string, expectedVersion int64, events []NewEvent) (*AppendResult, error) {
	found, first, err := lookupIDs(q, events)
	if err != nil || len(found) == 0 {
		return nil, err
	}
	stored := make([]StoredEvent, 0, len(events))
	for i, e := range events {
		st, ok := found[e.ID]
		if !ok || st.Tenant != tenant || st.StreamID != streamID || st.Version != expectedVersion+int64(i)+1 ||
			st.Type != e.Type || st.Actor != e.Actor || (streamType != "" && st.StreamType != streamType) {
			return nil, &DuplicateError{ID: first}
		}
		payload := e.Payload
		if payload == nil {
			payload = map[string]any{}
		}
		a, _ := json.Marshal(payload)
		b, _ := json.Marshal(st.Payload)
		if string(a) != string(b) {
			return nil, &DuplicateError{ID: first}
		}
		stored = append(stored, st)
	}
	return &AppendResult{Events: stored, Version: expectedVersion + int64(len(events)), Replayed: true}, nil
}

const selectCols = `global_seq, id, tenant, stream_id, stream_type, version, type, actor, payload, causation_id, correlation_id, metadata, recorded_at`

// limitClause appends a LIMIT when limit > 0 (0 = unbounded, internal replay).
func limitClause(sqlStr string, limit int64, args []any) (string, []any) {
	if limit > 0 {
		return sqlStr + ` LIMIT ?`, append(args, limit)
	}
	return sqlStr, args
}

// ReadStream reads one stream's history in version order (limit 0 = all).
func (s *Store) ReadStream(tenant, streamID string, fromVersion, limit int64) ([]StoredEvent, error) {
	q, args := limitClause(
		`SELECT `+selectCols+` FROM events WHERE tenant = ? AND stream_id = ? AND version > ? ORDER BY version ASC`,
		limit, []any{tenant, streamID, fromVersion},
	)
	rows, err := s.db.Query(q, args...)
	return scanEvents(rows, err)
}

// ReadByCorrelation reads events with a correlationId, in global order.
func (s *Store) ReadByCorrelation(tenant, correlationID string, limit int64) ([]StoredEvent, error) {
	q, args := limitClause(
		`SELECT `+selectCols+` FROM events WHERE tenant = ? AND correlation_id = ? ORDER BY global_seq ASC`,
		limit, []any{tenant, correlationID},
	)
	rows, err := s.db.Query(q, args...)
	return scanEvents(rows, err)
}

// ReadAll reads the tenant log in global order. streamType "" = every stream;
// otherwise a category read. limit 0 = unbounded (internal replay).
func (s *Store) ReadAll(tenant string, fromGlobalSeq int64, streamType string, limit int64) ([]StoredEvent, error) {
	return readAll(s.db, tenant, fromGlobalSeq, streamType, limit)
}

// Querier is what a log read needs: the connection, or a transaction that
// must see the log as of its own snapshot (the fold reads inside its own).
type Querier interface {
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

// ReadLog reads a tenant's events after globalSeq `after`, in global order, at
// most limit of them (0 = unbounded), through q.
func ReadLog(q Querier, tenant string, after, limit int64) ([]StoredEvent, error) {
	return readAll(q, tenant, after, "", limit)
}

// Head is the tenant's highest globalSeq, 0 for a tenant with no events.
func Head(q Querier, tenant string) (int64, error) {
	var head sql.NullInt64
	if err := q.QueryRow(`SELECT MAX(global_seq) FROM events WHERE tenant = ?`, tenant).Scan(&head); err != nil {
		return 0, err
	}
	return head.Int64, nil
}

func readAll(q Querier, tenant string, fromGlobalSeq int64, streamType string, limit int64) ([]StoredEvent, error) {
	sqlStr := `SELECT ` + selectCols + ` FROM events WHERE tenant = ? AND global_seq > ?`
	args := []any{tenant, fromGlobalSeq}
	if streamType != "" {
		sqlStr += ` AND stream_type = ?`
		args = append(args, streamType)
	}
	sqlStr += ` ORDER BY global_seq ASC`
	qs, args := limitClause(sqlStr, limit, args)
	rows, err := q.Query(qs, args...)
	return scanEvents(rows, err)
}

func scanEvents(rows *sql.Rows, err error) ([]StoredEvent, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []StoredEvent{}
	for rows.Next() {
		var (
			e             StoredEvent
			payload, meta string
			caus, corr    sql.NullString
		)
		if err := rows.Scan(&e.GlobalSeq, &e.ID, &e.Tenant, &e.StreamID, &e.StreamType, &e.Version, &e.Type, &e.Actor,
			&payload, &caus, &corr, &meta, &e.RecordedAt); err != nil {
			return nil, err
		}
		if err := DecodeExact(strings.NewReader(payload), &e.Payload); err != nil {
			return nil, err
		}
		if err := DecodeExact(strings.NewReader(meta), &e.Metadata); err != nil {
			return nil, err
		}
		if caus.Valid {
			e.CausationID = &caus.String
		}
		if corr.Valid {
			e.CorrelationID = &corr.String
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func nullStr(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}
