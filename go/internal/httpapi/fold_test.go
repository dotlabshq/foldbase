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
