// Package basic implements basic auth decoding and
// self contained user authentication
package basic

import (
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/db"
	e "github.com/MG-RAST/Shock/shock-server/errors"
	"github.com/MG-RAST/Shock/shock-server/user"
)

// Variables for testing
var (
	MockFindByUsernamePassword func(username, password string) (*user.User, error)
	MockAuth                   func(header string) (*user.User, error)
)

// DecodeHeader takes the request authorization header and returns
// username and password if it is correctly encoded: base64 of
// "username:password", split at the first ':' (RFC 7617; the password may
// contain ':'). Standard base64 is tried first, then the URL-safe alphabet
// ('-' and '_' instead of '+' and '/'), which clients used before.
func DecodeHeader(header string) (username string, password string, err error) {
	headerArray := strings.Split(header, " ")
	if len(headerArray) != 2 {
		if conf.DEBUG_AUTH {
			err = errors.New("(basic/DecodeHeader) len(headerArray) != 2")
			return
		}
		err = errors.New(e.InvalidAuth)
		return
	}
	bearer := headerArray[0]
	token := headerArray[1]
	if strings.ToLower(bearer) == "basic" {

		var val []byte
		val, err = base64.StdEncoding.DecodeString(token)
		if err != nil {
			val, err = base64.URLEncoding.DecodeString(token)
		}
		if err != nil {
			if conf.DEBUG_AUTH {
				err = errors.New("(basic/DecodeHeader) " + err.Error())
				return
			}
			return "", "", errors.New(e.InvalidAuth)
		}

		var found bool
		username, password, found = strings.Cut(string(val), ":")
		if !found {
			username = ""
			if conf.DEBUG_AUTH {
				err = errors.New("(basic/DecodeHeader) no ':' in credentials")
				return
			}
			err = errors.New(e.InvalidAuth)
			return
		}
		return
	}

	if conf.DEBUG_AUTH {
		err = errors.New("(basic/DecodeHeader) bearer \"basic\" is missing")
		return
	}
	err = errors.New(e.InvalidAuth)
	return

}

// Auth takes the request authorization header and returns
// user
func Auth(header string) (u *user.User, err error) {
	// Use mock if provided
	if MockAuth != nil {
		return MockAuth(header)
	}

	//fmt.Printf("auth: %s\n", header)
	username, password, err := DecodeHeader(header)
	if err != nil {
		if conf.DEBUG_AUTH {
			err = fmt.Errorf("(Basic/Auth) DecodeHeader returned: %s", err.Error())
		}
		return
	}
	//fmt.Printf("auth: %s %s\n", username, password)

	// Use mock if provided
	if MockFindByUsernamePassword != nil {
		u, err = MockFindByUsernamePassword(username, password)
	} else {
		u, err = user.FindByUsernamePassword(username, password)
	}
	if err != nil {
		// well-formed header, but no user matches the username and password
		if db.IsNotFound(err) {
			if conf.AUTH_GLOBUS_TOKEN_URL != "" && conf.AUTH_GLOBUS_PROFILE_URL != "" {
				// globus also takes Basic headers: the user may exist
				// only there, so this rejection must not win over a
				// globus outage
				return nil, e.ErrInvalidCredentials
			}
			return nil, e.ErrCredentialsRejected
		}
		if conf.DEBUG_AUTH {
			return nil, fmt.Errorf("(Basic/Auth) user.FindByUsernamePassword returned: %w: %s", e.ErrAuthUnavailable, err.Error())
		}
		return nil, fmt.Errorf("(basic) MongoDB: %w: %s", e.ErrAuthUnavailable, err.Error())
	}
	return
}
