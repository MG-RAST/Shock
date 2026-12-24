package request

import (
	"net/http/httptest"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/auth/service"
	"github.com/stretchr/testify/assert"
)

func TestClientAddr(t *testing.T) {
	t.Cleanup(func() { service.SetTrustedProxies("") })
	assert.Error(t, service.SetTrustedProxies("proxy.example.org"))
	assert.NoError(t, service.SetTrustedProxies("127.0.0.1, 10.9.0.0/16"))
	for _, c := range []struct {
		remote string
		fwd    []string
		want   string
	}{
		{"10.0.0.5:1234", nil, "10.0.0.5"},
		{"10.0.0.5:1234", []string{"10.1.1.1"}, "10.0.0.5"}, // not a proxy: header ignored
		{"[::ffff:10.0.0.5]:1", nil, "10.0.0.5"},
		{"127.0.0.1:1", nil, "127.0.0.1"},
		{"127.0.0.1:1", []string{"1.1.1.1, 10.2.2.2"}, "10.2.2.2"}, // the client's own entry comes first
		{"10.9.3.3:1", []string{"1.1.1.1", "2.2.2.2,10.2.2.2 "}, "10.2.2.2"},
		{"127.0.0.1:1", []string{"10.2.2.2,junk"}, "invalid IP"},
		{"127.0.0.1:1", []string{""}, "invalid IP"},
		{"pipe", nil, "invalid IP"},
	} {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = c.remote
		for _, f := range c.fwd {
			r.Header.Add("X-Forwarded-For", f)
		}
		assert.Equal(t, c.want, clientAddr(r).String(), c)
	}
}
