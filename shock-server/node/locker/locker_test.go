package locker

import (
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/logger"
)

func TestMain(m *testing.M) {
	conf.LOG_OUTPUT = "console"
	logger.Initialize()
	os.Exit(m.Run())
}

// returns fails the test if fn does not return within 1s
func returns(t *testing.T, what string, fn func()) {
	t.Helper()
	done := make(chan bool)
	go func() { fn(); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatalf("%s blocked", what)
	}
}

// review 5, finding 1: an unlock of a lock that is not held blocked forever on the full ticket
// channel while holding the NodeLocker mutex, hanging every node lock
func TestUnlockNotHeldNeverBlocks(t *testing.T) {
	l := NewNodeLocker()
	returns(t, "unlock of a never locked node", func() { l.UnlockNode("a") }) // no entry
	if !l.TryLockNode("a") {
		t.Fatal("TryLockNode")
	}
	returns(t, "UnlockNode", func() { l.UnlockNode("a") })
	returns(t, "stray UnlockNode", func() { l.UnlockNode("a") })
	if l.GetLocked() != nil {
		t.Error("a stray unlock left the node marked locked")
	}
	if !l.TryLockNode("a") || l.TryLockNode("a") {
		t.Fatal("the stray unlock added a ticket")
	}
	returns(t, "LockNode of another node", func() { l.LockNode("b"); l.UnlockNode("b") })
	l.UnlockNode("a")
}

// review 5, finding 1: a waiter W looked up entry E1, E1 was dropped (RemoveOld, Remove) and a new
// locker Y created and took E2. W's ticket of E1 must not let it in beside Y.
func TestLockNodeStaleEntry(t *testing.T) {
	l := NewNodeLocker()
	e1 := NewNodeLock("a")
	<-e1.writeLock // held: W will wait on it
	l.nodes["a"] = e1
	w := make(chan error, 1)
	go func() { w <- l.LockNode("a") }()
	time.Sleep(50 * time.Millisecond) // W waits on E1
	l.Lock()
	delete(l.nodes, "a") // what RemoveOld or Remove does
	l.Unlock()
	if !l.TryLockNode("a") { // Y: a new entry E2
		t.Fatal("Y could not lock the new entry")
	}
	e1.writeLock <- 1 // E1 is released: W gets its ticket
	select {
	case <-w:
		t.Fatal("W got in beside Y with the ticket of a dropped entry")
	case <-time.After(200 * time.Millisecond):
	}
	returns(t, "Y's UnlockNode", func() { l.UnlockNode("a") })
	select {
	case err := <-w:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("W did not get the lock after Y released it")
	}
	if l.TryLockNode("a") {
		t.Fatal("lock free while W holds it")
	}
	returns(t, "W's UnlockNode", func() { l.UnlockNode("a") })
	if !l.TryLockNode("a") || l.TryLockNode("a") {
		t.Fatal("not exactly one ticket after both unlocked")
	}
	l.UnlockNode("a")
}

// review 5, finding 1: the Delete sequence (unlock, waiter W takes the lock, a later Y waits; entries
// collected by RemoveOld at any time) keeps mutual exclusion and never blocks an unlock
func TestLockNodeWaitersWithRemoveOld(t *testing.T) {
	l := NewNodeLocker()
	var inside, max int32
	var mu sync.Mutex
	enter := func() {
		mu.Lock()
		inside++
		if inside > max {
			max = inside
		}
		mu.Unlock()
		time.Sleep(time.Millisecond)
		mu.Lock()
		inside--
		mu.Unlock()
	}
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				if err := l.LockNode("a"); err != nil {
					t.Error(err)
					return
				}
				enter()
				l.UnlockNode("a")
				l.RemoveOld(0) // collects the entry whenever it is unlocked
			}
		}()
	}
	done := make(chan bool)
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("lockers hang")
	}
	if max != 1 {
		t.Errorf("%d lockers inside at once", max)
	}
}

// review 3, finding 4: LockNode read the map without the mutex while Remove / TryLockNode wrote it
// ("fatal error: concurrent map read and map write", or lock() on a nil entry after a Remove).
func TestLockNodeConcurrentRemove(t *testing.T) {
	l := NewNodeLocker()
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 2000; i++ {
				id := fmt.Sprintf("n%d-%d", g, i%50)
				if err := l.LockNode(id); err != nil {
					t.Error(err)
					return
				}
				l.Remove(id) // what Delete and ExpireNodeFiles defer
				other := fmt.Sprintf("t%d", i%7)
				if l.TryLockNode(other) {
					l.UnlockNode(other)
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestLockNodeWaitsForUnlock(t *testing.T) {
	l := NewNodeLocker()
	if err := l.LockNode("a"); err != nil {
		t.Fatal(err)
	}
	if l.TryLockNode("a") {
		t.Fatal("TryLockNode got a held lock")
	}
	done := make(chan error)
	go func() { done <- l.LockNode("a") }()
	l.UnlockNode("a")
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	l.UnlockNode("a")
	if !l.TryLockNode("a") {
		t.Error("lock not free after unlock")
	}
}
