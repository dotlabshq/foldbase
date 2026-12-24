// Package httpapi is the HTTP surface — the Go equivalent of the TS Hono app.
// Route classification into data/control planes mirrors ADR-003.
package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"sync"
	"time"

	"github.com/dotlabshq/foldbase/internal/auth"
	"github.com/dotlabshq/foldbase/internal/bus"
	"github.com/dotlabshq/foldbase/internal/dialect"
	"github.com/dotlabshq/foldbase/internal/fold"
	"github.com/dotlabshq/foldbase/internal/obs"
	"github.com/dotlabshq/foldbase/internal/readmodel"
	"github.com/dotlabshq/foldbase/internal/store"
)

var eventTypeRe = regexp.MustCompile(`^[A-Z][A-Za-z0-9]+$`)
var streamTypeRe = regexp.MustCompile(`^([a-z][a-z0-9_]*)?$`)

// Log reads page with a generous default; explicit limits may raise it.
const defaultReadLimit = 1000
const maxReadLimit = 10000

func readLimit(raw string) int64 {
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 1 {
		return defaultReadLimit
	}
	if n > maxReadLimit {
		return maxReadLimit
	}
	return n
}

// App holds the handler dependencies.
type App struct {
	store *store.Store
	reg   *readmodel.Registry
	db    dbExec
	fold  *fold.Folder
	bus   *bus.Bus
	mux   http.Handler
	// maxBody caps an append's body (MAX_BODY_BYTES); every other body is
	// capped at smallBody.
	maxBody int64
	// done is closed by Drain: streams end so a shutdown can finish.
	done     chan struct{}
	doneOnce sync.Once
}

// DefaultMaxBody is the append body limit when MAX_BODY_BYTES is not set.
const DefaultMaxBody = 8 << 20

// smallBody caps a query, a definition and an admin call.
const smallBody = 1 << 20

func (a *App) ServeHTTP(w http.ResponseWriter, r *http.Request) { a.mux.ServeHTTP(w, r) }

// Drain ends the open event streams (their clients reconnect from their
// cursor). Call it before http.Server.Shutdown, which waits for every open
// connection and would otherwise wait for a stream that never ends.
func (a *App) Drain() { a.doneOnce.Do(func() { close(a.done) }) }

// MaxBody is the append body limit in force.
func (a *App) MaxBody() int64 { return a.maxBody }

// maxBodyFromEnv reads MAX_BODY_BYTES; unset, empty or not a positive number
// is the default.
func maxBodyFromEnv() int64 {
	if n, err := strconv.ParseInt(os.Getenv("MAX_BODY_BYTES"), 10, 64); err == nil && n > 0 {
		return n
	}
	return DefaultMaxBody
}

// tooLarge answers 413 when err is a body cut off at its limit.
func tooLarge(w http.ResponseWriter, err error) bool {
	var mbe *http.MaxBytesError
	if !errors.As(err, &mbe) {
		return false
	}
	writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{
		"error": "body_too_large", "limit": mbe.Limit,
		"message": "the request body is larger than this server accepts",
	})
	return true
}

// unbounded lifts the server's write and read deadlines from one response: an
// event stream, or a call that rebuilds a view before it answers.
func unbounded(w http.ResponseWriter) {
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})
	_ = rc.SetReadDeadline(time.Time{})
}

// dbExec is the minimal SQL surface the read-model engine needs.
type dbExec = readmodel.SQLDB

