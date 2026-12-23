// Package service authenticates Shock-local service accounts (e.g. the GoWe
// and ragstack services) with static secrets.
//
// The server reads a tokens file ([Auth] service_tokens_file) at startup.
// Each line is "<name> <sha256 hex of the secret>"; '#' starts a comment.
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
	"os"
	"path/filepath"
	"regexp"
	"strings"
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

// names maps the sha256 hex of a secret to the service name.
var names = map[string]string{}

// Load reads the tokens file and replaces the known service accounts.
func Load(path string) error {
	// relative paths would resolve against the working directory, which
	// differs between cron, systemd and a shell
	if !filepath.IsAbs(path) {
		return fmt.Errorf("service tokens file %q must be an absolute path", path)
	}
	fi, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("service tokens file: %w", err)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("service tokens file %s has mode %#o; it must not be accessible by group or others (chmod 600)", path, fi.Mode().Perm())
	}
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("service tokens file: %w", err)
	}
	defer f.Close()

	m := map[string]string{}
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
		if len(fields) != 2 {
			return fmt.Errorf("service tokens file %s line %d: want \"<name> <sha256 hex>\"", path, ln)
		}
		name, hash := fields[0], strings.ToLower(fields[1])
		if !nameRe.MatchString(name) {
			return fmt.Errorf("service tokens file %s line %d: invalid service name %q (want %s)", path, ln, name, nameRe)
		}
		if !hashRe.MatchString(hash) {
			return fmt.Errorf("service tokens file %s line %d: second field must be 64 hex digits (sha256 of the secret)", path, ln)
		}
		if _, dup := m[hash]; dup {
			return fmt.Errorf("service tokens file %s line %d: secret hash already used on another line", path, ln)
		}
		m[hash] = name
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("service tokens file: %w", err)
	}
	names = m
	return nil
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
	name, ok := names[hex.EncodeToString(sum[:])]
	if !ok {
		return nil, time.Time{}, e.ErrCredentialsRejected
	}
	u := &user.User{Username: name}
	if err := u.SetMongoInfo(); err != nil {
		return nil, time.Time{}, fmt.Errorf("(service) MongoDB: %w: %w", e.ErrAuthUnavailable, err)
	}
	return u, time.Time{}, nil
}
