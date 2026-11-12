package shock

import (
	"net/url"
	"testing"
)

func TestBuildURL(t *testing.T) {
	q := url.Values{"download": {""}}
	for _, tc := range []struct {
		base, path string
		query      url.Values
		want       string
	}{
		{"https://host", "/node", nil, "https://host/node"},
		{"https://host/", "/node", nil, "https://host/node"},
		{"https://host/shock-api", "/node", nil, "https://host/shock-api/node"},
		{"https://host/shock-api/", "/node/abc", q, "https://host/shock-api/node/abc?download="},
		{"http://host:7445/a/b", "/", nil, "http://host:7445/a/b/"},
	} {
		if got := New(tc.base).buildURL(tc.path, tc.query); got != tc.want {
			t.Errorf("buildURL(%q, %q) = %q, want %q", tc.base, tc.path, got, tc.want)
		}
	}
}
