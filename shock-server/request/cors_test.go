package request

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/stretchr/testify/assert"
)

func TestSetCORSHeaders(t *testing.T) {
	saved := conf.CORS_ORIGINS
	t.Cleanup(func() { conf.CORS_ORIGINS = saved })

	tests := []struct {
		origins, origin string
		allowed         bool
		vary            bool
	}{
		{"", "", false, false},
		{"", "https://app.example.org", false, false},
		{"https://app.example.org", "", false, true},
		{"https://app.example.org", "https://app.example.org", true, true},
		{"https://a.example.org, https://app.example.org", "https://app.example.org", true, true},
		{"https://app.example.org", "https://app.example.org.evil.test", false, true},
		{"https://app.example.org", "http://app.example.org", false, true},
		{"https://app.example.org", "https://APP.example.org", false, true},
		{"https://app.example.org", "null", false, true},
		{"*", "https://app.example.org", false, true},
		{"*", "*", false, true},
	}
	for _, tt := range tests {
		conf.CORS_ORIGINS = tt.origins
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, "/node", nil)
		if tt.origin != "" {
			r.Header.Set("Origin", tt.origin)
		}
		got := SetCORSHeaders(w, r)
		h := w.Header()
		assert.Equal(t, tt.allowed, got, "origins=%q origin=%q", tt.origins, tt.origin)
		if tt.allowed {
			assert.Equal(t, tt.origin, h.Get("Access-Control-Allow-Origin"))
			assert.Equal(t, "Authorization, Link-Authorization", h.Get("Access-Control-Allow-Headers"))
			assert.Equal(t, "POST, GET, PUT, DELETE, OPTIONS", h.Get("Access-Control-Allow-Methods"))
		} else {
			for k := range h {
				assert.NotContains(t, k, "Access-Control", "origins=%q origin=%q", tt.origins, tt.origin)
			}
		}
		if tt.vary {
			assert.Equal(t, []string{"Origin"}, h.Values("Vary"), "origins=%q origin=%q", tt.origins, tt.origin)
		} else {
			assert.Empty(t, h.Values("Vary"), "origins=%q origin=%q", tt.origins, tt.origin)
		}
	}
}

// TestLogURI checks that the access log hides the id of /preauth/ requests.
func TestLogURI(t *testing.T) {
	for _, c := range []struct{ target, want string }{
		{"/preauth/abc123", "/preauth/<redacted>"},
		{"/preauth/abc123?download", "/preauth/<redacted>?download"},
		{"/%70reauth/abc123", "/preauth/<redacted>"},
		{"/preauth/", "/preauth/<redacted>"},
		{"/node/abc?download_url", "/node/abc?download_url"},
		{"/preauthx/abc", "/preauthx/abc"},
	} {
		r := httptest.NewRequest("GET", c.target, nil)
		if got := LogURI(r); got != c.want {
			t.Errorf("LogURI(%q) = %q, want %q", c.target, got, c.want)
		}
	}
}
