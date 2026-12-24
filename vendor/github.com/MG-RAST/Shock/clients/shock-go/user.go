package shock

import (
	"context"
	"net/http"
)

// Account is the caller's account and the logins linked to it.
type Account struct {
	Uuid     string   `json:"uuid"`
	Username string   `json:"username"`
	Fullname string   `json:"fullname"`
	Admin    bool     `json:"shock_admin"`
	Linked   []string `json:"linked"`
}

// GetAccount returns the account the client's token belongs to.
func (c *Client) GetAccount(ctx context.Context) (*Account, error) {
	var a Account
	if err := c.doRequest(ctx, "GET", "/user", nil, &a); err != nil {
		return nil, err
	}
	return &a, nil
}

// LinkLogin links the login of an OpenID Connect ID token, issued within the
// last minutes, to the account the client's token belongs to.
func (c *Client) LinkLogin(ctx context.Context, idToken string) (*Account, error) {
	lc := *c
	// a redirect would carry the ID token to wherever it points: only
	// Authorization is dropped by net/http
	hc := *c.httpClient
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	lc.httpClient = &hc
	lc.linkToken = idToken
	var a Account
	if err := lc.doRequest(ctx, "POST", "/user/links", nil, &a); err != nil {
		return nil, err
	}
	return &a, nil
}

// UnlinkLogin separates a linked login from the account.
func (c *Client) UnlinkLogin(ctx context.Context, username string) error {
	return c.doRequest(ctx, "DELETE", "/user/links/"+username, nil, nil)
}
