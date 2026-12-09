// Package auth implements http request authentication
package auth

import (
	"errors"
	"fmt"
	"time"

	"github.com/MG-RAST/Shock/shock-server/auth/basic"
	"github.com/MG-RAST/Shock/shock-server/auth/bvbrc"
	"github.com/MG-RAST/Shock/shock-server/auth/globus"
	"github.com/MG-RAST/Shock/shock-server/auth/oauth"
	"github.com/MG-RAST/Shock/shock-server/auth/service"
	"github.com/MG-RAST/Shock/shock-server/conf"
	e "github.com/MG-RAST/Shock/shock-server/errors"
	"github.com/MG-RAST/Shock/shock-server/logger"
	"github.com/MG-RAST/Shock/shock-server/user"
)

// authCache is a
var authCache cache

// authMethod returns the user for a header and, if the credential expires,
// when (zero time = no expiry of its own).
type authMethod func(string) (*user.User, time.Time, error)

var authMethods []authMethod

// noExpiry adapts a method whose credentials carry no expiry.
func noExpiry(f func(string) (*user.User, error)) authMethod {
	return func(h string) (*user.User, time.Time, error) {
		u, err := f(h)
		return u, time.Time{}, err
	}
}

// Initialize _
func Initialize() error {
	authCache = cache{m: make(map[string]cacheValue)}
	authMethods = []authMethod{}
	if conf.AUTH_SERVICE_TOKENS_FILE != "" {
		if err := service.Load(conf.AUTH_SERVICE_TOKENS_FILE); err != nil {
			return err
		}
		authMethods = append(authMethods, service.Auth)
	}
	if conf.AUTH_BVBRC {
		authMethods = append(authMethods, bvbrc.Auth)
	}
	if len(conf.AUTH_OAUTH) > 0 {
		authMethods = append(authMethods, noExpiry(oauth.Auth))
	}
	if conf.AUTH_GLOBUS_TOKEN_URL != "" && conf.AUTH_GLOBUS_PROFILE_URL != "" {
		authMethods = append(authMethods, noExpiry(globus.Auth))
	}

	if conf.AUTH_BASIC {
		authMethods = append(authMethods, noExpiry(basic.Auth))
	}
	return nil
}

// Classes of authentication errors returned by Authenticate (test with
// errors.Is). A header that no method recognises gives e.InvalidAuth.
var (
	// ErrUnavailable: the credential could not be checked (token server,
	// key server or MongoDB failed); the client may retry.
	ErrUnavailable = e.ErrAuthUnavailable
	// ErrInvalidCredentials: the credential was checked and rejected.
	ErrInvalidCredentials = e.ErrInvalidCredentials
)

// Authenticate returns the user for header. If no method accepts it, the
// error is ErrInvalidCredentials when a method that owns the credential's
// format rejected it (even if another method was unavailable), else
// ErrUnavailable when a method could not check it, else
// ErrInvalidCredentials when a method rejected it, else e.InvalidAuth.
func Authenticate(header string) (u *user.User, err error) {
	u = authCache.lookup(header)
	if u != nil {
		return
	}

	rejected, unavailable, badCredentials := false, false, false
	for _, auth := range authMethods {
		var expires time.Time
		u, expires, err = auth(header)
		if err == nil && u == nil {
			// a failure, never an anonymous request
			err = fmt.Errorf("%w: auth method returned no user", e.ErrAuthUnavailable)
		}
		if err != nil {

			if conf.DEBUG_AUTH && len(authMethods) == 1 {
				err = fmt.Errorf("(Authenticate) authMethod returned: %w", err)
				return nil, err
			}

			switch {
			case errors.Is(err, e.ErrCredentialsRejected):
				rejected = true
			case errors.Is(err, e.ErrInvalidCredentials) || err.Error() == e.InvalidCredentials:
				badCredentials = true
			case errors.Is(err, e.ErrAuthUnavailable):
				unavailable = true
			}
			// log actual error, return consistant invalid auth to user
			logger.Error("Err@auth.Authenticate: " + err.Error())
			continue
		}

		authCache.add(header, u, expires)
		return

	}

	switch {
	case rejected:
		err = e.ErrInvalidCredentials
	case unavailable:
		err = e.ErrAuthUnavailable
	case badCredentials:
		err = e.ErrInvalidCredentials
	default:
		err = errors.New(e.InvalidAuth)
	}
	if conf.DEBUG_AUTH {
		err = fmt.Errorf("(Authenticate) No authMethod matched (count: %d): %w", len(authMethods), err)
	}
	return nil, err
}
