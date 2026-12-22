package auth

import (
	"fmt"
	"sync"
	"time"

	e "github.com/MG-RAST/Shock/shock-server/errors"
	"github.com/MG-RAST/Shock/shock-server/user"
)

// rejectedTTL is how long a header that was checked and refused is refused
// again without asking the auth methods.
const rejectedTTL = 30 * time.Second

// rejectedMaxEntries limits the remembered refusals; when that many are
// current, a further refused header is not remembered.
const rejectedMaxEntries = 10000

// maxRemoteChecks is the number of headers that may be checked at the same
// time by the methods that ask a remote server (oauth, globus). A further
// one waits up to remoteCheckWait for a place and is then not checked: the
// method returns e.ErrAuthUnavailable. Methods that check locally are not
// limited, so they keep working while a token server is slow.
const maxRemoteChecks = 64

var remoteCheckWait = 5 * time.Second

var remoteChecks = make(chan struct{}, maxRemoteChecks)

// remote wraps a method that asks a remote server.
func remote(f authMethod) authMethod {
	return func(h string) (*user.User, time.Time, error) {
		select {
		case remoteChecks <- struct{}{}:
		default:
			t := time.NewTimer(remoteCheckWait)
			defer t.Stop()
			select {
			case remoteChecks <- struct{}{}:
			case <-t.C:
				return nil, time.Time{}, fmt.Errorf("%w: too many logins are being checked", e.ErrAuthUnavailable)
			}
		}
		defer func() { <-remoteChecks }()
		return f(h)
	}
}

// rejectedCache remembers, by cacheKey, headers that the auth methods
// refused (never ones they could not check), so that a client repeating a
// bad header does not cause a new check, with its calls to a token server
// and its log lines, every time.
type rejectedCache struct {
	sync.Mutex
	m         map[string]rejectedValue
	lastSweep time.Time
}

type rejectedValue struct {
	until time.Time
	err   error
}

// lookup returns the error header was refused with, or nil.
func (c *rejectedCache) lookup(header string) error {
	k := cacheKey(header)
	c.Lock()
	defer c.Unlock()
	v, ok := c.m[k]
	if !ok {
		return nil
	}
	if !time.Now().Before(v.until) {
		delete(c.m, k)
		return nil
	}
	return v.err
}

func (c *rejectedCache) add(header string, err error) {
	now := time.Now()
	c.Lock()
	defer c.Unlock()
	if c.m == nil {
		c.m = make(map[string]rejectedValue)
	}
	if len(c.m) >= rejectedMaxEntries {
		// a full cache is searched for expired entries once a second at
		// most, so a flood of bad headers does not pay for it each time
		if now.Sub(c.lastSweep) >= time.Second {
			c.lastSweep = now
			for k, v := range c.m {
				if !now.Before(v.until) {
					delete(c.m, k)
				}
			}
		}
		if len(c.m) >= rejectedMaxEntries {
			return
		}
	}
	c.m[cacheKey(header)] = rejectedValue{until: now.Add(rejectedTTL), err: err}
}

func (c *rejectedCache) reset() {
	c.Lock()
	c.m = nil
	c.Unlock()
}

var authRejected rejectedCache
