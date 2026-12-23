package service

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	e "github.com/MG-RAST/Shock/shock-server/errors"
	"github.com/MG-RAST/Shock/shock-server/user"
)

func hashOf(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func writeTokens(t *testing.T, content string, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "service-tokens")
	if err := os.WriteFile(p, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
	return p
}

func mockUsers(t *testing.T) {
	user.MockSetMongoInfo = func(u *user.User) error { u.Uuid = "uuid-" + u.Username; return nil }
	t.Cleanup(func() { user.MockSetMongoInfo = nil })
}

func TestLoadAndAuth(t *testing.T) {
	mockUsers(t)
	gowe, rag := SecretPrefix+"gowe-secret", SecretPrefix+"ragstack-secret"
	p := writeTokens(t, "# services\ngowe "+hashOf(gowe)+"\n\nragstack "+strings.ToUpper(hashOf(rag))+"  # study\n", 0o600)
	if err := Load(p); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ header, want string }{
		{"Bearer " + gowe, "gowe"},
		{"OAuth " + rag, "ragstack"},
		{"bearer " + rag, "ragstack"},
	} {
		u, exp, err := Auth(tc.header)
		if err != nil || u == nil || u.Username != tc.want || u.Uuid != "uuid-"+tc.want || !exp.IsZero() {
			t.Errorf("Auth(%q) = %+v, %v, %v; want %s", tc.header, u, exp, err, tc.want)
		}
	}
	// a prefixed but unknown secret is bad credentials
	if _, _, err := Auth("Bearer " + SecretPrefix + "wrong"); err == nil || err.Error() != e.InvalidCredentials {
		t.Errorf("unknown secret: err = %v, want %s", err, e.InvalidCredentials)
	}
	// anything else is left to other methods
	for _, h := range []string{"Basic abc", "Bearer un=a@bvbrc|sig=00", "Bearer", "Bearer gowe-secret"} {
		if _, _, err := Auth(h); err != ErrNotService {
			t.Errorf("Auth(%q) err = %v, want ErrNotService", h, err)
		}
	}
}

func TestLoadRejects(t *testing.T) {
	h := hashOf(SecretPrefix + "x")
	for name, tc := range map[string]struct {
		content string
		mode    os.FileMode
		want    string
	}{
		"group readable":  {"gowe " + h + "\n", 0o640, "must not be accessible"},
		"bad name @":      {"a@bvbrc " + h + "\n", 0o600, "invalid service name"},
		"bad name upper":  {"Gowe " + h + "\n", 0o600, "invalid service name"},
		"short hash":      {"gowe abc\n", 0o600, "64 hex digits"},
		"three fields":    {"gowe " + h + " extra\n", 0o600, "want"},
		"same line twice": {"gowe " + h + "\ngowe " + h + "\n", 0o600, "already used"},
		"shared secret":   {"gowe " + h + "\nragstack " + h + "\n", 0o600, "already used"},
	} {
		t.Run(name, func(t *testing.T) {
			err := Load(writeTokens(t, tc.content, tc.mode))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Load err = %v, want containing %q", err, tc.want)
			}
		})
	}
	if err := Load("relative/service-tokens"); err == nil || !strings.Contains(err.Error(), "absolute") {
		t.Errorf("relative path: err = %v", err)
	}
	if err := Load("/nonexistent/service-tokens"); err == nil {
		t.Error("missing file: want error")
	}
}

// A name with several lines has several secrets; each logs in as that
// account, and a secret that is not in the file does not.
func TestSeveralSecretsForOneName(t *testing.T) {
	mockUsers(t)
	a, b := SecretPrefix+"first", SecretPrefix+"second"
	if err := Load(writeTokens(t, "ragstack "+hashOf(a)+"\ngowe "+hashOf(SecretPrefix+"g")+"\nragstack "+hashOf(b)+"\n", 0o600)); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ secret, want string }{{a, "ragstack"}, {b, "ragstack"}, {SecretPrefix + "g", "gowe"}} {
		u, _, err := Auth("Bearer " + tc.secret)
		if err != nil || u == nil || u.Username != tc.want || u.Uuid != "uuid-"+tc.want {
			t.Errorf("Auth with %q = %+v, %v; want %s", tc.secret, u, err, tc.want)
		}
	}
	if _, _, err := Auth("Bearer " + SecretPrefix + "third"); err == nil {
		t.Error("a secret that is not in the file logs in")
	}
}
