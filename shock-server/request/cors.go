package request

import (
	"net/http"
	"strings"

	"github.com/MG-RAST/Shock/shock-server/conf"
)

// SetCORSHeaders adds the CORS response headers for r. They are only sent
// when the request Origin exactly matches an entry of [Address] cors_origins:
// the origin is echoed (never "*") together with the allowed methods and
// request headers. While cors_origins is set, every response carries
// "Vary: Origin". It reports whether the origin was allowed.
func SetCORSHeaders(w http.ResponseWriter, r *http.Request) bool {
	if conf.CORS_ORIGINS == "" {
		return false
	}
	h := w.Header()
	h.Add("Vary", "Origin")
	origin := r.Header.Get("Origin")
	if origin == "" || origin == "*" {
		return false
	}
	for _, allowed := range strings.Split(conf.CORS_ORIGINS, ",") {
		if strings.TrimSpace(allowed) == origin {
			h.Set("Access-Control-Allow-Origin", origin)
			h.Set("Access-Control-Allow-Headers", "Authorization")
			if conf.AUTH_ACCOUNT_LINKS {
				h.Set("Access-Control-Allow-Headers", "Authorization, Link-Authorization")
			}
			h.Set("Access-Control-Allow-Methods", "POST, GET, PUT, DELETE, OPTIONS")
			return true
		}
	}
	return false
}