// New builds the http.Handler.
// fold.Init must have run on db.
func New(st *store.Store, reg *readmodel.Registry, db *dialect.Conn) *App {
	a := &App{store: st, reg: reg, db: db, fold: fold.New(db, reg), bus: bus.New(),
		maxBody: maxBodyFromEnv(), done: make(chan struct{})}
	a.fold.Kick() // views left stale by an upgrade or an interrupted sweep
	mux := http.NewServeMux()

	mux.HandleFunc("GET /healthz", a.health)
	mux.HandleFunc("GET /metrics", a.metrics)
	mux.HandleFunc("GET /v1/streams/{streamId}/version", a.withAuth(a.streamVersion))
	mux.HandleFunc("POST /v1/streams/{streamId}", a.withAuth(a.append))
	mux.HandleFunc("GET /v1/streams/{streamId}", a.withAuth(a.readStream))
	mux.HandleFunc("GET /v1/events/by-correlation/{correlationId}", a.withAuth(a.byCorrelation))
	mux.HandleFunc("GET /v1/events", a.withAuth(a.readAll))
	mux.HandleFunc("GET /v1/subscribe", a.withAuth(a.subscribe))
	mux.HandleFunc("POST /v1/query/{name}", a.withAuth(a.query))
	mux.HandleFunc("PUT /v1/projections", a.withAuth(a.putProjection))
	mux.HandleFunc("PUT /v1/policies", a.withAuth(a.putPolicy))
	mux.HandleFunc("POST /admin/reload", a.withAuth(a.adminReload))
	mux.HandleFunc("POST /admin/rebuild", a.withAuth(a.adminRebuild))

	a.mux = observe(mux)
	return a
}

// ── helpers ───────────────────────────────────────────────────────────────────

func writeJSON(w http.ResponseWriter, status int, v any) {
	noteError(w, status, v)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, code string) {
	writeJSON(w, status, map[string]any{"error": code})
}

type authedHandler func(w http.ResponseWriter, r *http.Request, res *auth.Resolved)

// withAuth resolves the trust boundary once and hands the result to the handler.
func (a *App) withAuth(h authedHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		limit := int64(smallBody)
		if r.Pattern == "POST /v1/streams/{streamId}" {
			limit = a.maxBody
		}
		r.Body = http.MaxBytesReader(under(w), r.Body, limit)
		res, aerr := auth.Resolve(r)
		if aerr != nil {
			writeJSON(w, aerr.Status, map[string]any{"error": aerr.Message})
			return
		}
		infoOf(r).tenant = res.Tenant
		defer func() {
			if rec := recover(); rec != nil {
				text := toStr(rec)
				if err, ok := rec.(error); ok {
					text = dialect.LogText(err)
				}
				slog.Error(fmt.Sprintf("panic: %s: %s", describe(r, res), text), infoOf(r).attrs()...)
				writeInternal(w, toStr(rec))
			}
		}()
		h(w, r, res)
	}
}

// fail answers 500 for an operation the database (or anything else) failed,
// and logs which one. Payloads are never logged.
func fail(w http.ResponseWriter, r *http.Request, res *auth.Resolved, op string, err error) {
	slog.Error(fmt.Sprintf("%s failed: %s: %s", op, describe(r, res), dialect.LogText(err)), infoOf(r).attrs()...)
	writeInternal(w, err.Error())
}

// describe names what a request was working on: route, tenant, and the stream
// or projection from the path.
func describe(r *http.Request, res *auth.Resolved) string {
	s := fmt.Sprintf("route=%q tenant=%q", r.Pattern, res.Tenant)
	if v := r.PathValue("streamId"); v != "" {
		s += fmt.Sprintf(" stream=%q", v)
	}
	if v := r.PathValue("name"); v != "" {
		s += fmt.Sprintf(" projection=%q", v)
	}
	return s
}

func writeInternal(w http.ResponseWriter, message string) {
	body := map[string]any{"error": "internal_server_error"}
	if os.Getenv("NODE_ENV") != "production" {
		body["message"] = message
	}
	writeJSON(w, 500, body)
}

func toStr(v any) string {
	if e, ok := v.(error); ok {
		return e.Error()
	}
	if s, ok := v.(string); ok {
		return s
	}
	return "unknown error"
}

// ── handlers ──────────────────────────────────────────────────────────────────

func (a *App) health(w http.ResponseWriter, _ *http.Request) {
	names := []string{}
	for _, d := range a.reg.ListProjections() {
		names = append(names, d.Name)
	}
	writeJSON(w, 200, map[string]any{"ok": true, "service": "foldbase", "projections": names})
}

// logReader lets a caller read the raw log only with a service token (or in
// none mode): the same gate as append and subscribe. A user token is
// query-only — its reads go through projections and their policies, which do
// not cover the log (ADR-005).
func logReader(w http.ResponseWriter, res *auth.Resolved) bool {
	if !res.CanWrite {
		writeErr(w, 403, "reading the event log requires a service token")
		return false
	}
	return true
}

