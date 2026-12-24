package oidc

import (
	"context"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"

	e "github.com/MG-RAST/Shock/shock-server/errors"
	"github.com/MG-RAST/Shock/shock-server/logger"
)

const (
	// keysFresh: keys older than this are fetched again in the background
	// while logins go on with the known ones.
	keysFresh = time.Hour
	// keysUsable: keys older than this are no longer used, so a key the
	// provider withdrew does not stay valid while it cannot be reached.
	keysUsable = 48 * time.Hour
	// fetchInterval is the shortest time between two fetches, whatever
	// tokens arrive.
	fetchInterval = time.Minute
	// maxKeyDoc limits the documents read from a provider.
	maxKeyDoc = 1 << 20
)

// httpClient fetches the provider documents. It follows no redirects.
var httpClient = &http.Client{
	Timeout:       5 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// keySet holds the signing keys of one issuer.
type keySet struct {
	issuer string
	now    func() time.Time

	fetching chan struct{} // holds one value while a fetch runs

	mu      sync.Mutex // never held during a fetch
	keys    map[string]*rsa.PublicKey
	fetched time.Time // last successful fetch
	tried   time.Time // last fetch of any result
	lastErr error     // result of the last fetch
}

func newKeySet(issuer string) *keySet {
	return &keySet{issuer: issuer, now: wallClock, fetching: make(chan struct{}, 1)}
}

// wallClock is time.Now without the monotonic reading, which stands still
// while the machine sleeps and would make keys look younger than they are.
func wallClock() time.Time { return time.Now().Round(0) }

// errUnknownKey: the provider was asked recently and has no such key.
var errUnknownKey = errors.New("signed with a key the provider does not list")

// get returns the key named kid. Only a login that needs a key not known here
// waits for a fetch; an outage of the provider does not delay the others.
func (s *keySet) get(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	key, err, wait := s.lookup(kid)
	if !wait {
		return key, err
	}
	select {
	case s.fetching <- struct{}{}:
	case <-ctx.Done():
		return nil, fmt.Errorf("(oidc) %w: waiting for the keys of %s", e.ErrAuthUnavailable, s.issuer)
	}
	// another login may have fetched them in the meantime
	if key, err, wait = s.lookup(kid); wait {
		s.fetch(ctx)
		key, err, wait = s.lookup(kid)
	}
	<-s.fetching
	if wait {
		err = fmt.Errorf("(oidc) %w: no keys of %s", e.ErrAuthUnavailable, s.issuer)
	}
	return key, err
}

// lookup answers from the known keys; wait is true if a fetch is needed first.
func (s *keySet) lookup(kid string) (key *rsa.PublicKey, err error, wait bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	// times in the future mean that the clock was set back: fetch again
	mayFetch := s.tried.IsZero() || now.Sub(s.tried) >= fetchInterval || now.Before(s.tried)
	usable := !s.fetched.IsZero() && now.Sub(s.fetched) < keysUsable && !now.Before(s.fetched)
	if key = s.keys[kid]; key != nil && usable {
		if mayFetch && now.Sub(s.fetched) >= keysFresh {
			select {
			case s.fetching <- struct{}{}:
				go func() {
					ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
					defer cancel()
					s.fetch(ctx)
					<-s.fetching
				}()
			default: // a fetch is running
			}
		}
		return key, nil, false
	}
	if mayFetch {
		return nil, nil, true
	}
	if s.lastErr != nil {
		return nil, fmt.Errorf("(oidc) %w: keys of %s: %w", e.ErrAuthUnavailable, s.issuer, s.lastErr), false
	}
	return nil, errUnknownKey, false
}

// fetch replaces the keys. On a failure the known ones stay. The caller holds
// s.fetching.
func (s *keySet) fetch(ctx context.Context) {
	keys, err := fetchKeys(ctx, s.issuer)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tried, s.lastErr = s.now(), err
	if err != nil {
		logger.Error("(oidc) fetching the keys of " + s.issuer + ": " + err.Error())
		return
	}
	s.keys, s.fetched = keys, s.tried
}

func fetchKeys(ctx context.Context, issuer string) (map[string]*rsa.PublicKey, error) {
	var conf struct {
		Issuer  string `json:"issuer"`
		JwksURI string `json:"jwks_uri"`
	}
	if err := getJSON(ctx, strings.TrimSuffix(issuer, "/")+"/.well-known/openid-configuration", &conf); err != nil {
		return nil, err
	}
	if conf.Issuer != issuer {
		return nil, fmt.Errorf("the discovery document is for issuer %.100q", conf.Issuer)
	}
	// plain http only from an issuer that uses it itself (loopback)
	if !allowedURL(conf.JwksURI) || (strings.HasPrefix(issuer, "https:") && !strings.HasPrefix(conf.JwksURI, "https:")) {
		return nil, fmt.Errorf("jwks_uri %.100q is not an https URL", conf.JwksURI)
	}
	var set struct {
		Keys []json.RawMessage `json:"keys"`
	}
	if err := getJSON(ctx, conf.JwksURI, &set); err != nil {
		return nil, err
	}
	keys := map[string]*rsa.PublicKey{}
	for _, raw := range set.Keys {
		// keys of other kinds are skipped, not an error
		if kid, key := rsaKey(raw); key != nil {
			if keys[kid] != nil {
				return nil, fmt.Errorf("key id %.100q given twice", kid)
			}
			keys[kid] = key
		}
	}
	if len(keys) == 0 {
		return nil, errors.New("no usable RS256 key listed")
	}
	return keys, nil
}

// rsaKey returns an RS256 signing key of at least 2048 bits, or nil.
func rsaKey(raw []byte) (kid string, key *rsa.PublicKey) {
	var k struct{ Kty, Kid, Use, Alg, N, E string }
	if json.Unmarshal(raw, &k) != nil || k.Kty != "RSA" || k.Kid == "" ||
		(k.Use != "" && k.Use != "sig") || (k.Alg != "" && k.Alg != "RS256") {
		return "", nil
	}
	n, err1 := base64.RawURLEncoding.DecodeString(k.N)
	exp, err2 := base64.RawURLEncoding.DecodeString(k.E)
	if err1 != nil || err2 != nil || len(exp) == 0 || len(exp) > 4 {
		return "", nil
	}
	N, E := new(big.Int).SetBytes(n), new(big.Int).SetBytes(exp).Int64()
	if N.BitLen() < 2048 || N.BitLen() > 8192 || E < 3 || E%2 == 0 || E > 1<<31-1 {
		return "", nil
	}
	return k.Kid, &rsa.PublicKey{N: N, E: int(E)}
}

func getJSON(ctx context.Context, url string, dst any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxKeyDoc+1))
	if err != nil {
		return err
	}
	if len(b) > maxKeyDoc {
		return fmt.Errorf("GET %s: more than %d bytes", url, maxKeyDoc)
	}
	if err := json.Unmarshal(b, dst); err != nil {
		return fmt.Errorf("GET %s: %w", url, err)
	}
	return nil
}
