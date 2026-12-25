// Package auth implements http request authentication
package auth

import (
	"errors"
	"fmt"
	"time"

	"github.com/MG-RAST/Shock/shock-server/auth/apikey"
	"github.com/MG-RAST/Shock/shock-server/auth/basic"
	"github.com/MG-RAST/Shock/shock-server/auth/bvbrc"
	"github.com/MG-RAST/Shock/shock-server/auth/globus"
	"github.com/MG-RAST/Shock/shock-server/auth/oauth"
	"github.com/MG-RAST/Shock/shock-server/auth/oidc"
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

// errOwnerUnavailable marks an error of a method wrapped with exclusive: the
// credential is that method's, but it could not be checked.
var errOwnerUnavailable = errors.New("credential could not be checked by the method that owns its format")

// exclusive wraps a method that recognises its own credentials by their
// shape (a service secret's prefix, a token signed by a pinned BV-BRC
// issuer). When such a method cannot check a credential, Authenticate asks
// no other method, so the credential is not sent to another provider.
func exclusive(f authMethod) authMethod {
	return func(h string) (*user.User, time.Time, error) {
		u, expires, err := f(h)
		if err != nil && errors.Is(err, e.ErrAuthUnavailable) {
			err = fmt.Errorf("%w: %w", errOwnerUnavailable, err)
		}
		return u, expires, err
	}
}

// realmGuard wraps every method but oidc: names in the realm of an oidc
// provider ("<sub>@google") belong to that provider, so nobody else may log
// in such a user.
func realmGuard(f authMethod) authMethod {
	return func(h string) (*user.User, time.Time, error) {
		u, expires, err := f(h)
		if err == nil && u != nil && oidc.OwnsRealm(u.Username) {
			logger.Error("Err@auth: a login as " + u.Username + " did not come from its oidc provider")
			return nil, time.Time{}, e.ErrCredentialsRejected
		}
		return u, expires, err
	}
}

func oidcAuth(h string) (*user.User, time.Time, error) {
	return oidc.Auth(h, conf.AUTH_OIDC_SIGNUP)
}

// Initialize _
func Initialize() error {
	authCache = cache{m: make(map[string]cacheValue)}
	authRejected.reset()
	authMethods = []authMethod{}
	if err := service.SetTrustedProxies(conf.AUTH_TRUSTED_PROXIES); err != nil {
		return fmt.Errorf("[Auth] trusted_proxies: %w", err)
	}
	if conf.AUTH_SERVICE_TOKENS_FILE != "" {
		if err := service.Load(conf.AUTH_SERVICE_TOKENS_FILE); err != nil {
			return err
		}
		authMethods = append(authMethods, exclusive(service.Auth))
	}
	if conf.AUTH_API_KEYS {
		if err := apikey.Initialize(); err != nil {
			return err
		}
		authMethods = append(authMethods, exclusive(apikey.Auth))
	}
	if conf.AUTH_BVBRC {
		if err := bvbrc.SetIssuers(conf.AUTH_BVBRC_ISSUERS); err != nil {
			return err
		}
		authMethods = append(authMethods, exclusive(realmGuard(bvbrc.Auth)))
	}
	if err := oidc.Configure(conf.AUTH_OIDC_PROVIDERS); err != nil {
		return err
	}
	if oidc.Enabled() {
		authMethods = append(authMethods, exclusive(oidcAuth))
	}
	if len(conf.AUTH_OAUTH) > 0 {
		authMethods = append(authMethods, remote(realmGuard(noExpiry(oauth.Auth))))
	}
	if conf.AUTH_GLOBUS_TOKEN_URL != "" && conf.AUTH_GLOBUS_PROFILE_URL != "" {
		authMethods = append(authMethods, remote(realmGuard(noExpiry(globus.Auth))))
	}

	if conf.AUTH_BASIC {
		authMethods = append(authMethods, realmGuard(noExpiry(basic.Auth)))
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

// Authenticate returns the user for header. Methods are asked in order; once
// the method that owns the credential's format has rejected it
// (e.ErrCredentialsRejected) or, for a method wrapped with exclusive, could
// not check it, no further method is asked. If no method accepts it, the
// error is ErrInvalidCredentials when a method that owns the credential's
// format rejected it (even if another method was unavailable), else
// ErrUnavailable when a method could not check it, else
// ErrInvalidCredentials when a method rejected it, else e.InvalidAuth.
// Successful logins are cached; a header that was refused (not one that
// could not be checked) is refused again for rejectedTTL without asking the
// methods. Methods that ask a remote server are wrapped with remote.
func Authenticate(header string) (u *user.User, err error) {
	u = authCache.lookup(header)
	if u != nil {
		return
	}
	if err = authRejected.lookup(header); err != nil {
		return nil, err
	}

	if !conf.AUTH_API_KEYS && apikey.IsKey(header) {
		// a key made before the option was switched off is not sent to a
		// remote token server
		return nil, ErrInvalidCredentials
	}

	generation := authCache.currentGeneration()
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
			if rejected || errors.Is(err, errOwnerUnavailable) {
				// the credential belongs to this method; do not pass
				// it on to another one
				break
			}
			continue
		}

		if conf.AUTH_ACCOUNT_LINKS {
			if err = u.ResolveLinks(); err != nil {
				logger.Error("Err@auth.Authenticate: account links: " + err.Error())
				return nil, fmt.Errorf("%w: account links: %w", e.ErrAuthUnavailable, err)
			}
		}
		authCache.addAt(generation, header, u, expires)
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
	if rejected || !unavailable {
		authRejected.add(header, err)
	}
	return nil, err
}

// MainLogin checks the credential of an account that another login is to be
// linked to. It accepts only a person's own BV-BRC or oidc credential, asks no
// cache, and returns exactly the login it names, without the accounts linked
// to it. The errors are those of Authenticate.
func MainLogin(header string) (*user.User, error) {
	u, _, err := oidcAuth(header)
	if errors.Is(err, oidc.ErrNotOIDC) && conf.AUTH_BVBRC {
		u, _, err = realmGuard(bvbrc.Auth)(header)
	}
	if errors.Is(err, oidc.ErrNotOIDC) || errors.Is(err, bvbrc.ErrNotBVBRC) {
		return nil, ErrInvalidCredentials
	}
	return u, err
}

// ErrNotFresh: see oidc.ErrNotFresh.
var ErrNotFresh = oidc.ErrNotFresh

// LoginToLink checks the credential of a login that is to be linked to an
// account. Only an oidc token of a login just made is accepted: a BV-BRC
// token is valid for weeks and passes through other services, and whoever
// held one could make its user's account a part of their own.
func LoginToLink(header string) (*user.User, error) {
	u, err := oidc.FreshLogin(header)
	if errors.Is(err, oidc.ErrNotOIDC) {
		return nil, ErrInvalidCredentials
	}
	return u, err
}

// ForgetKey drops the remembered login of a personal API key that was revoked.
func ForgetKey(hash string) {
	authCache.dropKey(hash)
}

// ForgetLogins drops all remembered logins and refusals. It is called when
// accounts were linked or unlinked, so that the change applies at once.
func ForgetLogins() {
	authCache.clear()
	authRejected.reset()
}
