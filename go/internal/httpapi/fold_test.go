package httpapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
)

// Issues #14 and #15: the live fold must end where a rebuild ends, and a
// rebuild must be atomic. These run on SQLite in memory, and on Postgres when
// FOLDBASE_TEST_PG is set (`just test-go-pg`).

func mustStatus(t *testing.T, res *http.Response, want int, what string) {
	t.Helper()
	defer res.Body.Close()
	if res.StatusCode != want {
		b, _ := io.ReadAll(res.Body)
		t.Fatalf("%s: status %d, want %d: %s", what, res.StatusCode, want, b)
	}
}

func queryRows(t *testing.T, url, name string, body map[string]any) []map[string]any {
	t.Helper()
	res := do(t, "POST", url+"/v1/query/"+name, body)
	defer res.Body.Close()
	if res.StatusCode != 200 {
		b, _ := io.ReadAll(res.Body)
		t.Fatalf("query %s: %d %s", name, res.StatusCode, b)
	}
	var out struct {
		Rows []map[string]any `json:"rows"`
	}
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out.Rows
}

// appendOne posts one event to a stream; it reports instead of failing, so it
// can run on a goroutine.
func appendOne(url, stream string, expected int64, typ string, payload map[string]any) error {
	b, _ := json.Marshal(map[string]any{
		"expectedVersion": expected,
		"events":          []map[string]any{{"type": typ, "actor": "test", "payload": payload}},
	})
	req, _ := http.NewRequest("POST", url+"/v1/streams/"+stream, bytes.NewReader(b))
	req.Header.Set("X-Tenant-ID", "acme")
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		body, _ := io.ReadAll(res.Body)
		return fmt.Errorf("append %s: %d %s", stream, res.StatusCode, body)
	}
	return nil
}