func (a *App) streamVersion(w http.ResponseWriter, r *http.Request, res *auth.Resolved) {
	if !logReader(w, res) {
		return
	}
	v, err := a.store.StreamVersion(res.Tenant, r.PathValue("streamId"))
	if err != nil {
		fail(w, r, res, "stream version", err)
		return
	}
	writeJSON(w, 200, map[string]any{"version": v})
}

type appendBody struct {
	ExpectedVersion *int64           `json:"expectedVersion"`
	StreamType      string           `json:"streamType"`
	Events          []store.NewEvent `json:"events"`
}

func (a *App) append(w http.ResponseWriter, r *http.Request, res *auth.Resolved) {
	if !res.CanWrite {
		writeErr(w, 403, "append requires a service token")
		return
	}
	var body appendBody
	if err := store.DecodeExact(r.Body, &body); err != nil {
		if tooLarge(w, err) {
			return
		}
		writeJSON(w, 400, map[string]any{"error": "invalid_append", "message": "body must be a JSON object"})
		return
	}
	if body.ExpectedVersion == nil || *body.ExpectedVersion < 0 {
		writeJSON(w, 400, map[string]any{"error": "invalid_append", "message": "expectedVersion must be a non-negative integer"})
		return
	}
	if len(body.Events) == 0 {
		writeJSON(w, 400, map[string]any{"error": "invalid_append", "message": "events must be a non-empty array"})
		return
	}
	if !streamTypeRe.MatchString(body.StreamType) {
		writeJSON(w, 400, map[string]any{"error": "invalid_append", "message": "streamType must be a lowercase identifier"})
		return
	}
	for i := range body.Events {
		e := &body.Events[i]
		if !eventTypeRe.MatchString(e.Type) {
			writeJSON(w, 400, map[string]any{"error": "invalid_append", "message": "event type must be PascalCase"})
			return
		}
		if e.ID != "" && !store.ValidID(e.ID) {
			writeJSON(w, 400, map[string]any{"error": "invalid_append", "message": "id must be a valid UUID"})
			return
		}
		if e.StreamID == "" {
			e.StreamID = r.PathValue("streamId")
		}
		if e.Actor == "" {
			writeJSON(w, 400, map[string]any{"error": "invalid_append", "message": "actor is required"})
			return
		}
		// Stamp the verified writer into metadata for audit (additive).
		if res.Subject != "" {
			if e.Metadata == nil {
				e.Metadata = map[string]any{}
			}
			if _, exists := e.Metadata["writtenBy"]; !exists {
				e.Metadata["writtenBy"] = res.Subject
			}
		}
	}

	result, err := a.store.Append(res.Tenant, r.PathValue("streamId"), body.StreamType, *body.ExpectedVersion, body.Events)
	if err != nil {
		if ce, ok := err.(*store.ConcurrencyError); ok {
			obs.AppendConflicts.Inc("concurrency")
			writeJSON(w, 409, map[string]any{"error": "concurrency_conflict", "actual": ce.Actual})
			return
		}
		if te, ok := err.(*store.StreamTypeError); ok {
			writeJSON(w, 400, map[string]any{"error": "invalid_append", "message": te.Error()})
			return
		}
		if de, ok := err.(*store.DuplicateError); ok {
			obs.AppendConflicts.Inc("duplicate")
			writeJSON(w, 409, map[string]any{"error": "duplicate_event", "id": de.ID,
				"message": "an event with this id already exists and this append is not a retry of the one that wrote it"})
			return
		}
		if store.IsUniqueViolation(err) {
			obs.AppendConflicts.Inc("concurrency")
			actual, _ := a.store.StreamVersion(res.Tenant, r.PathValue("streamId"))
			writeJSON(w, 409, map[string]any{"error": "concurrency_conflict", "actual": actual})
			return
		}
		fail(w, r, res, "append", err)
		return
	}

	// Fold AFTER the commit (log-first): catch the tenant's views up to the log
	// head, in globalSeq order (#14). A fold failure never fails the append; the
	// checkpoint stays where it was and the next catch-up folds these events.
	seqs := make([]int64, len(result.Events))
	for i, e := range result.Events {
		seqs[i] = e.GlobalSeq
	}
	through, ferr := a.fold.CatchUp(res.Tenant)
	if ferr != nil {
		obs.FoldFailures.Inc()
		slog.Error(fmt.Sprintf("fold failed (the next append or a rebuild folds it): tenant=%q stream=%q: %s",
			res.Tenant, r.PathValue("streamId"), dialect.LogText(ferr)), infoOf(r).attrs()...)
	}
	projected := ferr == nil && a.fold.Folded(res.Tenant, through, seqs)
	// Publish to live subscribers (SSE). The event is already durable; a slow
	// subscriber is dropped and reconnects from its cursor — never blocks here.
	// A replayed append wrote nothing: its events were published when they
	// were written.
	out := map[string]any{"events": result.Events, "version": result.Version, "projected": projected}
	if result.Replayed {
		obs.AppendReplays.Inc()
		out["replayed"] = true
	} else {
		obs.EventsAppended.Add(len(result.Events))
		for _, e := range result.Events {
			a.bus.Publish(res.Tenant, e)
		}
	}
	writeJSON(w, 200, out)
}

