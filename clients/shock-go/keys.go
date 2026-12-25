package shock

import (
	"context"
	"errors"
	"net/url"
	"strconv"
	"time"
)

// APIKey is a personal API key. Key, the secret, is set only by CreateKey.
type APIKey struct {
	ID          string     `json:"id"`
	Name        string     `json:"name"`
	Login       string     `json:"login"`
	ReadOnly    bool       `json:"read_only"`
	Created     time.Time  `json:"created"`
	Expires     time.Time  `json:"expires"`
	LastUsed    *time.Time `json:"last_used"`
	LastAddress string     `json:"last_address"`
	Key         string     `json:"key,omitempty"`
}

// ListKeys returns the API keys of the account the client's token belongs to.
func (c *Client) ListKeys(ctx context.Context) ([]APIKey, error) {
	var l []APIKey
	if err := c.doRequest(ctx, "GET", "/user/keys", nil, &l); err != nil {
		return nil, err
	}
	return l, nil
}

// CreateKey makes an API key valid for days; 0 is the server's default.
func (c *Client) CreateKey(ctx context.Context, name string, days int, readOnly bool) (*APIKey, error) {
	q := url.Values{"name": {name}, "read_only": {strconv.FormatBool(readOnly)}}
	if days != 0 {
		q.Set("days", strconv.Itoa(days))
	}
	var k APIKey
	if err := c.doRequest(ctx, "POST", "/user/keys", q, &k); err != nil {
		return nil, err
	}
	if k.Key == "" {
		return nil, errors.New("the server sent no key")
	}
	return &k, nil
}

// DeleteKey revokes an API key.
func (c *Client) DeleteKey(ctx context.Context, id string) error {
	return c.doRequest(ctx, "DELETE", "/user/keys/"+id, nil, nil)
}
