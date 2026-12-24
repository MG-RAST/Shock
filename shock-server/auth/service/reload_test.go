package service

import (
	"net/netip"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
	e "github.com/MG-RAST/Shock/shock-server/errors"
	"github.com/MG-RAST/Shock/shock-server/logger"
	"github.com/stretchr/testify/assert"
)

func TestMain(m *testing.M) {
	conf.LOG_OUTPUT = "console"
	logger.Initialize()
	os.Exit(m.Run())
}

func works(secret string) bool {
	_, _, err := Auth("Bearer " + secret)
	return err == nil
}

func TestReload(t *testing.T) {
	mockUsers(t)
	a, b := SecretPrefix+"a", SecretPrefix+"b"
	p := writeTokens(t, "gowe "+hashOf(a)+"\n", 0o600)
	assert.NoError(t, Load(p))
	n := 0
	w := &watcher{path: p, changed: func() { n++ }}
	put := func(content string, mode os.FileMode) {
		assert.NoError(t, os.WriteFile(p+".new", []byte(content), mode))
		assert.NoError(t, os.Chmod(p+".new", mode))
		assert.NoError(t, os.Rename(p+".new", p))
	}
	w.check()
	w.check()
	assert.Equal(t, 1, n)
	w.check()
	assert.Equal(t, 1, n, "unchanged")

	// replaced key: not read before the file is the same twice
	put("gowe "+hashOf(b)+"\n", 0o600)
	w.check()
	assert.True(t, works(a) && !works(b))
	w.check()
	assert.True(t, !works(a) && works(b))
	assert.Equal(t, 2, n)
	assert.ErrorIs(t, Used(hashOf(a), netip.MustParseAddr("10.0.0.1")), e.ErrCredentialsRejected, "a cached login of a removed key")

	// broken, readable by others, or missing: keys stay, then recover
	for _, breakIt := range []func(){
		func() { put("gowe zz\n", 0o600) },
		func() { put("gowe "+hashOf(a)+"\n", 0o644) },
		func() { os.Remove(p) },
		func() { put("# nothing\n", 0o600) },
	} {
		before := n
		breakIt()
		w.check()
		w.check()
		assert.Error(t, w.err)
		assert.True(t, works(b) && !works(a))
		assert.Equal(t, before, n)
		put("gowe "+hashOf(b)+"\n", 0o600)
		w.check()
		w.check()
		assert.NoError(t, w.err)
		assert.Equal(t, before+1, n)
	}
}

// TestReloadAfterReadError: a file that could not be read is read again
// although it did not change since.
func TestReloadAfterReadError(t *testing.T) {
	mockUsers(t)
	a, b := SecretPrefix+"a", SecretPrefix+"b"
	p := writeTokens(t, "gowe "+hashOf(a)+"\n", 0o600)
	assert.NoError(t, Load(p))
	w := &watcher{path: p, changed: func() {}}
	w.check()
	w.check()
	os.WriteFile(p, []byte("gowe "+hashOf(b)+" from=10.0.0.1\n"), 0o600)
	var lim, low syscall.Rlimit
	assert.NoError(t, syscall.Getrlimit(syscall.RLIMIT_NOFILE, &lim))
	low = lim
	low.Cur = 0
	assert.NoError(t, syscall.Setrlimit(syscall.RLIMIT_NOFILE, &low))
	w.check()
	w.check()
	err := w.err
	assert.NoError(t, syscall.Setrlimit(syscall.RLIMIT_NOFILE, &lim))
	assert.Error(t, err)
	assert.True(t, works(a))
	w.check()
	assert.NoError(t, w.err)
	assert.True(t, works(b) && !works(a))
	assert.Equal(t, "gowe "+hashOf(b)[:12]+" from=10.0.0.1/32", inForce()[hashOf(b)].String())
}

func TestFrom(t *testing.T) {
	h, free := hashOf(SecretPrefix+"x"), hashOf(SecretPrefix+"y")
	for _, bad := range []string{"from=", "from=host.example.org", "from=10.0.0.1,", "from=10.0.0.0/33", "from=::ffff:10.0.0.1", "from=fe80::1%eth0", "to=10.0.0.1"} {
		assert.Error(t, Load(writeTokens(t, "gowe "+h+" "+bad+"\n", 0o600)), bad)
	}
	assert.NoError(t, Load(writeTokens(t, "gowe "+h+" from=10.0.0.1,10.7.1.9/16,2001:db8::/32\ngowe "+free+"\n", 0o600)))
	for a, want := range map[string]bool{"10.0.0.1": true, "10.0.0.2": false, "10.7.200.1": true, "2001:db8::5": true, "2001:db9::5": false, "127.0.0.1": false} {
		assert.Equal(t, want, Used(h, netip.MustParseAddr(a)) == nil, a)
		assert.NoError(t, Used(free, netip.MustParseAddr(a)))
	}
	assert.Error(t, Used(h, netip.Addr{}), "unknown address")
	l := Keys()
	assert.Len(t, l, 2)
	for _, k := range l {
		assert.Equal(t, "gowe", k.Name)
		assert.NotNil(t, k.LastUsed)
		if k.Key == h[:12] {
			assert.Equal(t, []string{"10.0.0.1/32", "10.7.0.0/16", "2001:db8::/32"}, k.From)
			assert.Len(t, k.Addresses, 3, "refused uses are not recorded")
		}
	}
}

func TestAddressesAreLimited(t *testing.T) {
	h := hashOf(SecretPrefix + "z")
	assert.NoError(t, Load(writeTokens(t, "gowe "+h+"\n", 0o600)))
	a := netip.MustParseAddr("10.0.0.0")
	for i := 0; i < maxAddresses+5; i++ {
		a = a.Next()
		assert.NoError(t, Used(h, a))
		time.Sleep(time.Microsecond)
	}
	l := Keys()[0].Addresses
	assert.Len(t, l, maxAddresses)
	assert.Equal(t, a.String(), l[0].Address)
	assert.Equal(t, "10.0.0.6", l[maxAddresses-1].Address)
}