func (a *App) readStream(w http.ResponseWriter, r *http.Request, res *auth.Resolved) {
	if !logReader(w, res) {
		return
	}
	from := int64(0)
	if q := r.URL.Query().Get("fromVersion"); q != "" {
		from, _ = strconv.ParseInt(q, 10, 64)
	}
	evs, err := a.store.ReadStream(res.Tenant, r.PathValue("streamId"), from, readLimit(r.URL.Query().Get("limit")))
	if err != nil {
		fail(w, r, res, "read stream", err)
		return
	}
	writeJSON(w, 200, evs)
}

func (a *App) byCorrelation(w http.ResponseWriter, r *http.Request, res *auth.Resolved) {
	if !logReader(w, res) {
		return
	}
	evs, err := a.store.ReadByCorrelation(res.Tenant, r.PathValue("correlationId"), readLimit(r.URL.Query().Get("limit")))
	if err != nil {
		fail(w, r, res, "read by correlation", err)
		return
	}
	writeJSON(w, 200, evs)
}

// subscribe streams appended events over SSE (ADR-009). Service-level callers
// only: the raw log bypasses row policies, so the owning app subscribes with a
// service token and relays to its own users. Catch-up from a cursor
// (Last-Event-ID or ?fromGlobalSeq), then live tail from the in-process bus;
// each event's SSE id is its globalSeq, so reconnects resume gap-free.
func (a *App) subscribe(w http.ResponseWriter, r *http.Request, res *auth.Resolved) {
	if !res.CanWrite { // service token (or none mode) — same gate as append
		writeErr(w, 403, "subscribe requires a service token")
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, 500, "streaming unsupported")
		return
	}
	unbounded(w) // a stream has no deadline; Drain ends it on shutdown
	typeFilter := r.URL.Query().Get("type")
	from := int64(0)
	if q := r.URL.Query().Get("fromGlobalSeq"); q != "" {
		from, _ = strconv.ParseInt(q, 10, 64)
	}
	// SSE reconnect: Last-Event-ID (the last globalSeq we delivered) wins.
	if lid := r.Header.Get("Last-Event-ID"); lid != "" {
		if n, err := strconv.ParseInt(lid, 10, 64); err == nil {
			from = n
		}
	}

	// Subscribe to live BEFORE catch-up so an append in between still wakes
	// us; the cursor read after it skips whatever catch-up already sent.
	id, ch, over := a.bus.Subscribe(res.Tenant)
	defer a.bus.Unsubscribe(res.Tenant, id)
	obs.SSESubscribers.Inc()
	defer obs.SSESubscribers.Dec()

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no") // disable proxy buffering (nginx)
	w.WriteHeader(200)
	flusher.Flush()

	send := func(e store.StoredEvent) {
		b, _ := json.Marshal(e)
		fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", e.GlobalSeq, e.Type, b)
		flusher.Flush()
	}

	// Every event comes from the log, read from the cursor in globalSeq order
	// (tenant-scoped, optional category). The bus only says "something was
	// appended": the order in which appends reach it is not their commit
	// order, so its events are never sent themselves (issue #13). The store
	// makes a tenant's events commit in globalSeq order, so a cursor read
	// never skips one.
	lastSeq := from
	drain := func() bool {
		for {
			events, err := a.store.ReadAll(res.Tenant, lastSeq, typeFilter, maxReadLimit)
			if err != nil {
				return false
			}
			for _, e := range events {
				send(e)
				lastSeq = e.GlobalSeq
			}
			if int64(len(events)) < maxReadLimit {
				return true
			}
		}
	}

	// Catch-up, then a comment line that signals "caught up, now live" and
	// doubles as a flush.
	if !drain() {
		return
	}
	fmt.Fprint(w, ": live\n\n")
	flusher.Flush()

	ticker := time.NewTicker(25 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-a.done: // shutting down; the client reconnects from its cursor
			return
		case <-over: // fell behind → end; client reconnects and catches up
			return
		case <-ticker.C:
			fmt.Fprint(w, ": ping\n\n") // heartbeat keeps proxies from timing out
			flusher.Flush()
			if !drain() { // and a missed wake-up costs at most one interval
				return
			}
		case <-ch:
			// Coalesce: one read covers every wake-up already queued.
			for pending := true; pending; {
				select {
				case <-ch:
				default:
					pending = false
				}
			}
			if !drain() {
				return
			}
		}
	}
}

