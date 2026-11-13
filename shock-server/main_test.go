package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/logger"
)

func TestMain(m *testing.M) {
	// the request logger needs the package logger; with an empty
	// LOG_OUTPUT the messages are discarded
	logger.Initialize()
	os.Exit(m.Run())
}

// TestPprofAddr checks that the pprof listener is only started with [Debug] pprof=true.
func TestPprofAddr(t *testing.T) {
	saved, savedIP := conf.DEBUG_PPROF, conf.API_IP
	t.Cleanup(func() { conf.DEBUG_PPROF, conf.API_IP = saved, savedIP })
	conf.API_IP = "127.0.0.1"

	conf.DEBUG_PPROF = false
	if got := pprofAddr(); got != "" {
		t.Errorf("pprof off: got address %q, want none", got)
	}
	conf.DEBUG_PPROF = true
	if got := pprofAddr(); got != "127.0.0.1:6060" {
		t.Errorf("pprof on: got address %q, want 127.0.0.1:6060", got)
	}
}

// TestPprofNotOnAPIRouter checks that the pprof endpoints are served by the
// pprof handler only, never by the API router.
func TestPprofNotOnAPIRouter(t *testing.T) {
	saved := conf.DEBUG_PPROF
	t.Cleanup(func() { conf.DEBUG_PPROF = saved })
	for _, on := range []bool{false, true} {
		conf.DEBUG_PPROF = on
		router := newRouter()
		for _, path := range []string{"/debug/pprof/", "/debug/pprof/cmdline", "/debug/pprof/heap"} {
			w := httptest.NewRecorder()
			router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
			if w.Code != http.StatusBadRequest {
				t.Errorf("pprof=%v: API router GET %s = %d, want %d", on, path, w.Code, http.StatusBadRequest)
			}
		}
	}

	w := httptest.NewRecorder()
	pprofHandler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/debug/pprof/cmdline", nil))
	if w.Code != http.StatusOK {
		t.Errorf("pprof handler GET /debug/pprof/cmdline = %d, want 200", w.Code)
	}
}

// TestLockerRequiresAuth checks that the lock status endpoints refuse
// requests without auth (admin access is covered by the integration tests).
func TestLockerRequiresAuth(t *testing.T) {
	router := newRouter()
	for _, path := range []string{"/locker", "/locked/node", "/locked/file", "/locked/index"} {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusUnauthorized {
			t.Errorf("GET %s without auth = %d, want 401", path, w.Code)
		}
		if strings.Contains(w.Body.String(), `"data":[`) {
			t.Errorf("GET %s without auth returned data: %s", path, w.Body.String())
		}
	}
}

// TestCORSMiddleware checks the CORS headers of normal and OPTIONS requests
// through the API router.
func TestCORSMiddleware(t *testing.T) {
	saved := conf.CORS_ORIGINS
	t.Cleanup(func() { conf.CORS_ORIGINS = saved })
	router := newRouter()
	do := func(method, origin string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(method, "/node/", nil)
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		router.ServeHTTP(w, r)
		return w
	}

	conf.CORS_ORIGINS = ""
	for _, method := range []string{http.MethodOptions, http.MethodGet} {
		w := do(method, "https://app.example.org")
		for k := range w.Header() {
			if strings.HasPrefix(k, "Access-Control") || k == "Vary" {
				t.Errorf("%s with empty cors_origins: unexpected header %s", method, k)
			}
		}
	}
	if w := do(http.MethodOptions, ""); w.Code != http.StatusOK {
		t.Errorf("OPTIONS = %d, want 200", w.Code)
	}

	conf.CORS_ORIGINS = "https://app.example.org"
	for _, method := range []string{http.MethodOptions, http.MethodGet} {
		w := do(method, "https://app.example.org")
		if got := w.Header().Get("Access-Control-Allow-Origin"); got != "https://app.example.org" {
			t.Errorf("%s allowed origin: Access-Control-Allow-Origin = %q", method, got)
		}
		if got := w.Header().Get("Vary"); got != "Origin" {
			t.Errorf("%s allowed origin: Vary = %q", method, got)
		}
		w = do(method, "https://other.example.org")
		if got := w.Header().Get("Access-Control-Allow-Origin"); got != "" {
			t.Errorf("%s other origin: Access-Control-Allow-Origin = %q", method, got)
		}
	}
	if w := do(http.MethodOptions, "https://other.example.org"); w.Code != http.StatusOK {
		t.Errorf("OPTIONS other origin = %d, want 200", w.Code)
	}
}
