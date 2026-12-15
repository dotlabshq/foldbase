// Package jwks fetches and caches auth-service's JSON Web Key Set (ADR 0013).
//
// The set is fetched lazily on the first token that needs it and kept in
// memory. A token whose `kid` is not in the cache causes a refetch, at most
// once per MinRefetch, so a stream of tokens with made-up kids cannot turn
// foldbase into a load generator against auth. A cache older than MaxAge is
// refreshed in the background on the next use. When auth is unreachable the
// cached keys keep serving; a failed fetch never empties the cache.
//
// Only EC P-256 keys for signing (ES256) are kept: foldbase verifies nothing
// else with a JWKS.
package jwks

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/dotlabshq/foldbase/internal/obs"
)

// Defaults; a Set's fields may be changed before first use (tests do).
const (
	DefaultMinRefetch = 30 * time.Second
	DefaultMinRetry   = 2 * time.Second
	DefaultMaxAge     = 15 * time.Minute
	DefaultTimeout    = 5 * time.Second
	maxBody           = 1 << 20
)

// ErrUnknownKey is returned when no cached or freshly fetched key matches.
var ErrUnknownKey = errors.New("no matching key in JWKS")

// Set is one JWKS endpoint's cache. Safe for concurrent use.
type Set struct {
	URI    string
	Client *http.Client
	// MinRefetch is the least time between two fetches once a fetch has
	// succeeded; MinRetry the least time after a failed fetch while nothing is
	// cached yet (so a foldbase that booted before auth recovers quickly).
	MinRefetch time.Duration
	MinRetry   time.Duration
	// MaxAge: a cache older than this is refreshed in the background on use.
	MaxAge time.Duration
	Now    func() time.Time

	mu        sync.RWMutex
	keys      map[string]*ecdsa.PublicKey
	fetchedAt time.Time // last successful fetch
	triedAt   time.Time // last attempt, successful or not
	lastOK    bool

	fetchMu    sync.Mutex // one fetch at a time
	refreshing bool       // background refresh in flight (guarded by mu)
}

// New returns a Set with the defaults.
func New(uri string) *Set {
	return &Set{
		URI:        uri,
		Client:     &http.Client{Timeout: DefaultTimeout},
		MinRefetch: DefaultMinRefetch,
		MinRetry:   DefaultMinRetry,
		MaxAge:     DefaultMaxAge,
		Now:        time.Now,
	}
}

// Key returns the public key for kid. An empty kid matches only when the set
// holds exactly one key.
func (s *Set) Key(ctx context.Context, kid string) (*ecdsa.PublicKey, error) {
	k, found, stale := s.lookup(kid)
	if found {
		if stale {
			s.refreshInBackground()
		}
		return k, nil
	}
	s.fetchIfDue(ctx)
	if k, found, _ := s.lookup(kid); found {
		return k, nil
	}
	return nil, ErrUnknownKey
}

func (s *Set) lookup(kid string) (*ecdsa.PublicKey, bool, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	stale := !s.fetchedAt.IsZero() && s.Now().Sub(s.fetchedAt) > s.MaxAge
	if kid == "" {
		if len(s.keys) == 1 {
			for _, k := range s.keys {
				return k, true, stale
			}
		}
		return nil, false, stale
	}
	k, ok := s.keys[kid]
	return k, ok, stale
}

// fetchIfDue fetches unless another fetch happened too recently.
func (s *Set) fetchIfDue(ctx context.Context) {
	s.fetchMu.Lock()
	defer s.fetchMu.Unlock()
	s.mu.RLock()
	tried, ok, empty := s.triedAt, s.lastOK, len(s.keys) == 0
	s.mu.RUnlock()
	if !tried.IsZero() {
		wait := s.MinRefetch
		if !ok && empty {
			wait = s.MinRetry
		}
		if s.Now().Sub(tried) < wait {
			return
		}
	}
	s.fetch(ctx)
}

func (s *Set) refreshInBackground() {
	s.mu.Lock()
	if s.refreshing {
		s.mu.Unlock()
		return
	}
	s.refreshing = true
	s.mu.Unlock()
	go func() {
		defer func() {
			s.mu.Lock()
			s.refreshing = false
			s.mu.Unlock()
		}()
		s.fetchIfDue(context.Background())
	}()
}

// fetch replaces the cache on success and keeps it on failure. Caller holds fetchMu.
func (s *Set) fetch(ctx context.Context) {
	keys, err := s.download(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.triedAt = s.Now()
	if err != nil {
		s.lastOK = false
		obs.Warnf("JWKS fetch from %s failed (keeping %d cached keys): %v", s.URI, len(s.keys), err)
		return
	}
	s.lastOK = true
	s.keys = keys
	s.fetchedAt = s.triedAt
}

type jwk struct {
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
	Kid string `json:"kid"`
	Alg string `json:"alg"`
	Use string `json:"use"`
}

func (s *Set) download(ctx context.Context) (map[string]*ecdsa.PublicKey, error) {
	ctx, cancel := context.WithTimeout(ctx, DefaultTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.URI, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	res, err := s.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status %d", res.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, maxBody))
	if err != nil {
		return nil, err
	}
	var doc struct {
		Keys []jwk `json:"keys"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("decode: %w", err)
	}
	keys := map[string]*ecdsa.PublicKey{}
	for _, k := range doc.Keys {
		if k.Kty != "EC" || k.Crv != "P-256" {
			continue
		}
		if (k.Use != "" && k.Use != "sig") || (k.Alg != "" && k.Alg != "ES256") {
			continue
		}
		pub, err := ecKey(k.X, k.Y)
		if err != nil {
			continue
		}
		keys[k.Kid] = pub
	}
	if len(keys) == 0 {
		return nil, errors.New("no usable ES256 keys")
	}
	return keys, nil
}

// ecKey builds a P-256 public key from JWK coordinates; the point must be on the curve.
func ecKey(xs, ys string) (*ecdsa.PublicKey, error) {
	x, err := base64.RawURLEncoding.DecodeString(xs)
	if err != nil || len(x) != 32 {
		return nil, errors.New("bad x")
	}
	y, err := base64.RawURLEncoding.DecodeString(ys)
	if err != nil || len(y) != 32 {
		return nil, errors.New("bad y")
	}
	b := make([]byte, 0, 65)
	b = append(b, 4)
	b = append(b, x...)
	b = append(b, y...)
	return ecdsa.ParseUncompressedPublicKey(elliptic.P256(), b)
}