// readAll pages the tenant log; ?type= narrows to one stream category.
func (a *App) readAll(w http.ResponseWriter, r *http.Request, res *auth.Resolved) {
	if !logReader(w, res) {
		return
	}
	from := int64(0)
	if q := r.URL.Query().Get("fromGlobalSeq"); q != "" {
		from, _ = strconv.ParseInt(q, 10, 64)
	}
	evs, err := a.store.ReadAll(res.Tenant, from, r.URL.Query().Get("type"), readLimit(r.URL.Query().Get("limit")))
	if err != nil {
		fail(w, r, res, "read all", err)
		return
	}
	writeJSON(w, 200, evs)
}

func (a *App) query(w http.ResponseWriter, r *http.Request, res *auth.Resolved) {
	var body map[string]any
	if tooLarge(w, store.DecodeExact(r.Body, &body)) { // numbers in filters stay exact
		return
	}
	if body == nil {
		body = map[string]any{}
	}
	ctx := readmodel.AuthCtx{Tenant: res.Tenant, UID: res.Ctx.UID, Role: res.Ctx.Role, Email: res.Ctx.Email}
	// A view built with an older definition is rebuilt before it is read
	// (ADR-016) — only for a caller a policy lets in at all.
	if name := r.PathValue("name"); a.reg.GetPolicy(name, ctx.Role) != nil {
		if err := a.fold.Ensure(res.Tenant, name); err != nil {
			fail(w, r, res, "rebuild of "+strconv.Quote(name)+" before query", err)
			return
		}
	}
	result, err := readmodel.ExecQuery(a.db, a.reg, r.PathValue("name"), body, ctx)
	if err != nil {
		mapReadModelErr(w, r, res, "query", err)
		return
	}
	writeJSON(w, 200, result)
}

