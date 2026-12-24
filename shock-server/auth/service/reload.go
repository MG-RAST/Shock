package service

import (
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
	// seen is the file at the last check, loaded the one last read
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

// check reads the file if it changed and was the same at the check before,
// so that a file that is being written is not read half finished.
func (w *watcher) check() {
	fi, err := os.Stat(w.path)
	if err != nil {
		if w.err == nil {
			logger.Error("service keys: the tokens file cannot be read, the keys in force stay valid: " + err.Error())
		}
		w.err, w.seen, w.loaded = err, nil, nil
		return
	}
	settled := same(fi, w.seen)
	w.seen = fi
	if !settled || same(fi, w.loaded) {
		return
	}
	w.loaded = fi
	before := inForce()
	if w.err = Load(w.path); w.err != nil {
		logger.Error("service keys: the changed tokens file is not used, the keys in force stay valid: " + w.err.Error())
		return
	}
	after := inForce()
	for h, k := range before {
		if _, ok := after[h]; !ok {
			logger.Infof("service key removed: %s %s", k.name, k.id())
		}
	}
	for h, k := range after {
		if _, ok := before[h]; !ok {
			logger.Infof("service key added: %s %s", k.name, k.id())
		}
	}
	w.changed()
}

// Watch reads the tokens file again whenever it changes and saves the uses of
// the keys. It calls changed after new keys came into force, and never returns.
func Watch(path string, changed func()) {
	w := &watcher{path: path, changed: changed}
	saved := time.Now()
	for {
		// the first check comes at once: the file may have changed since Load
		w.check()
		if time.Since(saved) >= saveInterval {
			saved = time.Now()
			saveUsage()
			if w.err != nil {
				logger.Error("service keys: the tokens file is still not usable, the keys in force stay valid: " + w.err.Error())
			}
		}
		time.Sleep(checkInterval)
	}
}
