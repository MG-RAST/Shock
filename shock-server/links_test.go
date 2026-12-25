package main

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/auth"
	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/db"
	"github.com/MG-RAST/Shock/shock-server/logger"
	"github.com/MG-RAST/Shock/shock-server/node"
	"github.com/MG-RAST/Shock/shock-server/node/locker"
	"github.com/MG-RAST/Shock/shock-server/preauth"
	"github.com/MG-RAST/Shock/shock-server/user"
	"github.com/stretchr/testify/assert"
)

// TestLinkedAccountNodes: what linked logins can do with nodes, through the
// API. The logins are basic auth users linked directly in the database.
func TestLinkedAccountNodes(t *testing.T) {
	host := os.Getenv("SHOCK_TEST_MONGO")
	if host == "" {
		t.Skip("needs MongoDB: set SHOCK_TEST_MONGO=host:port")
	}
	conf.PATH_DATA = t.TempDir()
	conf.PATH_LOGS = t.TempDir()
	conf.LOG_OUTPUT = "console"
	logger.Initialize()
	assert.NoError(t, os.MkdirAll(conf.PATH_DATA+"/temp", 0700))
	conf.MONGODB_HOSTS, conf.MONGODB_DATABASE = host, "shock_main_links_unit_test"
	oldBasic, oldLinks, oldAdmins, oldAuth, oldTimeout := conf.AUTH_BASIC, conf.AUTH_ACCOUNT_LINKS, conf.AdminUsers, conf.USE_AUTH, conf.AUTH_CACHE_TIMEOUT
	t.Cleanup(func() {
		conf.AUTH_BASIC, conf.AUTH_ACCOUNT_LINKS, conf.AdminUsers, conf.USE_AUTH, conf.AUTH_CACHE_TIMEOUT = oldBasic, oldLinks, oldAdmins, oldAuth, oldTimeout
	})
	conf.AUTH_BASIC, conf.AUTH_ACCOUNT_LINKS, conf.AdminUsers, conf.USE_AUTH, conf.AUTH_CACHE_TIMEOUT = true, true, nil, true, 60
	assert.NoError(t, db.Initialize())
	db.Drop()
	t.Cleanup(func() { db.Drop() })
	assert.NoError(t, node.Initialize())
	assert.NoError(t, user.Initialize())
	preauth.Initialize()
	assert.NoError(t, auth.Initialize())

	users := map[string]*user.User{}
	for name, admin := range map[string]bool{"main": true, "login": false, "other": false} {
		u, err := user.New(name, "pw", admin)
		assert.NoError(t, err)
		users[name] = u
	}

	srv := httptest.NewServer(newRouter())
	defer srv.Close()
	type nodeData struct {
		Id, Url string
		Acl     struct{ Owner string }
	}
	do := func(as, method, path string, upload string) (int, []byte) {
		t.Helper()
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		if upload != "" {
			f, _ := mw.CreateFormFile("upload", "f")
			f.Write([]byte(upload))
		}
		mw.Close()
		r, _ := http.NewRequest(method, srv.URL+path, &body)
		if upload != "" {
			r.Header.Set("Content-Type", mw.FormDataContentType())
		}
		if as != "" {
			r.SetBasicAuth(as, "pw")
		}
		resp, err := http.DefaultClient.Do(r)
		if !assert.NoError(t, err) {
			return 0, nil
		}
		defer resp.Body.Close()
		var b bytes.Buffer
		b.ReadFrom(resp.Body)
		return resp.StatusCode, b.Bytes()
	}
	one := func(b []byte) (n nodeData) {
		var d struct{ Data nodeData }
		json.Unmarshal(b, &d)
		return d.Data
	}
	list := func(as string) (ids []string) {
		_, b := do(as, "GET", "/node", "")
		var d struct{ Data []nodeData }
		json.Unmarshal(b, &d)
		for _, n := range d.Data {
			ids = append(ids, n.Id)
		}
		return
	}
	create := func(as, content string) string {
		c, b := do(as, "POST", "/node", content)
		assert.Equal(t, 200, c, string(b))
		return one(b).Id
	}
	code := func(as, method, path string) int { c, _ := do(as, method, path, ""); return c }

	ofMain, ofLogin, ofOther := create("main", "m"), create("login", "l"), create("other", "o")
	assert.Equal(t, 401, code("login", "GET", "/node/"+ofMain))

	assert.NoError(t, user.Link(users["main"], users["login"]))
	auth.ForgetLogins()

	// the linked login has its own rights and those of the main account, but
	// not the main account's admin rights
	assert.ElementsMatch(t, []string{ofMain, ofLogin}, list("login"))
	assert.Equal(t, 200, code("login", "GET", "/node/"+ofMain))
	assert.Equal(t, 200, code("login", "GET", "/node/"+ofLogin))
	assert.Equal(t, 401, code("login", "GET", "/node/"+ofOther))
	assert.Equal(t, 401, code("login", "GET", "/locker"))
	assert.Equal(t, 200, code("main", "GET", "/locker"))

	// pre-authorized downloads: the rights are those of the login that made it
	fetch := func(id string) (int, string) {
		_, b := do("login", "GET", "/node/"+id+"?download_url", "")
		u, err := url.Parse(one(b).Url)
		assert.NoError(t, err)
		c, b := do("", "GET", u.Path, "")
		return c, string(b)
	}
	c, b := fetch(ofLogin)
	assert.Equal(t, 200, c)
	assert.Equal(t, "l", b)
	c, b = fetch(ofMain)
	assert.Equal(t, 200, c)
	assert.Equal(t, "m", b)
	assert.Equal(t, 200, code("other", "PUT", "/node/"+ofOther+"/acl/read?users=login"))
	_, raw := do("login", "GET", "/node/"+ofOther+"?download_url", "")
	assert.Equal(t, 200, code("other", "DELETE", "/node/"+ofOther+"/acl/read?users=login"))
	u, _ := url.Parse(one(raw).Url)
	assert.NotEmpty(t, one(raw).Url)
	assert.Equal(t, 401, code("", "GET", u.Path), "read access was taken back; the main account's admin flag must not count")

	// a new node belongs to the main account
	_, raw = do("login", "GET", "/node/"+create("login", "n")+"/acl/", "")
	var acl struct{ Data struct{ Owner string } }
	json.Unmarshal(raw, &acl)
	assert.Equal(t, users["main"].Uuid, acl.Data.Owner)

	// index, acl, update and delete with the other login's rights
	assert.Equal(t, 200, code("login", "PUT", "/node/"+ofMain+"/index/line"))
	// wait for the index job: it reads conf values that other tests change
	assert.Eventually(t, func() bool { return locker.IndexLockMgr.Get(ofMain, "line") == nil }, 30*time.Second, 10*time.Millisecond)
	assert.Equal(t, 200, code("login", "PUT", "/node/"+ofMain+"/acl/read?users=other"))
	assert.Equal(t, 200, code("login", "DELETE", "/node/"+ofMain))
	assert.Equal(t, 401, code("login", "DELETE", "/node/"+ofOther))

	// separate again
	assert.NoError(t, user.Unlink("login", users["main"].Uuid))
	auth.ForgetLogins()
	assert.Equal(t, []string{ofLogin}, list("login"))
}
