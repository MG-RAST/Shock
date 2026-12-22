package auth

import (
	"sync"
	"time"

	e "github.com/MG-RAST/Shock/shock-server/errors"
)

// rejectedTTL is how long a header that was checked and refused is refused
// again without asking the auth methods.
const rejectedTTL = 30 * time.Second

// rejectedMaxEntries limits the remembered refusals; when that many are
// current, a further refused header is not remembered.
const rejectedMaxEntries = 10000

// maxAuthChecks is the number of headers that may be checked by the auth
// methods at the same time (a check can be a call to a token server). A
// header beyond that is not checked: Authenticate returns ErrUnavailable.
const maxAuthChecks = 64

// rejectedCache remembers, by cacheKey, headers that the auth methods
// refused (never ones they could not check), so that a client repeating a
// bad header does not cause a new check, with its calls to a token server
// and its log lines, every time.
type rejectedCache struct {
	sync.Mutex
	m map[string]rejectedValue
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
		for k, v := range c.m {
			if !now.Before(v.until) {
				delete(c.m, k)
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

var (
	authRejected rejectedCache
	authChecks   = make(chan struct{}, maxAuthChecks)
)

// errTooManyChecks is returned when maxAuthChecks headers are being checked.
var errTooManyChecks = e.ErrAuthUnavailable
