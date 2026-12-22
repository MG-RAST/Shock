// Package globus implements Globus Online Nexus authentication
package globus

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/MG-RAST/Shock/shock-server/util"
	"io/ioutil"
	"net/http"
	"strings"
	"time"

	"github.com/MG-RAST/Shock/shock-server/auth/basic"
	"github.com/MG-RAST/Shock/shock-server/conf"
	e "github.com/MG-RAST/Shock/shock-server/errors"
	"github.com/MG-RAST/Shock/shock-server/user"
)

// Token response struct
type token struct {
	AccessToken     string      `json:"access_token"`
	AccessTokenHash string      `json:"access_token_hash"`
	ClientId        string      `json:"client_id"`
	ExpiresIn       int         `json:"expires_in"`
	Expiry          int         `json:"expiry"`
	IssuedOn        int         `json:"issued_on"`
	Lifetime        int         `json:"lifetime"`
	Scopes          interface{} `json:"scopes"`
	TokenId         string      `json:"token_id"`
	TokeType        string      `json:"token_type"`
	UserName        string      `json:"user_name"`
}

// httpClient sends the requests to the Globus token and profile servers.
// Certificates are verified with the system roots; a request gives up after
// 10 seconds, so an unreachable server gives "unavailable" instead of
// hanging. Tests replace it.
var httpClient = &http.Client{Timeout: 10 * time.Second}

// statusError classifies an unexpected response status: 400, 401 and 403
// reject the credentials, anything else means they could not be checked.
func statusError(resp *http.Response) error {
	if resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized {
		return fmt.Errorf("(globus) %s: Authentication failed: response status %s: %w", e.InvalidAuth, resp.Status, e.ErrInvalidCredentials)
	}
	return fmt.Errorf("(globus) Authentication failed: Unexpected response status: %s: %w", resp.Status, e.ErrAuthUnavailable)
}

// unavailable wraps err as e.ErrAuthUnavailable.
func unavailable(what string, err error) error {
	return fmt.Errorf("(globus) %s: %w: %s", what, e.ErrAuthUnavailable, err.Error())
}

func authHeaderType(header string) string {
	tmp := strings.Split(header, " ")
	if len(tmp) > 1 {
		return strings.ToLower(tmp[0])
	}
	return ""
}

// Auth takes the request authorization header and returns
// user
func Auth(header string) (usr *user.User, err error) {
	// Use mock function if provided
	if MockAuth != nil {
		return MockAuth(header)
	}

	bearer := authHeaderType(header)
	if bearer == "" {
		return nil, errors.New("(globus) Invalid authentication header, missing bearer token.")
	}
	if bearer == "basic" {
		if username, password, err := basic.DecodeHeader(header); err == nil {
			if t, err := fetchToken(username, password); err == nil {
				return fetchProfile(t.AccessToken)
			} else {
				return nil, err
			}
		} else {
			return nil, errors.New("(basic) " + err.Error())
		}
	} else if (bearer == "globus-goauthtoken") || (bearer == "globus") || (bearer == "goauth") {
		return fetchProfile(strings.Split(header, " ")[1])
	} else {
		return nil, errors.New("(globus) Invalid authentication header, unknown bearer token: " + util.Truncate(bearer, 40))
	}
}

// fetchToken takes username and password and then retrieves user token
func fetchToken(u string, p string) (t *token, err error) {
	req, err := http.NewRequest("GET", conf.AUTH_GLOBUS_TOKEN_URL, nil)
	if err != nil {
		return nil, unavailable("HTTP GET", err)
	}
	req.SetBasicAuth(u, p)
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, unavailable("HTTP GET", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		return nil, statusError(resp)
	}
	body, err := ioutil.ReadAll(resp.Body)
	if err != nil {
		return nil, unavailable("reading response", err)
	}
	t = &token{}
	if err = json.Unmarshal(body, t); err != nil {
		return nil, unavailable("JSON Unmarshal", err)
	}
	return t, nil
}

// fetchProfile validiates token by using it to fetch user profile
func fetchProfile(t string) (u *user.User, err error) {
	cid, err := clientId(t)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest("GET", conf.AUTH_GLOBUS_PROFILE_URL+"/"+cid, nil)
	if err != nil {
		return nil, unavailable("HTTP GET", err)
	}
	req.Header.Add("Authorization", "Globus-Goauthtoken "+t)
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, unavailable("HTTP GET", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, statusError(resp)
	}
	body, err := ioutil.ReadAll(resp.Body)
	if err != nil {
		return nil, unavailable("reading response", err)
	}
	u = &user.User{}
	if err = json.Unmarshal(body, u); err != nil {
		return nil, unavailable("JSON Unmarshal", err)
	}
	if u.Username == "" {
		return nil, fmt.Errorf("(globus) %s: %w", e.InvalidAuth, e.ErrInvalidCredentials)
	}
	if err = u.SetMongoInfo(); err != nil {
		return nil, unavailable("MongoDB", err)
	}
	return u, nil
}

func clientId(t string) (c string, err error) {
	// test for old format first
	for _, part := range strings.Split(t, "|") {
		if kv := strings.Split(part, "="); kv[0] == "client_id" {
			if len(kv) < 2 || kv[1] == "" {
				return "", errors.New("(globus) Invalid token: client_id has no value")
			}
			return kv[1], nil
		}
	}
	//if we get here then we have a new style token and need to make a call to look up the
	//ID instead of parsing the string
	req, err := http.NewRequest("GET", conf.AUTH_GLOBUS_TOKEN_URL, nil)
	if err != nil {
		return "", unavailable("HTTP GET", err)
	}
	req.Header.Add("X-Globus-Goauthtoken", t)
	resp, err := httpClient.Do(req)
	if err != nil {
		return "", unavailable("HTTP GET", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return "", statusError(resp)
	}
	body, err := ioutil.ReadAll(resp.Body)
	if err != nil {
		return "", unavailable("reading response", err)
	}
	var dat map[string]interface{}
	if err = json.Unmarshal(body, &dat); err != nil {
		return "", unavailable("JSON Unmarshal", err)
	}
	v, found := dat["client_id"]
	c, ok := v.(string)
	if found && !ok {
		return "", unavailable("token lookup", errors.New("client_id in response is not a string"))
	}
	if c == "" {
		// the token server knows no client for this token
		return "", fmt.Errorf("(globus) %s: response has no client_id: %w", e.InvalidAuth, e.ErrInvalidCredentials)
	}
	return c, nil
}
