package locker

import (
	"fmt"
	"sync"
	"testing"
)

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
