package user

import (
	"fmt"
	"os"
	"sync"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/db"
	"github.com/stretchr/testify/assert"
)

// dbReady is true when SHOCK_TEST_MONGO names a MongoDB host for the
// database-backed tests; otherwise those tests are skipped.
var dbReady bool

func TestMain(m *testing.M) {
	if host := os.Getenv("SHOCK_TEST_MONGO"); host != "" {
		conf.MONGODB_HOSTS = host
		conf.MONGODB_DATABASE = "shock_user_unit_test"
		if err := db.Initialize(); err != nil {
			fmt.Fprintln(os.Stderr, "db.Initialize:", err)
			os.Exit(1)
		}
		if err := Initialize(); err != nil {
			fmt.Fprintln(os.Stderr, "user.Initialize:", err)
			os.Exit(1)
		}
		dbReady = true
	}
	code := m.Run()
	if dbReady {
		db.Drop()
	}
	os.Exit(code)
}

func needDB(t *testing.T) {
	t.Helper()
	if !dbReady {
		t.Skip("needs MongoDB: set SHOCK_TEST_MONGO=host:port")
	}
}

func countUsers(t *testing.T, username string) int64 {
	t.Helper()
	ctx, cancel := db.Ctx()
	defer cancel()
	n, err := db.Collection("Users").CountDocuments(ctx, db.M{"username": username})
	assert.NoError(t, err)
	return n
}

// TestSetMongoInfoConcurrentNewUser checks that concurrent first use of a new
// username yields one user record and the same uuid for every caller.
func TestSetMongoInfoConcurrentNewUser(t *testing.T) {
	needDB(t)
	const workers = 16
	for round := 0; round < 10; round++ {
		name := fmt.Sprintf("concurrent%d@bvbrc", round)
		uuids := make([]string, workers)
		errs := make([]error, workers)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				u := &User{Username: name}
				errs[i] = u.SetMongoInfo()
				uuids[i] = u.Uuid
			}(i)
		}
		close(start)
		wg.Wait()

		stored, err := LookupUuid(name)
		if !assert.NoError(t, err, name) {
			continue
		}
		for i := 0; i < workers; i++ {
			assert.NoError(t, errs[i], "%s worker %d", name, i)
			assert.Equal(t, stored, uuids[i], "%s worker %d", name, i)
		}
		assert.Equal(t, int64(1), countUsers(t, name), name)
	}
}

// TestSetMongoInfoExistingUser checks that an existing user keeps its uuid and
// admin flag.
func TestSetMongoInfoExistingUser(t *testing.T) {
	needDB(t)
	existing, err := New("existing_user", "pw", true)
	if !assert.NoError(t, err) {
		return
	}
	u := &User{Username: "existing_user"}
	assert.NoError(t, u.SetMongoInfo())
	assert.Equal(t, existing.Uuid, u.Uuid)
	assert.True(t, u.Admin)
	assert.Equal(t, int64(1), countUsers(t, "existing_user"))
}

// TestFindByUsernamePassword checks that a user is found only with its
// password, and that a user without a password cannot be found at all.
func TestFindByUsernamePassword(t *testing.T) {
	needDB(t)
	withPw, err := New("pw_user", "secret", false)
	if !assert.NoError(t, err) {
		return
	}
	u, err := FindByUsernamePassword("pw_user", "secret")
	if assert.NoError(t, err) {
		assert.Equal(t, withPw.Uuid, u.Uuid)
	}
	_, err = FindByUsernamePassword("pw_user", "wrong")
	assert.True(t, db.IsNotFound(err), "got %v", err)
	_, err = FindByUsernamePassword("pw_user", "")
	assert.True(t, db.IsNotFound(err), "got %v", err)

	// e.g. a user created on first token login or by a delegate
	noPw := &User{Username: "nopw_user@bvbrc"}
	if !assert.NoError(t, noPw.SetMongoInfo()) {
		return
	}
	_, err = FindByUsernamePassword("nopw_user@bvbrc", "")
	assert.True(t, db.IsNotFound(err), "got %v", err)
	_, err = New("nopw_basic", "", false)
	assert.NoError(t, err)
	_, err = FindByUsernamePassword("nopw_basic", "")
	assert.True(t, db.IsNotFound(err), "got %v", err)
}

// TestFindByUsernamePasswordEmptyNoDB checks that an empty password is
// rejected before the database is consulted.
func TestFindByUsernamePasswordEmptyNoDB(t *testing.T) {
	u, err := FindByUsernamePassword("anyone", "")
	assert.Nil(t, u)
	assert.True(t, db.IsNotFound(err), "got %v", err)
}
