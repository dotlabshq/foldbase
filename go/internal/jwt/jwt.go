// Package jwt verifies the two token kinds foldbase accepts: HS256 with the
// realm secret (byte-compatible with @baseworks/auth's legacy tokens) and
// ES256 with a public key from auth-service's JWKS (ADR 0013).
//
// The verifier is chosen by the caller from configuration, never by the
// token: VerifyHS256 only ever runs HMAC with the secret and VerifyES256 only
// ever runs ECDSA with an EC key, and each refuses a header whose alg is not
// its own. A token cannot steer an HMAC check onto public key bytes.
package jwt

import (
	"crypto/ecdsa"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"strings"
	"time"
)

// Claims is the subset the service reads, plus a catch-all.
type Claims map[string]any

// Header is the JOSE header fields foldbase reads.
type Header struct {
	Alg string `json:"alg"`
	Kid string `json:"kid"`
	Typ string `json:"typ"`
}

// Parsed is a token split into its parts, nothing verified yet.
type Parsed struct {
	Header  Header
	Claims  Claims
	signing string // header.payload, the signed bytes
	sig     []byte
}

var errShape = errors.New("malformed token")

// Parse splits and decodes a compact JWS without verifying it. Use the header
// only to route to a verifier chosen by configuration; never trust the claims
// before a Verify* call succeeds.
func Parse(token string) (*Parsed, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, errShape
	}
	hb, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, errShape
	}
	var h Header
	if err := json.Unmarshal(hb, &h); err != nil {
		return nil, errShape
	}
	pb, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, errShape
	}
	var c Claims
	if err := json.Unmarshal(pb, &c); err != nil || c == nil {
		return nil, errShape
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, errShape
	}
	return &Parsed{Header: h, Claims: c, signing: parts[0] + "." + parts[1], sig: sig}, nil
}

// Verify checks an HS256 token against secret and returns its claims, or
// ok=false on any failure (bad shape, wrong alg, wrong signature, expired).
// Constant-time compare. `exp` is checked when present, as before.
func Verify(token, secret string) (Claims, bool) {
	p, err := Parse(token)
	if err != nil {
		return nil, false
	}
	if !p.VerifyHS256(secret) {
		return nil, false
	}
	if exp, ok := p.Claims["exp"].(float64); ok {
		if int64(exp) < time.Now().Unix() {
			return nil, false
		}
	}
	return p.Claims, true
}

// VerifyHS256 checks the HMAC-SHA256 signature with secret. The header must
// say HS256; an empty secret never verifies.
func (p *Parsed) VerifyHS256(secret string) bool {
	if p.Header.Alg != "HS256" || secret == "" {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(p.signing))
	return hmac.Equal(mac.Sum(nil), p.sig)
}

// VerifyES256 checks the ECDSA P-256 / SHA-256 signature (JWS form: r||s, 32
// bytes each) with key. The header must say ES256.
func (p *Parsed) VerifyES256(key *ecdsa.PublicKey) bool {
	if p.Header.Alg != "ES256" || key == nil || key.Curve == nil || key.Curve.Params().BitSize != 256 {
		return false
	}
	if len(p.sig) != 64 {
		return false
	}
	r := new(big.Int).SetBytes(p.sig[:32])
	s := new(big.Int).SetBytes(p.sig[32:])
	sum := sha256.Sum256([]byte(p.signing))
	return ecdsa.Verify(key, sum[:], r, s)
}

// Str returns a string claim, or "" if absent/not a string.
func (c Claims) Str(key string) string {
	if v, ok := c[key].(string); ok {
		return v
	}
	return ""
}

// HasAudience reports whether `aud` is aud itself or an array containing it.
func (c Claims) HasAudience(aud string) bool {
	switch v := c["aud"].(type) {
	case string:
		return v == aud
	case []any:
		for _, a := range v {
			if s, ok := a.(string); ok && s == aud {
				return true
			}
		}
	}
	return false
}
