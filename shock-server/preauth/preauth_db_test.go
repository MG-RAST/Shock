package preauth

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
		conf.MONGODB_DATABASE = "shock_preauth_unit_test"
		if err := db.Initialize(); err != nil {
			fmt.Fprintln(os.Stderr, "db.Initialize:", err)
			os.Exit(1)
		}
		Initialize()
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

func TestLoadUnknownIsNotFound(t *testing.T) {
	needDB(t)
	p, err := Load("unknown_preauth_id")
	assert.Nil(t, p)
	assert.True(t, db.IsNotFound(err), "got %v", err)
}

func TestClaimOnce(t *testing.T) {
	needDB(t)
	_, err := New("claim_once", "download", []string{"n1"}, map[string]string{"filename": "f"}, "u1", "", "")
	if !assert.NoError(t, err) {
		return
	}
	// loading does not consume the preauth
	_, err = Load("claim_once")
	assert.NoError(t, err)
	_, err = Load("claim_once")
	assert.NoError(t, err)

	claimed, err := Claim("claim_once")
	assert.NoError(t, err)
	assert.True(t, claimed)

	claimed, err = Claim("claim_once")
	assert.NoError(t, err)
	assert.False(t, claimed)

	_, err = Load("claim_once")
	assert.True(t, db.IsNotFound(err), "got %v", err)
}

func TestClaimUnknown(t *testing.T) {
	needDB(t)
	claimed, err := Claim("never_created")
	assert.NoError(t, err)
	assert.False(t, claimed)
}

func TestClaimConcurrent(t *testing.T) {
	needDB(t)
	_, err := New("claim_race", "download", []string{"n1"}, nil, "u1", "", "")
	if !assert.NoError(t, err) {
		return
	}
	const n = 32
	var wg sync.WaitGroup
	results := make(chan bool, n)
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			claimed, err := Claim("claim_race")
			assert.NoError(t, err)
			results <- claimed
		}()
	}
	close(start)
	wg.Wait()
	close(results)
	won := 0
	for c := range results {
		if c {
			won++
		}
	}
	assert.Equal(t, 1, won)
}
