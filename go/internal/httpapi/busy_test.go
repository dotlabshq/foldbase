package httpapi

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/dotlabshq/foldbase/internal/dialect"
	"github.com/dotlabshq/foldbase/internal/fold"
	"github.com/dotlabshq/foldbase/internal/readmodel"
	"github.com/dotlabshq/foldbase/internal/store"
)

// serveFile boots the handler on a database file through the given dsn.
func serveFile(t *testing.T, dsn string, conns int) (*httptest.Server, *sql.DB) {
	t.Helper()
	t.Setenv("FOLDBASE_AUTH", "none")
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(conns)
	conn := dialect.New(db, dialect.Dialect{Kind: dialect.SQLite})
	for _, stmt := range strings.Split(conn.D.EventsSchema(), ";") {
		if strings.TrimSpace(stmt) != "" {
			if _, err := conn.Exec(stmt); err != nil {
				t.Fatal(err)
			}
		}
	}
	reg := readmodel.NewRegistry(conn, conn.D)
	if err := reg.Init(); err != nil {
		t.Fatal(err)
	}
	if err := fold.Init(conn); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(New(store.New(conn), reg, conn))
	t.Cleanup(func() {
		srv.Close()
		db.Close()
	})
	return srv, db
}

func send(method, url, body string) (int, []byte, error) {
	req, _ := http.NewRequest(method, url, strings.NewReader(body))
	req.Header.Set("X-Tenant-ID", "acme")
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	return res.StatusCode, b, err
}

// Many appends to different streams at once, each folded into a projection:
// every one answers 200 and is projected, and the log holds exactly them.
//
// "as shipped" is how main.go opens a file. "contended" is two servers on one
// file with deferred transactions and no busy_timeout, so SQLite refuses locks
// outright, as it does behind sqld.
func TestConcurrentAppendsToDifferentStreams(t *testing.T) {
	for name, setup := range map[string]struct {
		servers, conns int
		dsn            func(string) string
	}{
		"as shipped": {1, 1, dialect.SQLiteDSN},
		"contended":  {2, 4, func(p string) string { return p + "?_pragma=journal_mode(WAL)" }},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "events.db")
			var urls []string
			var db *sql.DB
			for range setup.servers {
				srv, d := serveFile(t, setup.dsn(path), setup.conns)
				urls, db = append(urls, srv.URL), d
				status, body, err := send("PUT", srv.URL+"/v1/projections",
					`{"name":"tally","columns":{"n":"integer"},"on":{"Counted":{"op":"upsert","inc":{"n":1}}}}`)
				if err != nil || status != 200 {
					t.Fatalf("projection: %d %s %v", status, body, err)
				}
			}
			const streams, perStream = 20, 5
			var wg sync.WaitGroup
			for s := range streams {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for v := range perStream {
						status, body, err := send("POST", fmt.Sprintf("%s/v1/streams/s%d", urls[s%len(urls)], s),
							fmt.Sprintf(`{"expectedVersion":%d,"events":[{"type":"Counted","actor":"t","payload":{}}]}`, v))
						var out struct{ Projected bool }
						_ = json.Unmarshal(body, &out)
						if err != nil || status != 200 || !out.Projected {
							t.Errorf("stream s%d version %d: %d %s %v", s, v, status, body, err)
							return
						}
					}
				}()
			}
			wg.Wait()

			var events, distinct, total int
			if err := db.QueryRow(`SELECT COUNT(*), COUNT(DISTINCT stream_id || '/' || version) FROM events`).Scan(&events, &distinct); err != nil {
				t.Fatal(err)
			}
			if err := db.QueryRow(`SELECT SUM(n) FROM read_tally`).Scan(&total); err != nil {
				t.Fatal(err)
			}
			if events != streams*perStream || distinct != events || total != events {
				t.Fatalf("events=%d distinct=%d projected=%d, want %d each", events, distinct, total, streams*perStream)
			}
		})
	}
}

// A write that fails is a 500 that says what it was doing, not a panic, and the
// log never carries the payload.
func TestFailedAppendLogsTheOperationNotThePayload(t *testing.T) {
	var out bytes.Buffer
	log.SetOutput(&out)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	srv, db := serveFile(t, filepath.Join(t.TempDir(), "events.db"), 1)
	if _, err := db.Exec(`DROP TABLE events`); err != nil {
		t.Fatal(err)
	}
	status, body, err := send("POST", srv.URL+"/v1/streams/order-1",
		`{"expectedVersion":0,"events":[{"type":"Placed","actor":"t","payload":{"email":"jane@example.com"}}]}`)
	if err != nil || status != 500 || !strings.Contains(string(body), "internal_server_error") {
		t.Fatalf("%d %s %v", status, body, err)
	}
	got := out.String()
	for _, want := range []string{"append failed", `tenant="acme"`, `stream="order-1"`, "no such table"} {
		if !strings.Contains(got, want) {
			t.Errorf("log lacks %q: %s", want, got)
		}
	}
	if strings.Contains(got, "jane") || strings.Contains(got, "panic") {
		t.Errorf("log: %s", got)
	}
}