// #14: many streams write one keyed row at once. `set` is last-writer-wins, so
// the live view must hold the value of the event with the highest globalSeq —
// the one a rebuild ends with — and `inc` must count every event exactly once.
func TestLiveFoldMatchesRebuild(t *testing.T) {
	srv := newTestServer(t)
	mustStatus(t, do(t, "PUT", srv.URL+"/v1/projections", map[string]any{
		"name":    "latest",
		"columns": map[string]any{"last": "text", "n": "integer"},
		"on": map[string]any{
			"Touched": map[string]any{"op": "upsert", "key": "$.sku", "set": map[string]any{"last": "$.who"}, "inc": map[string]any{"n": 1}},
		},
	}), 200, "register")
	mustStatus(t, do(t, "PUT", srv.URL+"/v1/policies", map[string]any{"name": "latest", "role": "*"}), 200, "policy")

	const rounds, writers = 20, 16
	for round := 0; round < rounds; round++ {
		sku := fmt.Sprintf("sku-%d", round)
		var wg sync.WaitGroup
		errs := make(chan error, writers)
		for w := 0; w < writers; w++ {
			wg.Add(1)
			go func(w int) {
				defer wg.Done()
				errs <- appendOne(srv.URL, fmt.Sprintf("r%d-w%d", round, w), 0, "Touched",
					map[string]any{"sku": sku, "who": fmt.Sprintf("w%d", w)})
			}(w)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
	}

	live := map[string]map[string]any{}
	for _, r := range queryRows(t, srv.URL, "latest", map[string]any{"limit": 1000}) {
		live[r["id"].(string)] = r
	}
	mustStatus(t, do(t, "POST", srv.URL+"/admin/rebuild", map[string]any{"name": "latest"}), 200, "rebuild")
	rebuilt := queryRows(t, srv.URL, "latest", map[string]any{"limit": 1000})
	if len(rebuilt) != rounds || len(live) != rounds {
		t.Fatalf("rows: live %d, rebuilt %d, want %d", len(live), len(rebuilt), rounds)
	}
	for _, r := range rebuilt {
		l := live[r["id"].(string)]
		if fmt.Sprint(l["last"]) != fmt.Sprint(r["last"]) || fmt.Sprint(l["n"]) != fmt.Sprint(r["n"]) {
			t.Errorf("%s: live last=%v n=%v, rebuild last=%v n=%v", r["id"], l["last"], l["n"], r["last"], r["n"])
		}
		if fmt.Sprint(r["n"]) != fmt.Sprint(writers) {
			t.Errorf("%s: n=%v, want %d", r["id"], r["n"], writers)
		}
	}
}

// #15: a query issued while a rebuild runs sees the old view or the new one,
// never a partial one; an append that races the rebuild is in the view after.
func TestRebuildIsAtomic(t *testing.T) {
	srv := newTestServer(t)
	def := map[string]any{
		"name":    "items",
		"columns": map[string]any{"title": "text", "n": "integer"},
		"on": map[string]any{
			"Added": map[string]any{"op": "upsert", "set": map[string]any{"title": "$.title"}, "inc": map[string]any{"n": 1}},
		},
	}
	mustStatus(t, do(t, "PUT", srv.URL+"/v1/projections", def), 200, "register")
	mustStatus(t, do(t, "PUT", srv.URL+"/v1/policies", map[string]any{"name": "items", "role": "*"}), 200, "policy")

	const seeded = 400
	for i := 0; i < seeded; i++ {
		if err := appendOne(srv.URL, fmt.Sprintf("item-%d", i), 0, "Added", map[string]any{"title": "x"}); err != nil {
			t.Fatal(err)
		}
	}

	var stop atomic.Bool
	var partial atomic.Int64
	var appended atomic.Int64
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { // reader: every snapshot must be whole
		defer wg.Done()
		for !stop.Load() {
			rows := queryRows(t, srv.URL, "items", map[string]any{"limit": 10000})
			if len(rows) < seeded {
				partial.Add(1)
			}
		}
	}()
	go func() { // writer: appends that race the rebuilds
		defer wg.Done()
		for i := 0; !stop.Load(); i++ {
			if err := appendOne(srv.URL, fmt.Sprintf("late-%d", i), 0, "Added", map[string]any{"title": "late"}); err != nil {
				t.Error(err)
				return
			}
			appended.Add(1)
		}
	}()
	for i := 0; i < 5; i++ {
		mustStatus(t, do(t, "PUT", srv.URL+"/v1/projections", def), 200, "re-register")
		mustStatus(t, do(t, "POST", srv.URL+"/admin/rebuild", map[string]any{}), 200, "rebuild")
	}
	stop.Store(true)
	wg.Wait()

	if n := partial.Load(); n > 0 {
		t.Errorf("%d queries saw a partial view during a rebuild", n)
	}
	rows := queryRows(t, srv.URL, "items", map[string]any{"limit": 10000})
	if want := seeded + int(appended.Load()); len(rows) != want {
		t.Errorf("after the race: %d rows, want %d (an append racing a rebuild was lost or doubled)", len(rows), want)
	}
	for _, r := range rows {
		if fmt.Sprint(r["n"]) != "1" {
			t.Errorf("%s: n=%v, want 1 (folded more than once)", r["id"], r["n"])
			break
		}
	}
}

// ── #16: a definition is shared by every tenant ──────────────────────────────

func as(tenant string) map[string]string { return map[string]string{"X-Tenant-ID": tenant} }

func rowsAs(t *testing.T, url, tenant, name string) []map[string]any {
	t.Helper()
	res := doAs(t, "POST", url+"/v1/query/"+name, as(tenant), map[string]any{"limit": 1000})
	defer res.Body.Close()
	if res.StatusCode != 200 {
		b, _ := io.ReadAll(res.Body)
		t.Fatalf("query %s as %s: %d %s", name, tenant, res.StatusCode, b)
	}
	var out struct {
		Rows []map[string]any `json:"rows"`
	}
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out.Rows
}

func appendAs(t *testing.T, url, tenant, stream string, expected int, typ string, payload map[string]any) {
	t.Helper()
	mustStatus(t, doAs(t, "POST", url+"/v1/streams/"+stream, as(tenant), map[string]any{
		"expectedVersion": expected,
		"events":          []map[string]any{{"type": typ, "actor": "test", "payload": payload}},
	}), 200, "append as "+tenant)
}

// The way baseworks services use foldbase: the app registers its definitions
// as one tenant ("platform") and writes each organisation's events as that
// organisation. A changed definition must reach the organisations' views too.
func TestChangedDefinitionReachesEveryTenant(t *testing.T) {
	srv := newTestServer(t)
	v1 := map[string]any{
		"name": "people", "columns": map[string]any{"name": "text"},
		"on": map[string]any{"Joined": map[string]any{"op": "upsert", "set": map[string]any{"name": "$.name"}}},
	}
	mustStatus(t, doAs(t, "PUT", srv.URL+"/v1/projections", as("platform"), v1), 200, "register v1")
	mustStatus(t, doAs(t, "PUT", srv.URL+"/v1/policies", as("platform"), map[string]any{"name": "people", "role": "*"}), 200, "policy")
	appendAs(t, srv.URL, "org-a", "p1", 0, "Joined", map[string]any{"name": "Ada", "team": "core"})
	appendAs(t, srv.URL, "org-b", "p1", 0, "Joined", map[string]any{"name": "Bo", "team": "ops"})

	// The next release of the app adds a column fed from the same events.
	v2 := map[string]any{
		"name": "people", "columns": map[string]any{"name": "text", "team": "text"},
		"on": map[string]any{"Joined": map[string]any{"op": "upsert", "set": map[string]any{"name": "$.name", "team": "$.team"}}},
	}
	mustStatus(t, doAs(t, "PUT", srv.URL+"/v1/projections", as("platform"), v2), 200, "register v2")

	for tenant, team := range map[string]string{"org-a": "core", "org-b": "ops"} {
		rows := rowsAs(t, srv.URL, tenant, "people")
		if len(rows) != 1 || fmt.Sprint(rows[0]["team"]) != team {
			t.Errorf("%s: rows %v, want one row with team=%s (the view kept the old definition)", tenant, rows, team)
		}
	}
}

// A projection registered after the events exist covers every tenant's
// history, not only the registering tenant's.
func TestNewProjectionCoversEveryTenantsHistory(t *testing.T) {
	srv := newTestServer(t)
	appendAs(t, srv.URL, "org-a", "p1", 0, "Joined", map[string]any{"name": "Ada"})
	appendAs(t, srv.URL, "org-a", "p2", 0, "Joined", map[string]any{"name": "Al"})
	appendAs(t, srv.URL, "org-b", "p1", 0, "Joined", map[string]any{"name": "Bo"})
	mustStatus(t, doAs(t, "PUT", srv.URL+"/v1/projections", as("platform"), map[string]any{
		"name": "roster", "columns": map[string]any{"name": "text"},
		"on": map[string]any{"Joined": map[string]any{"op": "upsert", "set": map[string]any{"name": "$.name"}}},
	}), 200, "register")
	mustStatus(t, doAs(t, "PUT", srv.URL+"/v1/policies", as("platform"), map[string]any{"name": "roster", "role": "*"}), 200, "policy")
	if n := len(rowsAs(t, srv.URL, "org-a", "roster")); n != 2 {
		t.Errorf("org-a: %d rows, want 2", n)
	}
	if n := len(rowsAs(t, srv.URL, "org-b", "roster")); n != 1 {
		t.Errorf("org-b: %d rows, want 1", n)
	}
}

// The same definition registered again (every app boot) rebuilds nothing; a
// changed one rebuilds the calling tenant at once.
func TestSameDefinitionAgainDoesNotRebuild(t *testing.T) {
	srv := newTestServer(t)
	def := func(extra string) map[string]any {
		cols := map[string]any{"name": "text"}
		if extra != "" {
			cols[extra] = "text"
		}
		return map[string]any{
			"name": "people", "columns": cols,
			"on": map[string]any{"Joined": map[string]any{"op": "upsert", "set": map[string]any{"name": "$.name"}}},
		}
	}
	rebuiltFrom := func(body map[string]any) float64 {
		res := do(t, "PUT", srv.URL+"/v1/projections", body)
		defer res.Body.Close()
		var out struct {
			RebuiltFrom float64 `json:"rebuiltFrom"`
		}
		if res.StatusCode != 200 || json.NewDecoder(res.Body).Decode(&out) != nil {
			t.Fatalf("register: %d", res.StatusCode)
		}
		return out.RebuiltFrom
	}
	appendAs(t, srv.URL, "acme", "p1", 0, "Joined", map[string]any{"name": "Ada"})
	if n := rebuiltFrom(def("")); n != 1 {
		t.Errorf("first registration: rebuiltFrom %v, want 1", n)
	}
	if n := rebuiltFrom(def("")); n != 0 {
		t.Errorf("same definition again: rebuiltFrom %v, want 0", n)
	}
	if n := rebuiltFrom(def("team")); n != 1 {
		t.Errorf("changed definition: rebuiltFrom %v, want 1", n)
	}
}
