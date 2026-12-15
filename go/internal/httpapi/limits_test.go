package httpapi

import (
	"strings"
	"testing"
)

// A body over the limit is refused with 413 before it is read into memory
// (#18). The append limit is MAX_BODY_BYTES; every other body is small.
func TestBodyOverTheLimitIs413(t *testing.T) {
	t.Setenv("MAX_BODY_BYTES", "2048")
	srv := newTestServer(t)
	pad := strings.Repeat("x", 4096)

	status, out := raw(t, "POST", srv.URL+"/v1/streams/s1",
		`{"expectedVersion":0,"events":[{"type":"NoteAdded","actor":"t","payload":{"text":"`+pad+`"}}]}`)
	if status != 413 || !strings.Contains(out, `"error":"body_too_large"`) || !strings.Contains(out, `"limit":2048`) {
		t.Fatalf("large append: %d %s", status, out)
	}
	if status, out := raw(t, "GET", srv.URL+"/v1/streams/s1/version", ""); status != 200 || !strings.Contains(out, `"version":0`) {
		t.Fatalf("the refused append wrote something: %d %s", status, out)
	}
	if status, out := raw(t, "POST", srv.URL+"/v1/streams/s1",
		`{"expectedVersion":0,"events":[{"type":"NoteAdded","actor":"t","payload":{"text":"ok"}}]}`); status != 200 {
		t.Fatalf("an append under the limit: %d %s", status, out)
	}

	// 1 MiB for everything that is not an append
	huge := strings.Repeat("y", 1<<20+1)
	for what, call := range map[string][2]string{
		"query":      {"POST", "/v1/query/notes"},
		"projection": {"PUT", "/v1/projections"},
		"policy":     {"PUT", "/v1/policies"},
		"rebuild":    {"POST", "/admin/rebuild"},
	} {
		status, out := raw(t, call[0], srv.URL+call[1], `{"name":"notes","pad":"`+huge+`"}`)
		if status != 413 || !strings.Contains(out, `"error":"body_too_large"`) {
			t.Errorf("large %s body: %d %.120s", what, status, out)
		}
	}
}
