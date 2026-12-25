package user

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"

	"github.com/MG-RAST/Shock/shock-server/auth"
	"github.com/MG-RAST/Shock/shock-server/auth/apikey"
	"github.com/MG-RAST/Shock/shock-server/db"
	e "github.com/MG-RAST/Shock/shock-server/errors"
	"github.com/MG-RAST/Shock/shock-server/logger"
	"github.com/MG-RAST/Shock/shock-server/responder"
	"github.com/MG-RAST/Shock/shock-server/user"
	"github.com/go-chi/chi/v5"
)

// authenticateLogin is authenticate for requests that an API key may not
// make: whoever finds a key must not be able to make more of them, or to
// change the account.
func authenticateLogin(w http.ResponseWriter, r *http.Request) *user.User {
	u := authenticate(w, r)
	if u != nil && u.APIKey != "" {
		responder.RespondWithError(w, r, http.StatusForbidden, "this needs a login; an API key is not enough")
		return nil
	}
	return u
}

func keyFailure(w http.ResponseWriter, r *http.Request, err error) {
	logger.Error("err@user: api keys: " + err.Error())
	responder.RespondWithError(w, r, http.StatusInternalServerError, "API keys could not be read or changed")
}

// query returns the parameters of r, or answers the request if there is one
// not in known: a misspelt read_only must not give a key that can write.
func query(w http.ResponseWriter, r *http.Request, known ...string) (url.Values, bool) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		responder.RespondWithError(w, r, http.StatusBadRequest, "invalid query")
		return nil, false
	}
next:
	for k, v := range q {
		for _, n := range known {
			if k == n && len(v) == 1 {
				continue next
			}
		}
		responder.RespondWithError(w, r, http.StatusBadRequest, "unknown or repeated parameter: "+k)
		return nil, false
	}
	return q, true
}

// ListKeys: GET /user/keys lists the API keys of the caller's logins; an
// admin can name another user with ?username=.
func ListKeys(w http.ResponseWriter, r *http.Request) {
	u := authenticateLogin(w, r)
	if u == nil {
		return
	}
	q, ok := query(w, r, "username")
	if !ok {
		return
	}
	logins := u.Uuids()
	if name := q.Get("username"); name != "" {
		if !u.Admin {
			responder.RespondWithError(w, r, http.StatusUnauthorized, e.UnAuth)
			return
		}
		id, err := user.LookupUuid(name)
		if db.IsNotFound(err) {
			responder.RespondWithError(w, r, http.StatusNotFound, "no such user")
			return
		} else if err != nil {
			keyFailure(w, r, err)
			return
		}
		logins = []string{id}
	}
	l, err := apikey.List(logins)
	if err != nil {
		keyFailure(w, r, err)
		return
	}
	responder.RespondWithData(w, r, l)
}

// AddKey: POST /user/keys?name=<name>[&days=<n>][&read_only=true] makes an API
// key for the login used. The answer is the only one that has the secret.
func AddKey(w http.ResponseWriter, r *http.Request) {
	u := authenticateLogin(w, r)
	if u == nil {
		return
	}
	q, ok := query(w, r, "name", "days", "read_only")
	if !ok {
		return
	}
	days, readOnly := apikey.MaxDays, false
	var err error
	if q.Has("days") {
		if days, err = strconv.Atoi(q.Get("days")); err != nil {
			responder.RespondWithError(w, r, http.StatusBadRequest, "days must be a number")
			return
		}
	}
	if q.Has("read_only") {
		if readOnly, err = strconv.ParseBool(q.Get("read_only")); err != nil {
			responder.RespondWithError(w, r, http.StatusBadRequest, "read_only must be true or false")
			return
		}
	}
	k, secret, err := apikey.Create(u, q.Get("name"), days, readOnly)
	if errors.Is(err, apikey.ErrRefused) {
		responder.RespondWithError(w, r, http.StatusBadRequest, err.Error())
		return
	} else if err != nil {
		keyFailure(w, r, err)
		return
	}
	logger.Infof("api key added: %s %q for %s, read_only=%t, until %s", k.Id, k.Name, u.LogName(), k.ReadOnly, k.Expires.Format("2006-01-02"))
	w.Header().Set("Cache-Control", "no-store")
	responder.RespondWithData(w, r, struct {
		*apikey.Key
		Secret string `json:"key"`
	}{k, secret})
}

// RemoveKey: DELETE /user/keys/{id} revokes an API key of one of the caller's
// logins; an admin may revoke any.
func RemoveKey(w http.ResponseWriter, r *http.Request) {
	u := authenticateLogin(w, r)
	if u == nil {
		return
	}
	logins := u.Uuids()
	if u.Admin {
		logins = nil
	}
	k, err := apikey.Delete(chi.URLParam(r, "id"), logins)
	if db.IsNotFound(err) {
		responder.RespondWithError(w, r, http.StatusNotFound, "no such API key")
		return
	} else if err != nil {
		keyFailure(w, r, err)
		return
	}
	auth.ForgetKey(k.Hash)
	logger.Infof("api key revoked: %s %q of %s, by %s", k.Id, k.Name, k.Login, u.LogName())
	responder.RespondOK(w, r)
}
