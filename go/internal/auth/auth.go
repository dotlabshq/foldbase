// Package auth implements the service trust boundary (ADR-002/003/004/005):
// declared auth modes, token-type capabilities, and service-token tenant
// selection. Mirrors src/lib/auth.ts of the TS reference exactly.
package auth

import (
	"errors"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/dotlabshq/foldbase/internal/jwks"
	"github.com/dotlabshq/foldbase/internal/jwt"
)

type Mode string

const (
	ModeNone       Mode = "none"
	ModeServiceJWT Mode = "service-jwt"
	ModeUserJWT    Mode = "user-jwt"
)

func env(key string) string {
	return os.Getenv("FOLDBASE_" + key)
}

// secret is the HS256 realm secret: FOLDBASE_JWT_SECRET, else the bare
// JWT_SECRET. The bare fallback is deprecated (ADR 0013, step 2) and goes in
// the next breaking release; DeprecationWarning reports it at boot.
func secret() string {
	if s := env("JWT_SECRET"); s != "" {
		return s
	}
	return os.Getenv("JWT_SECRET")
}

// secretFromBareJWTSecret reports whether the secret in use came from the
// deprecated bare JWT_SECRET.
func secretFromBareJWTSecret() bool {
	return env("JWT_SECRET") == "" && os.Getenv("JWT_SECRET") != ""
}

// DeprecationWarning returns a boot warning when the HS256 secret comes from
// the bare JWT_SECRET, else "". It never contains the value.
func DeprecationWarning() string {
	if !secretFromBareJWTSecret() {
		return ""
	}
	return "WARNING: the HS256 secret is read from the bare JWT_SECRET, which is deprecated. " +
		"Rename it to FOLDBASE_JWT_SECRET; the bare JWT_SECRET is removed in the next breaking release."
}

// JWKS settings (ADR 0013). Read per call, like the rest of the configuration.
// jwtIssuer is the expected iss: FOLDBASE_JWT_ISSUER, else APP_PUBLIC_URL, which
// is what auth-service signs with when it is given no issuer. Set but empty: none.
func jwtIssuer() string {
	if v, ok := os.LookupEnv("FOLDBASE_JWT_ISSUER"); ok {
		return v
	}
	return strings.TrimRight(strings.TrimSpace(os.Getenv("APP_PUBLIC_URL")), "/")
}

// jwksURI is where the realm's public keys are: FOLDBASE_JWKS_URI. Unset, it is
// auth-service's key set under AUTH_SERVICE_URL (the image defaults that to
// http://auth:3000; workspace ADR 0014), but only when tokens are asked for
// (FOLDBASE_AUTH is service-jwt or user-jwt) and the issuer is known: a server
// that runs open, or has no issuer, is as before. Set but empty: none.
func jwksURI() string {
	if v, ok := os.LookupEnv("FOLDBASE_JWKS_URI"); ok {
		return v
	}
	if m := env("AUTH"); m != "service-jwt" && m != "user-jwt" {
		return ""
	}
	base := strings.TrimRight(strings.TrimSpace(os.Getenv("AUTH_SERVICE_URL")), "/")
	if base == "" || jwtIssuer() == "" {
		return ""
	}
	return strings.TrimSuffix(base, "/api") + "/api/.well-known/jwks.json"
}
func requireJWKS() bool { return env("REQUIRE_JWKS") == "1" }
func jwtAudience() string {
	if a := env("JWT_AUDIENCE"); a != "" {
		return a
	}
	return "foldbase"
}

// clockSkew is the leeway for exp/nbf on JWKS tokens (short-lived, signed on
// another host).
const clockSkew = 30 * time.Second

var (
	setsMu sync.Mutex
	sets   = map[string]*jwks.Set{}
)

// keySet returns the process-wide cache for uri (one per URI).
func keySet(uri string) *jwks.Set {
	setsMu.Lock()
	defer setsMu.Unlock()
	s, ok := sets[uri]
	if !ok {
		s = jwks.New(uri)
		sets[uri] = s
	}
	return s
}

// CurrentMode resolves the declared mode, falling back to legacy inference for
// dev convenience (a secret implies verified tokens).
func CurrentMode() Mode {
	switch env("AUTH") {
	case "none":
		return ModeNone
	case "service-jwt":
		return ModeServiceJWT
	case "user-jwt":
		return ModeUserJWT
	}
	if secret() != "" || jwksURI() != "" {
		return ModeServiceJWT
	}
	return ModeNone
}

// TokenKinds describes which token kinds are verified, for the boot log.
func TokenKinds() string {
	var kinds []string
	if secret() != "" && !requireJWKS() {
		if secretFromBareJWTSecret() {
			kinds = append(kinds, "HS256 with JWT_SECRET (deprecated)")
		} else {
			kinds = append(kinds, "HS256 with FOLDBASE_JWT_SECRET")
		}
	}
	if u := jwksURI(); u != "" {
		kinds = append(kinds, "ES256 via JWKS "+u+" (iss "+jwtIssuer()+", aud "+jwtAudience()+")")
	}
	if len(kinds) == 0 {
		return "none"
	}
	return strings.Join(kinds, "; ")
}

