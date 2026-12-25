// Package user implements the /user resource: the caller's own account, the
// logins linked to it and its API keys.
package user

import (
	"errors"
	"net/http"
	"net/url"

	"github.com/MG-RAST/Shock/shock-server/auth"
	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/db"
	e "github.com/MG-RAST/Shock/shock-server/errors"
	"github.com/MG-RAST/Shock/shock-server/logger"
	"github.com/MG-RAST/Shock/shock-server/request"
	"github.com/MG-RAST/Shock/shock-server/responder"
	"github.com/MG-RAST/Shock/shock-server/user"
	"github.com/go-chi/chi/v5"
)

// LinkHeader carries the ID token of the login to link, in the form of an
// Authorization header.
const LinkHeader = "Link-Authorization"

type account struct {
	Uuid     string   `json:"uuid"`
	Username string   `json:"username"`
	Fullname string   `json:"fullname"`
	Admin    bool     `json:"shock_admin"`
	Linked   []string `json:"linked"`
}

func respondAccount(w http.ResponseWriter, r *http.Request, u *user.User) {
	var linked user.Users
	if conf.AUTH_ACCOUNT_LINKS { // else links have no effect
		var err error
		if linked, err = user.LinkedLogins(u.Uuid); err != nil {
			respondFailure(w, r, err)
			return
		}
	}
	a := account{Uuid: u.Uuid, Username: u.Username, Fullname: u.Fullname, Admin: u.Admin, Linked: []string{}}
	for _, l := range linked {
		a.Linked = append(a.Linked, l.Username)
	}
	responder.RespondWithData(w, r, a)
}

func respondFailure(w http.ResponseWriter, r *http.Request, err error) {
	logger.Error("err@user: " + err.Error())
	responder.RespondWithError(w, r, http.StatusInternalServerError, "account links could not be read or changed")
}

// authenticate returns the caller, or answers the request and returns nil.
func authenticate(w http.ResponseWriter, r *http.Request) *user.User {
	u, err := request.Authenticate(r)
	if err != nil && err.Error() == e.NoAuth {
		responder.RespondWithError(w, r, http.StatusUnauthorized, e.NoAuth)
		return nil
	}
	if err != nil {
		request.AuthError(err, w, r)
		return nil
	}
	return u
}

// Self: GET /user
func Self(w http.ResponseWriter, r *http.Request) {
	if u := authenticate(w, r); u != nil {
		respondAccount(w, r, u)
	}
}

// AddLink: POST /user/links links the login of the credential in LinkHeader
// to the account of the one in Authorization. The caller proves with both
// that the two logins are theirs.
func AddLink(w http.ResponseWriter, r *http.Request) {
	first, second := r.Header.Get("Authorization"), r.Header.Get(LinkHeader)
	if first == "" {
		responder.RespondWithError(w, r, http.StatusUnauthorized, e.NoAuth)
		return
	}
	if second == "" {
		responder.RespondWithError(w, r, http.StatusBadRequest, "the credential of the login to link is expected in the "+LinkHeader+" header")
		return
	}
	main, err := auth.MainLogin(first)
	if err != nil {
		request.AuthError(err, w, r)
		return
	}
	login, err := auth.LoginToLink(second)
	if errors.Is(err, auth.ErrNotFresh) {
		responder.RespondWithError(w, r, http.StatusUnauthorized, err.Error())
		return
	} else if err != nil {
		request.AuthError(err, w, r)
		return
	}
	if err := user.Link(main, login); errors.Is(err, user.ErrLinkRefused) {
		responder.RespondWithError(w, r, http.StatusConflict, err.Error())
		return
	} else if err != nil {
		respondFailure(w, r, err)
		return
	}
	auth.ForgetLogins()
	logger.Infof("account link added: %s is a login of %s", login.Username, main.LogName())
	respondAccount(w, r, main)
}

// RemoveLink: DELETE /user/links/{username} separates a linked login from the
// caller's account; an admin may do so for any account.
func RemoveLink(w http.ResponseWriter, r *http.Request) {
	u := authenticateLogin(w, r)
	if u == nil {
		return
	}
	name, err := url.PathUnescape(chi.URLParam(r, "username"))
	if err != nil {
		responder.RespondWithError(w, r, http.StatusBadRequest, "invalid username")
		return
	}
	main := u.Uuid
	if u.Admin {
		main = ""
	}
	if err := user.Unlink(name, main); db.IsNotFound(err) {
		responder.RespondWithError(w, r, http.StatusNotFound, "no such linked login")
		return
	} else if err != nil {
		respondFailure(w, r, err)
		return
	}
	auth.ForgetLogins()
	logger.Infof("account link removed: %s, by %s", name, u.LogName())
	responder.RespondOK(w, r)
}
