// Package globus implements MG-RAST OAuth authentication
package oauth

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/MG-RAST/Shock/shock-server/util"
	"io/ioutil"
	"net/http"
	"strings"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
	e "github.com/MG-RAST/Shock/shock-server/errors"
	"github.com/MG-RAST/Shock/shock-server/user"
)

// Variables for testing
var (
	MockAuth func(header string) (*user.User, error)
)

// httpClient sends the token validation requests. Certificates are verified
// with the system roots; a request gives up after 10 seconds, so an
// unreachable token server gives "unavailable" instead of hanging. Tests
// replace it.
var httpClient = &http.Client{Timeout: 10 * time.Second}

type credentials struct {
	Uname string `json:"login"`
	Name  string `json:"name"`
	Fname string `json:"firstname"`
	Lname string `json:"lastname"`
	Email string `json:"email"`
}

func authHeaderType(header string) string {
	tmp := strings.Split(header, " ")
	if len(tmp) > 1 {
		return strings.ToLower(tmp[0])
	}
	return ""
}

// Auth takes the request authorization header and returns user
// bearer token "oauth" returns default url (first item in auth_oauth_url conf value)
func Auth(header string) (*user.User, error) {
	// Use mock if provided
	if MockAuth != nil {
		return MockAuth(header)
	}

	bearer := authHeaderType(header)
	if bearer == "" {
		return nil, errors.New("(oauth) Invalid authentication header, missing bearer token.")
	}
	oauth_url, found_url := conf.AUTH_OAUTH[bearer]
	if bearer == "basic" {
		return nil, errors.New("(oauth) This authentication method does not support username/password authentication. Please use your OAuth token.")
	} else if bearer == "oauth" {
		return authToken(strings.Split(header, " ")[1], conf.OAUTH_DEFAULT)
	} else if found_url {
		return authToken(strings.Split(header, " ")[1], oauth_url)
	} else {
		return nil, errors.New("(oauth) Invalid authentication header, unknown bearer token: " + util.Truncate(bearer, 40))
	}
}

// authToken validiates token by fetching user information.
// Errors wrap e.ErrInvalidCredentials when the server rejects the token
// (400, 401, 403, no login) and e.ErrAuthUnavailable when it cannot be checked.
func authToken(token string, url string) (u *user.User, err error) {
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, fmt.Errorf("(oauth) HTTP GET: %w: %s", e.ErrAuthUnavailable, err.Error())
	}
	req.Header.Add("Auth", token)
	if resp, err := httpClient.Do(req); err == nil {
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			body, err := ioutil.ReadAll(resp.Body)
			if err != nil {
				return nil, fmt.Errorf("(oauth) reading response: %w: %s", e.ErrAuthUnavailable, err.Error())
			}
			u = &user.User{}
			c := &credentials{}
			if err = json.Unmarshal(body, c); err != nil {
				return nil, fmt.Errorf("(oauth) JSON Unmarshal: %w: %s", e.ErrAuthUnavailable, err.Error())
			} else {
				if c.Uname == "" {
					return nil, fmt.Errorf("(oauth) %s: %w", e.InvalidAuth, e.ErrInvalidCredentials)
				}
				u.Username = c.Uname
				if c.Name != "" {
					u.Fullname = c.Name
				} else {
					u.Fullname = c.Fname + " " + c.Lname
				}
				u.Email = c.Email
				if err = u.SetMongoInfo(); err != nil {
					return nil, fmt.Errorf("(oauth) MongoDB: %w: %s", e.ErrAuthUnavailable, err.Error())
				}
			}
		} else if resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized {
			return nil, fmt.Errorf("(oauth) %s: %w", e.InvalidAuth, e.ErrInvalidCredentials)
		} else {
			return nil, fmt.Errorf("(oauth) Authentication failed: Unexpected response status: %s: %w", resp.Status, e.ErrAuthUnavailable)
		}
	} else {
		return nil, fmt.Errorf("(oauth) %w: %s", e.ErrAuthUnavailable, err.Error())
	}
	return
}
