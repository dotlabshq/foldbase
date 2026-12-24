package httpapi

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"
)

const logReadSecret = "log-read-test-secret-32-chars-min!"

func hs256(claims map[string]any) string {
	claims["iat"] = time.Now().Unix()
	claims["exp"] = time.Now().Unix() + 3600
	b64 := func(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }
	h := b64([]byte(`{"alg":"HS256","typ":"JWT"}`))
	pj, _ := json.Marshal(claims)
	p := b64(pj)
	mac := hmac.New(sha256.New, []byte(logReadSecret))
	mac.Write([]byte(h + "." + p))
	return h + "." + p + "." + b64(mac.Sum(nil))
}

// logRoutes are the routes that answer raw events (or a stream's head), not
// a policy-filtered query.
var logRoutes = []struct{ name, path string }{
	{"read all", "/v1/events"},
	{"read stream", "/v1/streams/acct-1"},
	{"by correlation", "/v1/events/by-correlation/corr-1"},
	{"stream version", "/v1/streams/acct-1/version"},
}

// seedLog appends one event to acct-1 in tenant acme, in none mode.
func seedLog(t *testing.T, url string) {
	t.Helper()
	res := do(t, "POST", url+"/v1/streams/acct-1", map[string]any{
		"expectedVersion": 0,
		"events": []map[string]any{{
			"type": "Opened", "actor": "t", "payload": map[string]any{"secret_note": "x"},
			"correlationId": "corr-1",
		}},
	})
	defer res.Body.Close()
	if res.StatusCode != 200 {
		b, _ := io.ReadAll(res.Body)
		t.Fatalf("seed append: %d %s", res.StatusCode, b)
	}
}

func get(t *testing.T, url string, headers map[string]string) int {
	t.Helper()
	res := doAs(t, "GET", url, headers, nil)
	io.Copy(io.Discard, res.Body)
	res.Body.Close()
	return res.StatusCode
}

// A user token may query projections (under policies) but may not read the
// raw log: the log is for service tokens, as subscribe and append are.
func TestLogReadsNeedAServiceTokenInUserJWTMode(t *testing.T) {
	srv := newTestServer(t)
	seedLog(t, srv.URL)

	t.Setenv("FOLDBASE_AUTH", "user-jwt")
	t.Setenv("FOLDBASE_JWT_SECRET", logReadSecret)
	user := map[string]string{"Authorization": "Bearer " + hs256(map[string]any{"sub": "u1", "org_id": "acme", "role": "member"})}
	service := map[string]string{
		"Authorization": "Bearer " + hs256(map[string]any{"sub": "svc", "type": "service"}),
		"X-Tenant-ID":   "acme",
	}
	for _, rt := range logRoutes {
		t.Run(rt.name, func(t *testing.T) {
			if got := get(t, srv.URL+rt.path, user); got != http.StatusForbidden {
				t.Errorf("user token: got %d, want 403", got)
			}
			if got := get(t, srv.URL+rt.path, service); got != http.StatusOK {
				t.Errorf("service token: got %d, want 200", got)
			}
		})
	}
}

func TestLogReadsInServiceJWTMode(t *testing.T) {
	srv := newTestServer(t)
	seedLog(t, srv.URL)

	t.Setenv("FOLDBASE_AUTH", "service-jwt")
	t.Setenv("FOLDBASE_JWT_SECRET", logReadSecret)
	user := map[string]string{"Authorization": "Bearer " + hs256(map[string]any{"sub": "u1", "org_id": "acme"})}
	service := map[string]string{
		"Authorization": "Bearer " + hs256(map[string]any{"sub": "svc", "type": "service"}),
		"X-Tenant-ID":   "acme",
	}
	for _, rt := range logRoutes {
		t.Run(rt.name, func(t *testing.T) {
			if got := get(t, srv.URL+rt.path, user); got != http.StatusUnauthorized {
				t.Errorf("user token: got %d, want 401", got)
			}
			if got := get(t, srv.URL+rt.path, service); got != http.StatusOK {
				t.Errorf("service token: got %d, want 200", got)
			}
		})
	}
}

func TestLogReadsInNoneMode(t *testing.T) {
	srv := newTestServer(t)
	seedLog(t, srv.URL)
	for _, rt := range logRoutes {
		t.Run(rt.name, func(t *testing.T) {
			if got := get(t, srv.URL+rt.path, map[string]string{"X-Tenant-ID": "acme"}); got != http.StatusOK {
				t.Errorf("none mode: got %d, want 200", got)
			}
		})
	}
}
