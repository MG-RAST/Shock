// Package service authenticates Shock-local service accounts (e.g. the GoWe
// and ragstack services) with static secrets.
//
// The server reads a tokens file ([Auth] service_tokens_file) at startup and
// again when it changes (reload.go). Each line is
// "<name> <sha256 hex of the secret> [from=<address or network>,...]"; '#'
// starts a comment. With from, the secret is accepted only from there.
// A name may have several lines, each with its own secret: every one of them
// logs in as that account, so one use of the account (or one holder) can be
// given a secret that is replaced or removed without touching the others.
// The file must not be readable by group or others. Secrets start with
// SecretPrefix and are sent as "Authorization: Bearer <secret>" or
// "Authorization: OAuth <secret>". Service names have no '@', so they can
// never collide with BV-BRC usernames ("name@bvbrc").
package service

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	e "github.com/MG-RAST/Shock/shock-server/errors"
	"github.com/MG-RAST/Shock/shock-server/user"
)

// SecretPrefix marks a service secret, so a wrong or revoked one is reported
// as bad credentials instead of being passed to other auth methods.
const SecretPrefix = "shocksvc_"

// ErrNotService means the header does not carry a service secret.
var ErrNotService = errors.New("(service) not a service token")

var nameRe = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
var hashRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

// key is one line of the tokens file.
type key struct {
	name string
	hash string // sha256 hex of the secret
	from []netip.Prefix
}

// id names the key in logs and in GET /service-keys.
func (k key) id() string { return k.hash[:12] }

func (k key) String() string {
	s := k.name + " " + k.id()
	for i, p := range k.from {
		s += map[bool]string{true: " from=", false: ","}[i == 0] + p.String()
	}
	return s
}

// keys holds the keys in force, by hash.
var keys atomic.Pointer[map[string]key]

// Load reads the tokens file and replaces the known keys. On an error the
// ones in force stay.
func Load(path string) error {
	m, err := read(path)
	if err != nil {
		return err
	}
	keys.Store(&m)
	return nil
}

func read(path string) (map[string]key, error) {
	// relative paths would resolve against the working directory, which
	// differs between cron, systemd and a shell
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("service tokens file %q must be an absolute path", path)
	}
	fi, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("service tokens file: %w", err)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("service tokens file %s has mode %#o; it must not be accessible by group or others (chmod 600)", path, fi.Mode().Perm())
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("service tokens file: %w", err)
	}
	defer f.Close()

	m := map[string]key{}
	ids := map[string]bool{}
	sc := bufio.NewScanner(f)
	for ln := 1; sc.Scan(); ln++ {
		line := sc.Text()
		if i := strings.IndexByte(line, '#'); i >= 0 {
			line = line[:i]
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if len(fields) != 2 && !(len(fields) == 3 && strings.HasPrefix(fields[2], "from=")) {
			return nil, fmt.Errorf("service tokens file %s line %d: want \"<name> <sha256 hex> [from=<address or network>,...]\"", path, ln)
		}
		name, hash := fields[0], strings.ToLower(fields[1])
		if !nameRe.MatchString(name) {
			return nil, fmt.Errorf("service tokens file %s line %d: invalid service name %q (want %s)", path, ln, name, nameRe)
		}
		if !hashRe.MatchString(hash) {
			return nil, fmt.Errorf("service tokens file %s line %d: second field must be 64 hex digits (sha256 of the secret)", path, ln)
		}
		if _, dup := m[hash]; dup {
			return nil, fmt.Errorf("service tokens file %s line %d: secret hash already used on another line", path, ln)
		}
		k := key{name: name, hash: hash}
		if len(fields) == 3 {
			if k.from, err = parseNetworks(strings.TrimPrefix(fields[2], "from=")); err != nil {
				return nil, fmt.Errorf("service tokens file %s line %d: %w", path, ln, err)
			}
		}
		if ids[k.id()] {
			return nil, fmt.Errorf("service tokens file %s line %d: another key has the same first 12 digits", path, ln)
		}
		ids[k.id()] = true
		m[hash] = k
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("service tokens file: %w", err)
	}
	return m, nil
}

// parseNetworks reads a comma-separated list of addresses and networks.
func parseNetworks(list string) (l []netip.Prefix, err error) {
	for _, s := range strings.Split(list, ",") {
		p, err := netip.ParsePrefix(s)
		if err != nil {
			a, aerr := netip.ParseAddr(s)
			if aerr != nil || a.Zone() != "" {
				return nil, fmt.Errorf("%q is not an address or network", s)
			}
			p = netip.PrefixFrom(a, a.BitLen())
		}
		if p.Addr().Is4In6() {
			return nil, fmt.Errorf("%q: write IPv4 addresses in the usual form", s)
		}
		l = append(l, p.Masked())
	}
	return l, nil
}

func contains(l []netip.Prefix, a netip.Addr) bool {
	for _, p := range l {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// Auth returns the service account named by the secret in header.
// Errors: ErrNotService when the header carries no service secret,
// e.ErrCredentialsRejected for an unknown secret, e.ErrAuthUnavailable when
// MongoDB fails.
func Auth(header string) (*user.User, time.Time, error) {
	scheme, secret, found := strings.Cut(header, " ")
	if !found {
		return nil, time.Time{}, ErrNotService
	}
	switch strings.ToLower(scheme) {
	case "oauth", "bearer":
	default:
		return nil, time.Time{}, ErrNotService
	}
	secret = strings.TrimSpace(secret)
	if !strings.HasPrefix(secret, SecretPrefix) {
		return nil, time.Time{}, ErrNotService
	}
	sum := sha256.Sum256([]byte(secret))
	k, ok := inForce()[hex.EncodeToString(sum[:])]
	if !ok {
		return nil, time.Time{}, e.ErrCredentialsRejected
	}
	u := &user.User{Username: k.name, ServiceKey: k.hash}
	if err := u.SetMongoInfo(); err != nil {
		return nil, time.Time{}, fmt.Errorf("(service) MongoDB: %w: %w", e.ErrAuthUnavailable, err)
	}
	return u, time.Time{}, nil
}

// InForce reports whether the key hash is still accepted.
func InForce(hash string) bool {
	_, ok := inForce()[hash]
	return ok
}

func inForce() map[string]key {
	if m := keys.Load(); m != nil {
		return *m
	}
	return nil
}
