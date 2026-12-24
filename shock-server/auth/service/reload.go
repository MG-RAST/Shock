package service

import (
	"errors"
	"io/fs"
	"net/netip"
	"os"
	"strings"
	"time"

	"github.com/MG-RAST/Shock/shock-server/logger"
)

const (
	// checkInterval is how often the tokens file is checked for a change.
	checkInterval = 10 * time.Second
	// saveInterval is how often key uses are saved and an error in the
	// tokens file is logged again.
	saveInterval = time.Minute
)

// trustedProxies is set at startup.
var trustedProxies []netip.Prefix

// SetTrustedProxies sets the proxies from a comma-separated list.
func SetTrustedProxies(list string) (err error) {
	trustedProxies = nil
	if list = strings.ReplaceAll(list, " ", ""); list != "" {
		trustedProxies, err = parseNetworks(list)
	}
	return
}

// TrustedProxy reports whether a is one of the trusted proxies.
func TrustedProxy(a netip.Addr) bool { return contains(trustedProxies, a) }

// watcher follows changes of the tokens file.
type watcher struct {
	path string
	// changed is called after new keys came into force
	changed func()
	// seen is the file at the last check, loaded the one now in force
	seen, loaded fs.FileInfo
	err          error // of the last read
}

// same reports whether a and b are the same unchanged file.
func same(a, b fs.FileInfo) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return os.SameFile(a, b) && a.ModTime().Equal(b.ModTime()) && a.Size() == b.Size() && a.Mode() == b.Mode()
}

// fail keeps the keys in force. The error is logged when it is a new one;
// Watch repeats it every saveInterval.
func (w *watcher) fail(err error) {
	if w.err == nil || w.err.Error() != err.Error() {
		logger.Error("service keys: the tokens file is not used, the keys in force stay valid: " + err.Error())
	}
	w.err = err
}

// check reads the file if it is not the one in force and was the same at the
// check before, so that a file that is being written is not read half
// finished. After an error it is read again at every check, since the cause
// may be gone without a change of the file.
func (w *watcher) check() {
	fi, err := os.Stat(w.path)
	if err != nil {
		w.seen, w.loaded = nil, nil
		w.fail(err)
		return
	}
	settled := same(fi, w.seen)
	w.seen = fi
	if !settled || same(fi, w.loaded) {
		return
	}
	after, err := read(w.path)
	before := inForce()
	if err == nil && len(after) == 0 && len(before) > 0 {
		err = errors.New("it has no keys")
	}
	if err != nil {
		w.fail(err)
		return
	}
	keys.Store(&after)
	w.loaded, w.err = fi, nil
	for h, k := range before {
		if _, ok := after[h]; !ok {
			logger.Infof("service key removed: %s", k)
		}
	}
	for h, k := range after {
		if old, ok := before[h]; !ok {
			logger.Infof("service key added: %s", k)
		} else if old.String() != k.String() {
			logger.Infof("service key changed: %s, was: %s", k, old)
		}
	}
	w.changed()
}

// Watch reads the tokens file again whenever it changes. It calls changed
// after new keys came into force, and never returns.
func Watch(path string, changed func()) {
	w := &watcher{path: path, changed: changed}
	logged := time.Now()
	for {
		// the first check comes at once: the file may have changed since Load
		w.check()
		if w.err == nil {
			logged = time.Now()
		} else if time.Since(logged) >= saveInterval {
			logged = time.Now()
			logger.Error("service keys: the tokens file is still not used, the keys in force stay valid: " + w.err.Error())
		}
		time.Sleep(checkInterval)
	}
}
