package auth

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const issuer = "https://auth.realm.test"

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// jwksServer is a stand-in for auth-service's /.well-known/jwks.json.
type jwksServer struct {
	*httptest.Server
	mu    sync.Mutex
	keys  map[string]*ecdsa.PrivateKey
	down  atomic.Bool
	hits  atomic.Int32
	extra []map[string]any // non-EC or odd entries served beside the keys
}

func newJWKSServer(t *testing.T) *jwksServer {
	t.Helper()
	s := &jwksServer{keys: map[string]*ecdsa.PrivateKey{}}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.hits.Add(1)
		if s.down.Load() {
			http.Error(w, "auth down", http.StatusServiceUnavailable)
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		keys := []map[string]any{}
		for kid, k := range s.keys {
			b, _ := k.PublicKey.Bytes() // 0x04 || x || y
			keys = append(keys, map[string]any{
				"kty": "EC", "crv": "P-256", "kid": kid, "alg": "ES256", "use": "sig",
				"x": b64(b[1:33]), "y": b64(b[33:65]),
			})
		}
		keys = append(keys, s.extra...)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": keys})
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *jwksServer) addKey(t *testing.T, kid string) *ecdsa.PrivateKey {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.keys[kid] = k
	s.mu.Unlock()
	return k
}

func (s *jwksServer) uri() string { return s.URL + "/.well-known/jwks.json" }

// signES256 makes a compact ES256 JWS like auth-service does.
func signES256(t *testing.T, key *ecdsa.PrivateKey, kid string, claims map[string]any) string {
	t.Helper()
	hdr := map[string]any{"alg": "ES256", "typ": "JWT"}
	if kid != "" {
		hdr["kid"] = kid
	}
	hj, _ := json.Marshal(hdr)
	pj, _ := json.Marshal(claims)
	signing := b64(hj) + "." + b64(pj)
	sum := sha256.Sum256([]byte(signing))
	r, s, err := ecdsa.Sign(rand.Reader, key, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return signing + "." + b64(sig)
}

// signHS256With signs with arbitrary key bytes and a chosen header.
func signHS256With(key []byte, header string, claims map[string]any) string {
	pj, _ := json.Marshal(claims)
	signing := b64([]byte(header)) + "." + b64(pj)
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(signing))
	return signing + "." + b64(mac.Sum(nil))
}

func serviceClaims(over map[string]any) map[string]any {
	c := map[string]any{
		"sub": "billing", "type": "service", "iss": issuer, "aud": "foldbase",
		"iat": time.Now().Unix(), "exp": time.Now().Add(5 * time.Minute).Unix(),
	}
	for k, v := range over {
		if v == nil {
			delete(c, k)
		} else {
			c[k] = v
		}
	}
	return c
}

// jwksEnv sets service-jwt with a JWKS (and optionally the HS256 secret).
func jwksEnv(t *testing.T, srv *jwksServer, withSecret bool) {
	t.Helper()
	t.Setenv("FOLDBASE_AUTH", "service-jwt")
	t.Setenv("FOLDBASE_JWKS_URI", srv.uri())
	t.Setenv("FOLDBASE_JWT_ISSUER", issuer)
	t.Setenv("FOLDBASE_JWT_AUDIENCE", "")
	t.Setenv("FOLDBASE_REQUIRE_JWKS", "")
	if withSecret {
		t.Setenv("FOLDBASE_JWT_SECRET", secretVal)
	} else {
		t.Setenv("FOLDBASE_JWT_SECRET", "")
	}
	// A fresh cache per test server, with short intervals so tests run fast.
	s := keySet(srv.uri())
	s.MinRefetch = 200 * time.Millisecond
	s.MinRetry = 50 * time.Millisecond
}

func resolveWith(token string) (*Resolved, *Error) {
	r := httptest.NewRequest("GET", "/v1/events", nil)
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("X-Tenant-ID", "acme")
	return Resolve(r)
}

func mustAccept(t *testing.T, token, what string) *Resolved {
	t.Helper()
	res, err := resolveWith(token)
	if err != nil {
		t.Fatalf("%s: expected accept, got %d %s", what, err.Status, err.Message)
	}
	return res
}

func mustReject(t *testing.T, token, what string) {
	t.Helper()
	res, err := resolveWith(token)
	if err == nil {
		t.Fatalf("%s: expected 401, got accepted %+v", what, res)
	}
	if err.Status != 401 {
		t.Fatalf("%s: expected 401, got %d %s", what, err.Status, err.Message)
	}
}

func TestJWKSAcceptsES256(t *testing.T) {
	srv := newJWKSServer(t)
	k := srv.addKey(t, "k1")
	jwksEnv(t, srv, false)

	res := mustAccept(t, signES256(t, k, "k1", serviceClaims(nil)), "ES256 service token")
	if res.Tenant != "acme" || !res.CanWrite || !res.CanControl || res.Subject != "billing" {
		t.Fatalf("service capabilities wrong: %+v", res)
	}
	// aud as an array containing foldbase
	mustAccept(t, signES256(t, k, "k1", serviceClaims(map[string]any{"aud": []string{"other", "foldbase"}})), "aud array")
	// org_id still pins the tenant
	_, err := resolveWith(signES256(t, k, "k1", serviceClaims(map[string]any{"org_id": "globex"})))
	if err == nil || err.Status != 403 {
		t.Fatalf("org_id pin must still apply to JWKS tokens, got %v", err)
	}
}

func TestJWKSUserTokenClaims(t *testing.T) {
	srv := newJWKSServer(t)
	k := srv.addKey(t, "k1")
	jwksEnv(t, srv, false)
	t.Setenv("FOLDBASE_AUTH", "user-jwt")
	tok := signES256(t, k, "k1", serviceClaims(map[string]any{
		"type": "user", "sub": "u1", "org_id": "acme", "role": "member", "email": "u1@acme.test",
	}))
	r := httptest.NewRequest("GET", "/v1/events", nil)
	r.Header.Set("Authorization", "Bearer "+tok)
	r.Header.Set("X-Tenant-ID", "spoofed")
	res, err := Resolve(r)
	if err != nil {
		t.Fatal(err)
	}
	if res.Tenant != "acme" || res.Ctx.UID != "u1" || res.Ctx.Role != "member" || res.Ctx.Email != "u1@acme.test" || res.CanWrite || res.CanControl {
		t.Fatalf("user token resolution wrong: %+v", res)
	}
}

func TestJWKSRejectsWrongAudience(t *testing.T) {
	srv := newJWKSServer(t)
	k := srv.addKey(t, "k1")
	jwksEnv(t, srv, false)
	mustReject(t, signES256(t, k, "k1", serviceClaims(map[string]any{"aud": "integrations-vault"})), "wrong aud")
	mustReject(t, signES256(t, k, "k1", serviceClaims(map[string]any{"aud": []string{"realm", "vault"}})), "aud array without foldbase")
	mustReject(t, signES256(t, k, "k1", serviceClaims(map[string]any{"aud": nil})), "no aud")

	// A configured audience replaces the default.
	t.Setenv("FOLDBASE_JWT_AUDIENCE", "foldbase-eu")
	mustReject(t, signES256(t, k, "k1", serviceClaims(nil)), "default aud when another is configured")
	mustAccept(t, signES256(t, k, "k1", serviceClaims(map[string]any{"aud": "foldbase-eu"})), "configured aud")
}

func TestJWKSRejectsWrongIssuer(t *testing.T) {
	srv := newJWKSServer(t)
	k := srv.addKey(t, "k1")
	jwksEnv(t, srv, false)
	mustReject(t, signES256(t, k, "k1", serviceClaims(map[string]any{"iss": "https://evil.test"})), "wrong iss")
	mustReject(t, signES256(t, k, "k1", serviceClaims(map[string]any{"iss": nil})), "no iss")
}

func TestJWKSRejectsExpiredAndNotYetValid(t *testing.T) {
	srv := newJWKSServer(t)
	k := srv.addKey(t, "k1")
	jwksEnv(t, srv, false)
	mustReject(t, signES256(t, k, "k1", serviceClaims(map[string]any{"exp": time.Now().Add(-2 * time.Minute).Unix()})), "expired")
	mustReject(t, signES256(t, k, "k1", serviceClaims(map[string]any{"exp": nil})), "no exp")
	mustReject(t, signES256(t, k, "k1", serviceClaims(map[string]any{"nbf": time.Now().Add(5 * time.Minute).Unix()})), "nbf in the future")
	// within the clock-skew leeway
	mustAccept(t, signES256(t, k, "k1", serviceClaims(map[string]any{"exp": time.Now().Add(-5 * time.Second).Unix()})), "exp inside leeway")
}

func TestJWKSRejectsBadSignatures(t *testing.T) {
	srv := newJWKSServer(t)
	k := srv.addKey(t, "k1")
	jwksEnv(t, srv, false)

	other, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	mustReject(t, signES256(t, other, "k1", serviceClaims(nil)), "signed by a key not in the JWKS")

	good := signES256(t, k, "k1", serviceClaims(nil))
	// tamper the payload: sub → admin
	p := serviceClaims(map[string]any{"sub": "admin"})
	pj, _ := json.Marshal(p)
	parts := splitToken(good)
	mustReject(t, parts[0]+"."+b64(pj)+"."+parts[2], "tampered payload")

	// alg none
	none := b64([]byte(`{"alg":"none","typ":"JWT","kid":"k1"}`)) + "." + parts[1] + "."
	mustReject(t, none, "alg none")
	// alg spelled differently, an alg that does not match the key
	for _, alg := range []string{"es256", "ES384", "RS256", "EdDSA", "PS256"} {
		h := b64([]byte(`{"alg":"` + alg + `","kid":"k1"}`))
		mustReject(t, h+"."+parts[1]+"."+parts[2], "alg "+alg)
	}
}

func splitToken(tok string) [3]string {
	var out [3]string
	i := 0
	start := 0
	for j := 0; j < len(tok); j++ {
		if tok[j] == '.' {
			out[i] = tok[start:j]
			i++
			start = j + 1
		}
	}
	out[i] = tok[start:]
	return out
}

// HS256 signed with the public key's bytes must never verify, whatever form
// the attacker guesses for the "secret": with or without a realm secret set.
func TestJWKSAlgConfusion(t *testing.T) {
	for _, withSecret := range []bool{false, true} {
		srv := newJWKSServer(t)
		k := srv.addKey(t, "k1")
		jwksEnv(t, srv, withSecret)
		// make sure the JWKS is cached, so the key is "known"
		mustAccept(t, signES256(t, k, "k1", serviceClaims(nil)), "warm-up")

		pub, _ := k.PublicKey.Bytes()
		jwkJSON, _ := json.Marshal(map[string]any{"kty": "EC", "crv": "P-256", "x": b64(pub[1:33]), "y": b64(pub[33:65])})
		for name, keyBytes := range map[string][]byte{
			"uncompressed point": pub,
			"x||y":               pub[1:],
			"JWK JSON":           jwkJSON,
			"x (b64)":            []byte(b64(pub[1:33])),
		} {
			for _, hdr := range []string{`{"alg":"HS256","typ":"JWT","kid":"k1"}`, `{"alg":"HS256","typ":"JWT"}`} {
				tok := signHS256With(keyBytes, hdr, serviceClaims(nil))
				mustReject(t, tok, "HS256 with public key as secret ("+name+")")
			}
		}
	}
}

func TestJWKSUnknownKidRefetches(t *testing.T) {
	srv := newJWKSServer(t)
	k1 := srv.addKey(t, "k1")
	jwksEnv(t, srv, false)

	mustAccept(t, signES256(t, k1, "k1", serviceClaims(nil)), "k1")
	if n := srv.hits.Load(); n != 1 {
		t.Fatalf("expected 1 JWKS fetch, got %d", n)
	}
	mustAccept(t, signES256(t, k1, "k1", serviceClaims(nil)), "k1 again")
	if n := srv.hits.Load(); n != 1 {
		t.Fatalf("cached key must not refetch, got %d fetches", n)
	}

	// auth rotates: k2 appears. The first k2 token right after a fetch is
	// inside the minimum interval → refused without hitting auth.
	k2 := srv.addKey(t, "k2")
	tok2 := signES256(t, k2, "k2", serviceClaims(nil))
	mustReject(t, tok2, "unknown kid inside the minimum refetch interval")
	if n := srv.hits.Load(); n != 1 {
		t.Fatalf("refetch must wait for the minimum interval, got %d fetches", n)
	}
	// After the interval, an unknown kid triggers exactly one refetch.
	time.Sleep(250 * time.Millisecond)
	mustAccept(t, tok2, "k2 after refetch")
	if n := srv.hits.Load(); n != 2 {
		t.Fatalf("expected one refetch, got %d fetches", n)
	}
	// A burst of made-up kids does not hammer auth.
	for i := 0; i < 20; i++ {
		mustReject(t, signES256(t, k2, "made-up", serviceClaims(nil)), "made-up kid")
	}
	if n := srv.hits.Load(); n != 2 {
		t.Fatalf("made-up kids inside the interval must not refetch, got %d fetches", n)
	}
}

func TestJWKSEndpointDownAfterFirstFetch(t *testing.T) {
	srv := newJWKSServer(t)
	k := srv.addKey(t, "k1")
	jwksEnv(t, srv, false)
	keySet(srv.uri()).MaxAge = 50 * time.Millisecond // also exercise the stale-refresh path

	mustAccept(t, signES256(t, k, "k1", serviceClaims(nil)), "first fetch")
	srv.down.Store(true)
	time.Sleep(300 * time.Millisecond) // past MinRefetch and MaxAge

	// The cached key keeps serving while auth answers 503 …
	for i := 0; i < 3; i++ {
		mustAccept(t, signES256(t, k, "k1", serviceClaims(nil)), "cached key while auth is down")
		time.Sleep(60 * time.Millisecond)
	}
	// … an unknown kid is refused (no key to check it with) …
	other := srv.addKey(t, "k9")
	mustReject(t, signES256(t, other, "k9", serviceClaims(nil)), "unknown kid while auth is down")
	// … and the cache survives auth disappearing entirely.
	srv.Close()
	time.Sleep(250 * time.Millisecond)
	mustAccept(t, signES256(t, k, "k1", serviceClaims(nil)), "cached key after auth is gone")
	if srv.hits.Load() < 2 {
		t.Fatalf("expected refresh attempts against the down endpoint, got %d", srv.hits.Load())
	}
}

func TestJWKSUnreachableAtBootThenRecovers(t *testing.T) {
	srv := newJWKSServer(t)
	k := srv.addKey(t, "k1")
	jwksEnv(t, srv, false)
	srv.down.Store(true)
	mustReject(t, signES256(t, k, "k1", serviceClaims(nil)), "auth not up yet")
	srv.down.Store(false)
	time.Sleep(80 * time.Millisecond) // past MinRetry (nothing cached yet)
	mustAccept(t, signES256(t, k, "k1", serviceClaims(nil)), "auth up")
}

func TestJWKSIgnoresUnusableKeys(t *testing.T) {
	srv := newJWKSServer(t)
	k := srv.addKey(t, "k1")
	srv.extra = []map[string]any{
		{"kty": "RSA", "kid": "rsa", "n": "AQAB", "e": "AQAB"},
		{"kty": "EC", "crv": "P-256", "kid": "bad", "x": "AAAA", "y": "AAAA"},
		{"kty": "oct", "kid": "sym", "k": b64([]byte(secretVal))},
	}
	jwksEnv(t, srv, false)
	mustAccept(t, signES256(t, k, "k1", serviceClaims(nil)), "good key beside unusable ones")
	// an "oct" key in the JWKS must not become an HMAC secret
	mustReject(t, signHS256With([]byte(secretVal), `{"alg":"HS256","kid":"sym"}`, serviceClaims(nil)), "HS256 with a JWKS oct key")
}

func TestRequireJWKSRefusesHS256(t *testing.T) {
	srv := newJWKSServer(t)
	k := srv.addKey(t, "k1")
	jwksEnv(t, srv, true)
	t.Setenv("FOLDBASE_REQUIRE_JWKS", "1")
	if err := AssertConfig(); err != nil {
		t.Fatalf("require + JWKS + secret should boot: %v", err)
	}
	mustReject(t, sign(t, map[string]any{"sub": "app", "type": "service"}), "HS256 with REQUIRE_JWKS=1")
	mustAccept(t, signES256(t, k, "k1", serviceClaims(nil)), "ES256 with REQUIRE_JWKS=1")
}

func TestBothKindsAcceptedWhenNotRequired(t *testing.T) {
	srv := newJWKSServer(t)
	k := srv.addKey(t, "k1")
	jwksEnv(t, srv, true)
	for _, v := range []string{"", "0"} {
		t.Setenv("FOLDBASE_REQUIRE_JWKS", v)
		mustAccept(t, sign(t, map[string]any{"sub": "app", "type": "service"}), "HS256 (require="+v+")")
		mustAccept(t, signES256(t, k, "k1", serviceClaims(nil)), "ES256 (require="+v+")")
	}
	// HS256 tokens never needed iss/aud and still don't.
	mustAccept(t, sign(t, map[string]any{"sub": "app", "type": "service", "aud": "elsewhere"}), "HS256 ignores aud")
}

func TestES256RefusedWithoutJWKS(t *testing.T) {
	srv := newJWKSServer(t)
	k := srv.addKey(t, "k1")
	t.Setenv("FOLDBASE_AUTH", "service-jwt")
	t.Setenv("FOLDBASE_JWT_SECRET", secretVal)
	t.Setenv("FOLDBASE_JWKS_URI", "")
	t.Setenv("FOLDBASE_REQUIRE_JWKS", "")
	mustReject(t, signES256(t, k, "k1", serviceClaims(nil)), "ES256 with no JWKS configured")
	mustAccept(t, sign(t, map[string]any{"sub": "app", "type": "service"}), "HS256 standalone")
}

func TestAssertConfigJWKS(t *testing.T) {
	set := func(auth, secret, uri, iss, req string) {
		t.Setenv("FOLDBASE_AUTH", auth)
		t.Setenv("FOLDBASE_JWT_SECRET", secret)
		t.Setenv("FOLDBASE_JWKS_URI", uri)
		t.Setenv("FOLDBASE_JWT_ISSUER", iss)
		t.Setenv("FOLDBASE_REQUIRE_JWKS", req)
		t.Setenv("NODE_ENV", "")
	}
	cases := []struct {
		name                        string
		auth, secret, uri, iss, req string
		ok                          bool
	}{
		{"service-jwt with secret", "service-jwt", secretVal, "", "", "", true},
		{"service-jwt with JWKS", "service-jwt", "", "http://auth:3000/.well-known/jwks.json", issuer, "", true},
		{"user-jwt with JWKS", "user-jwt", "", "https://auth.test/.well-known/jwks.json", issuer, "1", true},
		{"both", "service-jwt", secretVal, "http://auth/.well-known/jwks.json", issuer, "0", true},
		{"neither", "service-jwt", "", "", "", "", false},
		{"require without JWKS", "service-jwt", secretVal, "", "", "1", false},
		{"require without JWKS in none mode", "none", "", "", "", "1", false},
		{"JWKS without issuer", "service-jwt", "", "http://auth/.well-known/jwks.json", "", "", false},
		{"JWKS not a URL", "service-jwt", "", "auth/.well-known/jwks.json", issuer, "", false},
		{"JWKS file scheme", "service-jwt", "", "file:///etc/jwks.json", issuer, "", false},
		{"require typo", "service-jwt", "", "http://auth/.well-known/jwks.json", issuer, "yes", false},
	}
	for _, c := range cases {
		set(c.auth, c.secret, c.uri, c.iss, c.req)
		err := AssertConfig()
		if (err == nil) != c.ok {
			t.Errorf("%s: ok=%v, err=%v", c.name, c.ok, err)
		}
	}
}

// The bare JWT_SECRET fallback stays in 0.6.x, deprecated: it satisfies the
// boot check, verifies tokens, infers service-jwt as before, and is warned
// about at boot without its value.
func TestBareJWTSecretFallbackDeprecated(t *testing.T) {
	t.Setenv("FOLDBASE_AUTH", "service-jwt")
	t.Setenv("FOLDBASE_JWT_SECRET", "")
	t.Setenv("FOLDBASE_JWKS_URI", "")
	t.Setenv("FOLDBASE_REQUIRE_JWKS", "")
	t.Setenv("JWT_SECRET", secretVal)
	if err := AssertConfig(); err != nil {
		t.Fatalf("bare JWT_SECRET must still satisfy service-jwt: %v", err)
	}
	mustAccept(t, sign(t, map[string]any{"sub": "app", "type": "service"}), "token signed with the bare JWT_SECRET")
	w := DeprecationWarning()
	if w == "" || !strings.Contains(w, "FOLDBASE_JWT_SECRET") || !strings.Contains(w, "deprecated") {
		t.Fatalf("expected a deprecation warning naming FOLDBASE_JWT_SECRET, got %q", w)
	}
	if strings.Contains(w, secretVal) || strings.Contains(TokenKinds(), secretVal) {
		t.Fatal("the warning and the boot log must never contain the secret")
	}
	if !strings.Contains(TokenKinds(), "JWT_SECRET (deprecated)") {
		t.Fatalf("boot log should name the deprecated source, got %q", TokenKinds())
	}
	t.Setenv("FOLDBASE_AUTH", "")
	if CurrentMode() != ModeServiceJWT {
		t.Fatalf("bare JWT_SECRET infers service-jwt as before, got %s", CurrentMode())
	}
	// REQUIRE_JWKS refuses HS256 whatever variable the secret came from.
	srv := newJWKSServer(t)
	jwksEnv(t, srv, false)
	t.Setenv("JWT_SECRET", secretVal)
	t.Setenv("FOLDBASE_REQUIRE_JWKS", "1")
	mustReject(t, sign(t, map[string]any{"sub": "app", "type": "service"}), "bare JWT_SECRET token with REQUIRE_JWKS=1")
}

// FOLDBASE_JWT_SECRET wins when both are set, and then there is no warning.
func TestFoldbaseJWTSecretWinsOverBare(t *testing.T) {
	t.Setenv("FOLDBASE_AUTH", "service-jwt")
	t.Setenv("FOLDBASE_JWT_SECRET", secretVal)
	t.Setenv("FOLDBASE_JWKS_URI", "")
	t.Setenv("FOLDBASE_REQUIRE_JWKS", "")
	t.Setenv("JWT_SECRET", "the-bare-one-different-32-chars-min!")
	mustAccept(t, sign(t, map[string]any{"sub": "app", "type": "service"}), "token signed with FOLDBASE_JWT_SECRET")
	bare := signHS256With([]byte("the-bare-one-different-32-chars-min!"), `{"alg":"HS256","typ":"JWT"}`, serviceClaims(nil))
	mustReject(t, bare, "token signed with the bare JWT_SECRET when FOLDBASE_JWT_SECRET is set")
	if w := DeprecationWarning(); w != "" {
		t.Fatalf("no warning when FOLDBASE_JWT_SECRET is set, got %q", w)
	}
}

func TestJWKSDefaults(t *testing.T) {
	clear := func() {
		for _, k := range []string{"FOLDBASE_JWKS_URI", "FOLDBASE_JWT_ISSUER"} {
			os.Unsetenv(k)
		}
	}
	t.Setenv("FOLDBASE_JWKS_URI", "")
	t.Setenv("FOLDBASE_JWT_ISSUER", "")
	t.Setenv("FOLDBASE_JWT_SECRET", "")
	t.Setenv("JWT_SECRET", "")
	t.Setenv("FOLDBASE_AUTH", "service-jwt")
	t.Setenv("AUTH_SERVICE_URL", "http://auth:3000/")
	t.Setenv("APP_PUBLIC_URL", "https://realm.example/")

	// Set but empty: no key set, no issuer.
	if jwksURI() != "" || jwtIssuer() != "" {
		t.Fatalf("empty values must turn the defaults off: %q %q", jwksURI(), jwtIssuer())
	}

	clear()
	if got := jwtIssuer(); got != "https://realm.example" {
		t.Fatalf("issuer default: %q", got)
	}
	if got := jwksURI(); got != "http://auth:3000/api/.well-known/jwks.json" {
		t.Fatalf("jwks default: %q", got)
	}
	if err := AssertConfig(); err != nil {
		t.Fatalf("defaults must be a valid configuration: %v", err)
	}

	// An address that already names /api.
	t.Setenv("AUTH_SERVICE_URL", "http://auth:3000/api")
	if got := jwksURI(); got != "http://auth:3000/api/.well-known/jwks.json" {
		t.Fatalf("jwks default from an /api address: %q", got)
	}

	// No issuer: no default key set, so nothing new is required.
	t.Setenv("APP_PUBLIC_URL", "")
	if jwksURI() != "" {
		t.Fatalf("no issuer, no default key set: %q", jwksURI())
	}

	// A server that does not ask for tokens is as before.
	t.Setenv("APP_PUBLIC_URL", "https://realm.example")
	for _, m := range []string{"none", ""} {
		t.Setenv("FOLDBASE_AUTH", m)
		if jwksURI() != "" {
			t.Fatalf("FOLDBASE_AUTH=%q must not get a default key set", m)
		}
	}

	// Explicit values win.
	t.Setenv("FOLDBASE_AUTH", "service-jwt")
	t.Setenv("FOLDBASE_JWKS_URI", "https://other.example/jwks.json")
	t.Setenv("FOLDBASE_JWT_ISSUER", "https://other.example")
	if jwksURI() != "https://other.example/jwks.json" || jwtIssuer() != "https://other.example" {
		t.Fatalf("explicit values must win: %q %q", jwksURI(), jwtIssuer())
	}
}