// AssertConfig fails closed on misconfiguration (ADR-002).
func AssertConfig() error {
	m := env("AUTH")
	if requireJWKS() && jwksURI() == "" {
		return errors.New("FOLDBASE_REQUIRE_JWKS=1 requires FOLDBASE_JWKS_URI")
	}
	if v := env("REQUIRE_JWKS"); v != "" && v != "0" && v != "1" {
		return errors.New(`FOLDBASE_REQUIRE_JWKS must be "0" or "1"`)
	}
	if u := jwksURI(); u != "" {
		pu, err := url.Parse(u)
		if err != nil || (pu.Scheme != "http" && pu.Scheme != "https") || pu.Host == "" {
			return errors.New("FOLDBASE_JWKS_URI must be an http(s) URL")
		}
		if jwtIssuer() == "" {
			return errors.New("FOLDBASE_JWKS_URI requires FOLDBASE_JWT_ISSUER (the expected iss)")
		}
	}
	if (m == "service-jwt" || m == "user-jwt") && secret() == "" && jwksURI() == "" {
		return errors.New("FOLDBASE_AUTH=" + m + " requires FOLDBASE_JWT_SECRET or FOLDBASE_JWKS_URI")
	}

	if os.Getenv("NODE_ENV") == "production" && m == "" {
		return errors.New(`production requires an explicit FOLDBASE_AUTH (set "none" to run open)`)
	}
	return nil
}

// Ctx is the end-user identity bound into policy :auth_* placeholders.
type Ctx struct {
	UID   string
	Role  string
	Email string
}

// Resolved is the outcome of a successful auth resolution.
type Resolved struct {
	Tenant     string
	Ctx        Ctx
	CanWrite   bool // may append
	CanControl bool // may use the control plane
	Pinned     bool // a service token bound to one tenant by its org_id claim
	Subject    string
}

// Error carries an HTTP status for a failed resolution.
type Error struct {
	Status  int
	Message string
}

func (e *Error) Error() string { return e.Message }

func bearer(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if h == "" {
		return ""
	}
	if len(h) >= 7 && strings.EqualFold(h[:7], "Bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return h
}

func headerCtx(r *http.Request) Ctx {
	return Ctx{
		UID:   r.Header.Get("X-Auth-UID"),
		Role:  r.Header.Get("X-Auth-Role"),
		Email: r.Header.Get("X-Auth-Email"),
	}
}

func adminOK(r *http.Request) bool {
	admin := env("ADMIN_TOKEN")
	if admin == "" {
		return true
	}
	return bearer(r) == admin
}

// Resolve enforces the mode/token rules and returns the caller's tenant +
// capabilities, or an *Error with an HTTP status.
func Resolve(r *http.Request) (*Resolved, *Error) {
	mode := CurrentMode()

	if mode == ModeNone {
		tenant := r.Header.Get("X-Tenant-ID")
		if tenant == "" {
			return nil, &Error{400, "X-Tenant-ID header is required"}
		}
		return &Resolved{Tenant: tenant, Ctx: headerCtx(r), CanWrite: true, CanControl: adminOK(r)}, nil
	}

	if secret() == "" && jwksURI() == "" {
		return nil, &Error{401, "server misconfigured: auth enabled without secret or JWKS"}
	}
	token := bearer(r)
	if token == "" {
		return nil, &Error{401, "missing bearer token"}
	}
	claims, ok := verify(r, token)
	if !ok {
		return nil, &Error{401, "invalid or expired token"}
	}

	isService := claims.Str("type") == "service"

	if !isService {
		if mode == ModeServiceJWT {
			return nil, &Error{401, "user tokens are not accepted in service-jwt mode"}
		}
		tenant := claims.Str("org_id")
		if tenant == "" {
			return nil, &Error{401, "invalid or unscoped token"}
		}
		sub := claims.Str("sub")
		return &Resolved{
			Tenant:   tenant,
			Ctx:      Ctx{UID: sub, Role: claims.Str("role"), Email: claims.Str("email")},
			CanWrite: false, CanControl: false, Subject: sub,
		}, nil
	}

	// service token — tenant selection (ADR-004)
	pin := claims.Str("org_id")
	header := r.Header.Get("X-Tenant-ID")
	var tenant string
	if pin != "" {
		if header != "" && header != pin {
			return nil, &Error{403, "X-Tenant-ID conflicts with the token org_id"}
		}
		tenant = pin
	} else {
		if header == "" {
			return nil, &Error{400, "X-Tenant-ID header is required for service tokens"}
		}
		tenant = header
	}
	return &Resolved{
		Tenant: tenant, Ctx: headerCtx(r),
		CanWrite: true, CanControl: true, Pinned: pin != "", Subject: claims.Str("sub"),
	}, nil
}

// verify checks a bearer token. The verifier is picked from configuration:
// HS256 runs only with FOLDBASE_JWT_SECRET, ES256 only with a key from
// FOLDBASE_JWKS_URI. Every other alg (none included) is refused, and no path
// runs HMAC with a public key.
func verify(r *http.Request, token string) (jwt.Claims, bool) {
	p, err := jwt.Parse(token)
	if err != nil {
		return nil, false
	}
	switch p.Header.Alg {
	case "HS256":
		if requireJWKS() {
			return nil, false
		}
		return jwt.Verify(token, secret()) // empty secret never verifies
	case "ES256":
		uri := jwksURI()
		if uri == "" {
			return nil, false
		}
		key, err := keySet(uri).Key(r.Context(), p.Header.Kid)
		if err != nil || !p.VerifyES256(key) {
			return nil, false
		}
		return p.Claims, checkRegistered(p.Claims)
	default:
		return nil, false
	}
}

// checkRegistered checks exp (required), nbf, iss and aud of a JWKS token.
func checkRegistered(c jwt.Claims) bool {
	now := time.Now()
	exp, ok := c["exp"].(float64)
	if !ok || now.After(time.Unix(int64(exp), 0).Add(clockSkew)) {
		return false
	}
	if nbf, ok := c["nbf"].(float64); ok && now.Add(clockSkew).Before(time.Unix(int64(nbf), 0)) {
		return false
	}
	iss := jwtIssuer()
	if iss == "" || c.Str("iss") != iss {
		return false
	}
	return c.HasAudience(jwtAudience())
}
