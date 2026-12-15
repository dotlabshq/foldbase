package httpapi

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// syncBuf is a log sink the server's goroutines and the test can share.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) lines(t *testing.T) []map[string]any {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(s.b.String()), "\n") {
		if l == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("not a JSON log line: %q", l)
		}
		out = append(out, m)
	}
	return out
}

// captureLogs routes the process's log lines to a buffer at the given level.
func captureLogs(t *testing.T, level slog.Level) *syncBuf {
	t.Helper()
	buf := &syncBuf{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: level})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return buf
}

func sendH(t *testing.T, method, url, body string, headers map[string]string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(method, url, strings.NewReader(body))
	req.Header.Set("X-Tenant-ID", "acme")
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, res.Body) //nolint:errcheck
	res.Body.Close()
	return res
}

// Every answer names its request: the caller's X-Request-Id when it looks
// like one (the baseworks pattern), a fresh id otherwise (#19).
func TestRequestIDIsKeptOrMinted(t *testing.T) {
	srv := newTestServer(t)
	res := sendH(t, "GET", srv.URL+"/v1/streams/s1/version", "", map[string]string{"X-Request-Id": "req-abcdef12"})
	if got := res.Header.Get("X-Request-Id"); got != "req-abcdef12" {
		t.Errorf("a valid id was not kept: %q", got)
	}
	for _, bad := range []string{"", "short", "has space in it", strings.Repeat("x", 200)} {
		res := sendH(t, "GET", srv.URL+"/v1/streams/s1/version", "", map[string]string{"X-Request-Id": bad})
		got := res.Header.Get("X-Request-Id")
		if got == bad || !regexp.MustCompile(`^[A-Za-z0-9._-]{8,128}$`).MatchString(got) {
			t.Errorf("X-Request-Id %q answered with %q", bad, got)
		}
	}
	if got := sendH(t, "GET", srv.URL+"/healthz", "", nil).Header.Get("X-Request-Id"); got == "" {
		t.Error("healthz has no request id")
	}
}

// At debug every request is one line, named with OpenTelemetry's attribute
// names, and holds nothing a payload, a path or a token could leak.
func TestRequestLineAtDebug(t *testing.T) {
	logs := captureLogs(t, slog.LevelDebug)
	srv := newTestServer(t)
	const trace = "4bf92f3577b34da6a3ce929d0e0e4736"
	sendH(t, "POST", srv.URL+"/v1/streams/secret-stream-xyz?peek=querysecret",
		`{"expectedVersion":0,"events":[{"type":"NoteAdded","actor":"t","payload":{"text":"payload-secret"}}]}`,
		map[string]string{"X-Request-Id": "req-12345678", "traceparent": "00-" + trace + "-00f067aa0ba902b7-01", "Authorization": "Bearer token-secret"})
	sendH(t, "POST", srv.URL+"/v1/streams/secret-stream-xyz", `{"expectedVersion":7,"events":[{"type":"NoteAdded","actor":"t","payload":{}}]}`, nil)
	sendH(t, "GET", srv.URL+"/healthz", "", nil)
	sendH(t, "GET", srv.URL+"/metrics", "", nil)

	var reqs []map[string]any
	for _, l := range logs.lines(t) {
		if l["msg"] == "request" {
			reqs = append(reqs, l)
		}
	}
	if len(reqs) != 2 {
		t.Fatalf("request lines: %d, want 2 (healthz and metrics are not logged): %v", len(reqs), reqs)
	}
	first := reqs[0]
	for k, want := range map[string]any{
		"level": "DEBUG", "request_id": "req-12345678", "trace_id": trace, "parent_span_id": "00f067aa0ba902b7",
		"http.request.method": "POST", "http.route": "/v1/streams/{streamId}", "http.response.status_code": float64(200), "tenant": "acme",
	} {
		if first[k] != want {
			t.Errorf("%s = %v, want %v", k, first[k], want)
		}
	}
	if _, ok := first["duration_ms"].(float64); !ok {
		t.Errorf("no duration_ms: %v", first)
	}
	if reqs[1]["http.response.status_code"] != float64(409) || reqs[1]["error.type"] != "concurrency_conflict" {
		t.Errorf("the conflict line: %v", reqs[1])
	}
	if _, has := reqs[1]["trace_id"]; has {
		t.Errorf("a trace id without a traceparent: %v", reqs[1])
	}
	logs.mu.Lock()
	all := logs.b.String()
	logs.mu.Unlock()
	for _, secret := range []string{"secret-stream-xyz", "querysecret", "payload-secret", "token-secret"} {
		if strings.Contains(all, secret) {
			t.Errorf("the log holds %q", secret)
		}
	}
}

