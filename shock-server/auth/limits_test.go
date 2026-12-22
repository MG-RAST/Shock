package auth

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/user"
)

// counting wraps m and counts how often it is asked.
func counting(m authMethod, n *atomic.Int64) authMethod {
	return func(h string) (*user.User, time.Time, error) {
		n.Add(1)
		return m(h)
	}
}

// A refused header is refused again with the same error without asking the
// methods; another header is still checked.
func TestRejectedHeaderIsNotCheckedAgain(t *testing.T) {
	var n atomic.Int64
	authstSetup(t, counting(authstFail(authstBadToken), &n))

	_, first := Authenticate("OAuth bad")
	if !errors.Is(first, ErrInvalidCredentials) {
		t.Fatalf("first: %v, want ErrInvalidCredentials", first)
	}
	for i := 0; i < 5; i++ {
		if _, err := Authenticate("OAuth bad"); !errors.Is(err, ErrInvalidCredentials) {
			t.Fatalf("repeat %d: %v, want ErrInvalidCredentials", i, err)
		}
	}
	if got := n.Load(); got != 1 {
		t.Fatalf("method asked %d times for one bad header, want 1", got)
	}
	Authenticate("OAuth other")
	if got := n.Load(); got != 2 {
		t.Fatalf("method asked %d times after a second header, want 2", got)
	}
}

// A header no method recognises is remembered too.
func TestUnrecognisedHeaderIsNotCheckedAgain(t *testing.T) {
	var n atomic.Int64
	authstSetup(t, counting(authstFail(authstNotMine), &n))
	Authenticate("Strange x")
	Authenticate("Strange x")
	if got := n.Load(); got != 1 {
		t.Fatalf("method asked %d times, want 1", got)
	}
}

// A header that could not be checked is checked again: it may be valid.
func TestUnavailableIsNotRemembered(t *testing.T) {
	var n atomic.Int64
	authstSetup(t, counting(authstFail(authstDown), &n))
	for i := 0; i < 3; i++ {
		if _, err := Authenticate("OAuth good"); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("%v, want ErrUnavailable", err)
		}
	}
	if got := n.Load(); got != 3 {
		t.Fatalf("method asked %d times, want 3", got)
	}
}

// A refusal is forgotten after rejectedTTL.
func TestRejectedHeaderExpires(t *testing.T) {
	var n atomic.Int64
	authstSetup(t, counting(authstFail(authstBadToken), &n))
	Authenticate("OAuth bad")
	k := cacheKey("OAuth bad")
	authRejected.Lock()
	v, ok := authRejected.m[k]
	if !ok {
		authRejected.Unlock()
		t.Fatal("refusal not remembered")
	}
	if d := time.Until(v.until); d <= 0 || d > rejectedTTL {
		authRejected.Unlock()
		t.Fatalf("remembered for %v, want up to %v", d, rejectedTTL)
	}
	v.until = time.Now().Add(-time.Second)
	authRejected.m[k] = v
	authRejected.Unlock()

	Authenticate("OAuth bad")
	if got := n.Load(); got != 2 {
		t.Fatalf("method asked %d times, want 2 (again after expiry)", got)
	}
}

// The remembered refusals are bounded.
func TestRejectedCacheBounded(t *testing.T) {
	var c rejectedCache
	for i := 0; i < rejectedMaxEntries+50; i++ {
		c.add(string(rune(i))+"-header", ErrInvalidCredentials)
	}
	if len(c.m) != rejectedMaxEntries {
		t.Fatalf("%d entries, want %d", len(c.m), rejectedMaxEntries)
	}
	// expired entries make room
	for k, v := range c.m {
		v.until = time.Now().Add(-time.Second)
		c.m[k] = v
	}
	c.add("new header", ErrInvalidCredentials)
	if len(c.m) != 1 || c.lookup("new header") == nil {
		t.Fatalf("%d entries after expiry and one add, want only the new one", len(c.m))
	}
}

// At most maxAuthChecks headers are checked at a time; one more gets
// ErrUnavailable and is not remembered as refused.
func TestAuthChecksLimited(t *testing.T) {
	release := make(chan struct{})
	var in atomic.Int64
	authstSetup(t, func(string) (*user.User, time.Time, error) {
		in.Add(1)
		<-release
		return nil, time.Time{}, authstBadToken
	})
	var wg sync.WaitGroup
	for i := 0; i < maxAuthChecks; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			Authenticate("OAuth t" + string(rune('A'+i)))
		}(i)
	}
	for deadline := time.Now().Add(5 * time.Second); in.Load() < maxAuthChecks; {
		if time.Now().After(deadline) {
			t.Fatalf("only %d checks started", in.Load())
		}
		time.Sleep(time.Millisecond)
	}
	if _, err := Authenticate("OAuth one more"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("check beyond the limit: %v, want ErrUnavailable", err)
	}
	if got := in.Load(); got != maxAuthChecks {
		t.Fatalf("%d checks started, want %d", got, maxAuthChecks)
	}
	close(release)
	wg.Wait()
	if authRejected.lookup("OAuth one more") != nil {
		t.Fatal("a header that was not checked is remembered as refused")
	}
	// slots are free again
	if _, err := Authenticate("OAuth one more"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("after the others ended: %v, want ErrInvalidCredentials", err)
	}
}
