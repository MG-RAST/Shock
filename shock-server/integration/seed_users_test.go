package integration_test

import (
	"testing"

	"github.com/MG-RAST/Shock/shock-server/db"
	"github.com/MG-RAST/Shock/shock-server/user"
)

// TestSeedTestUserIdempotent checks that seeding the test users against a
// database that already holds them (e.g. a restored test database) reuses the
// existing users instead of failing on the unique username index.
func TestSeedTestUserIdempotent(t *testing.T) {
	// TestMain already seeded test_user1; seeding again must return the same user.
	u, err := seedTestUser("test_user1", "password1")
	if err != nil {
		t.Fatalf("re-seeding test_user1: %v", err)
	}
	if u.Uuid != user1UUID {
		t.Errorf("re-seeded test_user1 uuid = %q, want %q", u.Uuid, user1UUID)
	}

	// A pre-existing user keeps its uuid and password.
	existing, err := user.New("test_seed_existing", "old-password", false)
	if err != nil {
		t.Fatalf("creating test_seed_existing: %v", err)
	}
	u, err = seedTestUser("test_seed_existing", "new-password")
	if err != nil {
		t.Fatalf("seeding existing user: %v", err)
	}
	if u.Uuid != existing.Uuid || u.Password != "old-password" {
		t.Errorf("seeded existing user = (%q, %q), want (%q, %q)", u.Uuid, u.Password, existing.Uuid, "old-password")
	}

	ctx, cancel := db.Ctx()
	defer cancel()
	n, err := db.Collection("Users").CountDocuments(ctx, db.M{"username": "test_seed_existing"})
	if err != nil {
		t.Fatalf("counting users: %v", err)
	}
	if n != 1 {
		t.Errorf("found %d users named test_seed_existing, want 1", n)
	}

	// The auth header built from the seeded user still authenticates.
	resp := doRequest(t, "GET", "/node", user1Auth, nil, "")
	sr := parseStandardResponse(t, resp)
	if sr.Status != 200 {
		t.Errorf("GET /node as test_user1: status %d, errors %v", sr.Status, sr.Error)
	}
}