// At info (the default) requests are not logged; a 5xx is, with its request.
func TestNoRequestLineAtInfo(t *testing.T) {
	logs := captureLogs(t, slog.LevelInfo)
	srv := newTestServer(t)
	sendH(t, "GET", srv.URL+"/v1/streams/s1/version", "", nil)
	for _, l := range logs.lines(t) {
		if l["msg"] == "request" {
			t.Fatalf("a request line at info: %v", l)
		}
	}
}

var metricLine = regexp.MustCompile(`^([a-z_]+)(\{.*\})? ([0-9.e+-]+)$`) // a route label holds braces

// metrics reads /metrics into name{labels} → value.
func metrics(t *testing.T, url string) (map[string]float64, string) {
	t.Helper()
	status, body := raw(t, "GET", url+"/metrics", "")
	if status != 200 {
		t.Fatalf("/metrics: %d %s", status, body)
	}
	out := map[string]float64{}
	for _, l := range strings.Split(body, "\n") {
		if m := metricLine.FindStringSubmatch(l); m != nil {
			v, _ := strconv.ParseFloat(m[3], 64)
			out[m[1]+m[2]] = v
		}
	}
	return out, body
}

// /metrics counts what the server did, in Prometheus text, with no tenant.
func TestMetricsCountWhatHappened(t *testing.T) {
	srv := newTestServer(t)
	rawOK(t, "PUT", srv.URL+"/v1/projections", `{"name":"mx","columns":{"n":"integer"},"on":{"Counted":{"op":"upsert","inc":{"n":"$.by"}}}}`)
	before, _ := metrics(t, srv.URL)

	rawOK(t, "POST", srv.URL+"/v1/streams/mx1", `{"expectedVersion":0,"events":[
		{"id":"01920000-0000-7000-8000-0000000000a1","type":"Counted","actor":"t","payload":{"by":1}},
		{"id":"01920000-0000-7000-8000-0000000000a2","type":"Counted","actor":"t","payload":{}}]}`) // the second cannot be folded
	rawOK(t, "POST", srv.URL+"/v1/streams/mx1", `{"expectedVersion":0,"events":[
		{"id":"01920000-0000-7000-8000-0000000000a1","type":"Counted","actor":"t","payload":{"by":1}},
		{"id":"01920000-0000-7000-8000-0000000000a2","type":"Counted","actor":"t","payload":{}}]}`) // a replay
	raw(t, "POST", srv.URL+"/v1/streams/mx1", `{"expectedVersion":0,"events":[{"type":"Counted","actor":"t","payload":{"by":1}}]}`)                                             // 409 concurrency
	raw(t, "POST", srv.URL+"/v1/streams/mx2", `{"expectedVersion":0,"events":[{"id":"01920000-0000-7000-8000-0000000000a1","type":"Counted","actor":"t","payload":{"by":1}}]}`) // 409 duplicate
	rawOK(t, "POST", srv.URL+"/admin/rebuild", `{}`)

	after, body := metrics(t, srv.URL)
	for name, want := range map[string]float64{
		`foldbase_events_appended_total`:                      2,
		`foldbase_append_replays_total`:                       1,
		`foldbase_append_conflicts_total{kind="concurrency"}`: 1,
		`foldbase_append_conflicts_total{kind="duplicate"}`:   1,
		`foldbase_fold_skipped_events_total`:                  2, // once live, once in the rebuild
		`foldbase_rebuilds_total`:                             1,
		`http_server_request_duration_seconds_count{http_request_method="POST",http_route="/v1/streams/{streamId}",http_response_status_code="200"}`: 2,
		`http_server_request_duration_seconds_count{http_request_method="POST",http_route="/v1/streams/{streamId}",http_response_status_code="409"}`: 2,
	} {
		if got := after[name] - before[name]; got != want {
			t.Errorf("%s grew by %v, want %v", name, got, want)
		}
	}
	if _, ok := after[`foldbase_sse_subscribers`]; !ok {
		t.Error("no foldbase_sse_subscribers gauge")
	}
	for _, leak := range []string{"acme", "mx1", "tenant="} {
		if strings.Contains(body, leak) {
			t.Errorf("/metrics holds %q", leak)
		}
	}
	if !strings.Contains(body, "# TYPE http_server_request_duration_seconds histogram") || !strings.Contains(body, `le="+Inf"`) {
		t.Error("the duration histogram is not in Prometheus form")
	}
}

