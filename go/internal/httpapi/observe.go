package httpapi

import (
	"context"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/dotlabshq/foldbase/internal/obs"
)

// reqInfo is what the lines a request causes say about it.
type reqInfo struct {
	id         string // X-Request-Id: the caller's, or minted here
	traceID    string // from a W3C traceparent, when the caller sent one
	parentSpan string // the caller's span; foldbase starts none of its own
	tenant     string // set once the trust boundary has resolved it
}

type reqInfoKey struct{}

func infoOf(r *http.Request) *reqInfo {
	if i, ok := r.Context().Value(reqInfoKey{}).(*reqInfo); ok {
		return i
	}
	return &reqInfo{}
}

// attrs are the request's identifying attributes, for any log line it causes.
func (i *reqInfo) attrs() []any {
	out := []any{}
	if i.id != "" {
		out = append(out, "request_id", i.id)
	}
	if i.traceID != "" {
		out = append(out, "trace_id", i.traceID, "parent_span_id", i.parentSpan)
	}
	return out
}

// The id another service minted is kept only if it looks like one: the same
// rule the baseworks services apply to X-Request-Id.
var requestIDRe = regexp.MustCompile(`^[A-Za-z0-9._-]{8,128}$`)

func requestID(header string) string {
	if requestIDRe.MatchString(header) {
		return header
	}
	if id, err := uuid.NewV7(); err == nil {
		return id.String()
	}
	return uuid.NewString()
}

// W3C Trace Context: version-traceid-parentid-flags. A later version may add
// fields after the flags; the first four keep their meaning. All-zero ids and
// version ff are invalid.
var traceparentRe = regexp.MustCompile(`^([0-9a-f]{2})-([0-9a-f]{32})-([0-9a-f]{16})-[0-9a-f]{2}(-.*)?$`)

func traceparent(header string) (traceID, parentSpan string) {
	m := traceparentRe.FindStringSubmatch(strings.TrimSpace(header))
	if m == nil || m[1] == "ff" || (m[1] == "00" && m[4] != "") ||
		m[2] == strings.Repeat("0", 32) || m[3] == strings.Repeat("0", 16) {
		return "", ""
	}
	return m[2], m[3]
}

// respWriter remembers what was answered. It keeps Flush (event streams) and
// Unwrap (http.ResponseController reaches the connection's deadlines).
type respWriter struct {
	http.ResponseWriter
	status  int
	bytes   int64
	errType string
}

func (w *respWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *respWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(b)
	w.bytes += int64(n)
	return n, err
}

func (w *respWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *respWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// knownMethods are the methods OpenTelemetry names; anything else is _OTHER,
// so a caller cannot mint metric series or log values by inventing methods.
var knownMethods = map[string]bool{"GET": true, "HEAD": true, "POST": true, "PUT": true, "DELETE": true,
	"PATCH": true, "OPTIONS": true, "CONNECT": true, "TRACE": true}

func methodOf(r *http.Request) string {
	if knownMethods[r.Method] {
		return r.Method
	}
	return "_OTHER"
}

// under is the server's own writer: http.MaxBytesReader asks it to close the
// connection after a body that was too large, which it cannot ask a wrapper.
func under(w http.ResponseWriter) http.ResponseWriter {
	if rw, ok := w.(*respWriter); ok {
		return rw.ResponseWriter
	}
	return w
}

var errorCodeRe = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// noteError records an error answer's machine-readable code for the request
// line. A free-text message is not a code and is left out.
func noteError(w http.ResponseWriter, status int, v any) {
	rw, ok := w.(*respWriter)
	if !ok || status < 400 {
		return
	}
	if m, ok := v.(map[string]any); ok {
		if code, ok := m["error"].(string); ok && errorCodeRe.MatchString(code) {
			rw.errType = code
		}
	}
}

// observe names every request (X-Request-Id), measures it, and at debug
// writes one line for it. Attribute names are OpenTelemetry's HTTP semantic
// conventions. The line holds the route's pattern, never the path, the query
// string, a header or a body. /healthz and /metrics are neither logged nor
// measured; an event stream is logged when it ends and not measured.
func observe(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		info := &reqInfo{id: requestID(r.Header.Get("X-Request-Id"))}
		info.traceID, info.parentSpan = traceparent(r.Header.Get("traceparent"))
		w.Header().Set("X-Request-Id", info.id)

		rw := &respWriter{ResponseWriter: w}
		r = r.WithContext(context.WithValue(r.Context(), reqInfoKey{}, info))
		start := time.Now()
		next.ServeHTTP(rw, r) // the mux sets r.Pattern
		elapsed := time.Since(start)

		// A request no route matched has no http.route; the metric needs a
		// value, and the path itself would be unbounded.
		route, method := "unmatched", methodOf(r)
		if _, path, ok := strings.Cut(r.Pattern, " "); ok {
			route = path
		}
		if route == "/healthz" || route == "/metrics" {
			return
		}
		if rw.status == 0 {
			rw.status = http.StatusOK
		}
		if route != "/v1/subscribe" {
			obs.HTTPDuration.Observe(elapsed.Seconds(), method, route, strconv.Itoa(rw.status))
		}
		if !slog.Default().Enabled(r.Context(), slog.LevelDebug) {
			return
		}
		attrs := append(info.attrs(),
			"http.request.method", method,
			"http.route", route,
			"http.response.status_code", rw.status,
			"http.response.body.size", rw.bytes,
			"duration_ms", float64(elapsed.Microseconds())/1000,
		)
		if info.tenant != "" {
			attrs = append(attrs, "tenant", info.tenant)
		}
		if rw.status >= 400 {
			errType := rw.errType
			if errType == "" {
				errType = strconv.Itoa(rw.status)
			}
			attrs = append(attrs, "error.type", errType)
		}
		slog.Debug("request", attrs...)
	})
}

// metrics answers GET /metrics in the Prometheus text format. It is open,
// like /healthz: it holds counts and durations by route, no tenant and no
// data. Keep foldbase off any public route, as its deployment model says.
func (a *App) metrics(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	obs.WriteMetrics(w)
}