func (a *App) putProjection(w http.ResponseWriter, r *http.Request, res *auth.Resolved) {
	if !res.CanControl {
		writeErr(w, 403, "control plane requires a service token")
		return
	}
	if res.Pinned {
		// Definitions are shared by every tenant; a token that may act for one
		// tenant only must not change them for the others (ADR-016).
		writeErr(w, 403, "a token pinned to one tenant cannot change definitions")
		return
	}
	var def readmodel.ProjectionDef
	if err := json.NewDecoder(r.Body).Decode(&def); err != nil {
		if tooLarge(w, err) {
			return
		}
		writeErr(w, 400, "invalid_definition")
		return
	}
	unbounded(w) // a new or changed definition rebuilds before this answers
	if err := a.reg.SaveProjection(&def); err != nil {
		mapReadModelErr(w, r, res, "save projection "+strconv.Quote(def.Name), err)
		return
	}
	// A definition is shared by every tenant (ADR-016). The calling tenant's
	// view is rebuilt here when it is stale — a new or changed definition, not
	// the same one registered again; every other tenant's in the background,
	// and at the latest before a query reads it.
	replayed, skipped := 0, 0
	stale, err := a.fold.IsStale(res.Tenant, def.Name)
	if err == nil && stale {
		replayed, skipped, err = a.fold.Rebuild(res.Tenant, []string{def.Name})
	}
	if err != nil {
		fail(w, r, res, "rebuild of "+strconv.Quote(def.Name), err)
		return
	}
	a.fold.Kick()
	writeJSON(w, 200, map[string]any{"ok": true, "name": def.Name, "rebuiltFrom": replayed, "skipped": skipped})
}

func (a *App) putPolicy(w http.ResponseWriter, r *http.Request, res *auth.Resolved) {
	if !res.CanControl {
		writeErr(w, 403, "control plane requires a service token")
		return
	}
	if res.Pinned {
		// Definitions are shared by every tenant; a token that may act for one
		// tenant only must not change them for the others (ADR-016).
		writeErr(w, 403, "a token pinned to one tenant cannot change definitions")
		return
	}
	var def readmodel.PolicyDef
	if err := json.NewDecoder(r.Body).Decode(&def); err != nil {
		if tooLarge(w, err) {
			return
		}
		writeErr(w, 400, "invalid_definition")
		return
	}
	if err := a.reg.SavePolicy(&def); err != nil {
		mapReadModelErr(w, r, res, "save policy "+strconv.Quote(def.Name), err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "name": def.Name, "role": def.Role})
}

func (a *App) adminReload(w http.ResponseWriter, r *http.Request, res *auth.Resolved) {
	if !res.CanControl {
		writeErr(w, 403, "control plane requires a service token")
		return
	}
	if res.Pinned {
		// Definitions are shared by every tenant; a token that may act for one
		// tenant only must not change them for the others (ADR-016).
		writeErr(w, 403, "a token pinned to one tenant cannot change definitions")
		return
	}
	unbounded(w)
	if err := a.reg.Reload(); err != nil {
		fail(w, r, res, "reload definitions", err)
		return
	}
	names := []string{}
	for _, d := range a.reg.ListProjections() {
		names = append(names, d.Name)
	}
	writeJSON(w, 200, map[string]any{"ok": true, "projections": names})
}

func (a *App) adminRebuild(w http.ResponseWriter, r *http.Request, res *auth.Resolved) {
	if !res.CanControl {
		writeErr(w, 403, "control plane requires a service token")
		return
	}
	var body struct {
		Name string `json:"name"`
	}
	if tooLarge(w, json.NewDecoder(r.Body).Decode(&body)) {
		return
	}
	unbounded(w) // a rebuild takes as long as the tenant's log is
	var names []string
	what := "every projection"
	if body.Name != "" {
		if a.reg.GetProjection(body.Name) == nil {
			writeJSON(w, 404, map[string]any{"error": "unknown_projection", "name": body.Name})
			return
		}
		names, what = []string{body.Name}, strconv.Quote(body.Name)
	}
	replayed, skipped, err := a.fold.Rebuild(res.Tenant, names)
	if err != nil {
		fail(w, r, res, "rebuild of "+what, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "rebuiltFrom": replayed, "skipped": skipped})
}

func mapReadModelErr(w http.ResponseWriter, r *http.Request, res *auth.Resolved, op string, err error) {
	switch e := err.(type) {
	case *readmodel.NotFoundError:
		writeJSON(w, 404, map[string]any{"error": "not_found", "message": e.Msg})
	case *readmodel.ForbiddenError:
		writeJSON(w, 403, map[string]any{"error": "forbidden", "message": e.Msg})
	case *readmodel.ValidationError:
		writeJSON(w, 400, map[string]any{"error": "invalid_query", "message": e.Msg})
	default:
		fail(w, r, res, op, err)
	}
}