func TestTraceparent(t *testing.T) {
	const tid, sid = "4bf92f3577b34da6a3ce929d0e0e4736", "00f067aa0ba902b7"
	for header, ok := range map[string]bool{
		"00-" + tid + "-" + sid + "-01":                     true,
		" 00-" + tid + "-" + sid + "-00 ":                   true,
		"01-" + tid + "-" + sid + "-01-extra":               true, // a later version may add fields
		"00-" + tid + "-" + sid + "-01-extra":               false,
		"ff-" + tid + "-" + sid + "-01":                     false,
		"00-" + strings.Repeat("0", 32) + "-" + sid + "-01": false,
		"00-" + tid + "-" + strings.Repeat("0", 16) + "-01": false,
		"00-" + strings.ToUpper(tid) + "-" + sid + "-01":    false,
		"": false, "garbage": false,
	} {
		gotT, gotS := traceparent(header)
		if ok != (gotT == tid && gotS == sid) || (!ok && gotT != "") {
			t.Errorf("traceparent(%q) = %q, %q; valid %v", header, gotT, gotS, ok)
		}
	}
}

// A failure is logged at error with the request that hit it, so the line can
// be found from the X-Request-Id the caller was answered with.
func TestErrorLineNamesItsRequest(t *testing.T) {
	logs := captureLogs(t, slog.LevelError)
	srv, db := serveFile(t, t.TempDir()+"/events.db", 1)
	if _, err := db.Exec(`DROP TABLE events`); err != nil {
		t.Fatal(err)
	}
	res := sendH(t, "POST", srv.URL+"/v1/streams/order-1", `{"expectedVersion":0,"events":[{"type":"Placed","actor":"t","payload":{}}]}`,
		map[string]string{"X-Request-Id": "req-failing-1"})
	if res.StatusCode != 500 {
		t.Fatalf("status %d", res.StatusCode)
	}
	lines := logs.lines(t)
	if len(lines) != 1 || lines[0]["level"] != "ERROR" || lines[0]["request_id"] != "req-failing-1" ||
		!strings.Contains(lines[0]["msg"].(string), "append failed") {
		t.Errorf("lines at error level: %v", lines)
	}
}

// A method nobody defined is one series, not one per spelling.
func TestUnknownMethodIsOther(t *testing.T) {
	srv := newTestServer(t)
	for _, m := range []string{"BREW", "WHATEVER"} {
		sendH(t, m, srv.URL+"/v1/nothing-here", "", nil)
	}
	_, body := metrics(t, srv.URL)
	if strings.Contains(body, "BREW") || strings.Contains(body, "WHATEVER") || strings.Contains(body, "nothing-here") ||
		!strings.Contains(body, `http_request_method="_OTHER",http_route="unmatched"`) {
		t.Errorf("unknown methods or paths reached the metrics:\n%s", body)
	}
}
