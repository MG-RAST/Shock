package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/auth"
	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/db"
	"github.com/MG-RAST/Shock/shock-server/logger"
	"github.com/MG-RAST/Shock/shock-server/node"
	"github.com/MG-RAST/Shock/shock-server/preauth"
	"github.com/MG-RAST/Shock/shock-server/user"
	"github.com/stretchr/testify/assert"
)

// TestAPIKeys: personal API keys, through the API. The logins are basic auth
// users.
func TestAPIKeys(t *testing.T) {
	host := os.Getenv("SHOCK_TEST_MONGO")
	if host == "" {
		t.Skip("needs MongoDB: set SHOCK_TEST_MONGO=host:port")
	}
	conf.PATH_DATA, conf.PATH_LOGS, conf.LOG_OUTPUT = t.TempDir(), t.TempDir(), "console"
	logger.Initialize()
	assert.NoError(t, os.MkdirAll(conf.PATH_DATA+"/temp", 0700))
	conf.MONGODB_HOSTS, conf.MONGODB_DATABASE = host, "shock_main_apikeys_unit_test"
	oldBasic, oldLinks, oldKeys, oldAuth, oldTimeout, oldDelegates := conf.AUTH_BASIC, conf.AUTH_ACCOUNT_LINKS, conf.AUTH_API_KEYS, conf.USE_AUTH, conf.AUTH_CACHE_TIMEOUT, conf.Delegates
	t.Cleanup(func() {
		conf.AUTH_BASIC, conf.AUTH_ACCOUNT_LINKS, conf.AUTH_API_KEYS, conf.USE_AUTH, conf.AUTH_CACHE_TIMEOUT, conf.Delegates = oldBasic, oldLinks, oldKeys, oldAuth, oldTimeout, oldDelegates
	})
	conf.AUTH_BASIC, conf.AUTH_ACCOUNT_LINKS, conf.AUTH_API_KEYS, conf.USE_AUTH, conf.AUTH_CACHE_TIMEOUT = true, true, true, true, 60
	assert.NoError(t, db.Initialize())
	db.Drop()
	t.Cleanup(func() { db.Drop() })
	assert.NoError(t, node.Initialize())
	assert.NoError(t, user.Initialize())
	preauth.Initialize()

	assert.NoError(t, auth.Initialize())

	users := map[string]*user.User{}
	for name, admin := range map[string]bool{"root": true, "main": false, "login": false, "other": false, "robot": false} {
		u, err := user.New(name, "pw", admin)
		assert.NoError(t, err)
		users[name] = u
	}
	conf.Delegates = []string{"robot"}

	srv := httptest.NewServer(newRouter())
	defer srv.Close()
	// as is a user name or an API key
	do := func(as, method, path, upload string) (int, json.RawMessage) {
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
		if strings.HasPrefix(as, "shockkey_") {
			r.Header.Set("Authorization", "Bearer "+as)
		} else if as != "" {
			r.SetBasicAuth(as, "pw")
		}
		resp, err := http.DefaultClient.Do(r)
		if !assert.NoError(t, err) {
			return 0, nil
		}
		defer resp.Body.Close()
		var b bytes.Buffer
		b.ReadFrom(resp.Body)
		var d struct{ Data json.RawMessage }
		if json.Unmarshal(b.Bytes(), &d) != nil {
			return resp.StatusCode, b.Bytes()
		}
		return resp.StatusCode, d.Data
	}
	is := func(want int, as, method, path string) json.RawMessage {
		t.Helper()
		c, b := do(as, method, path, "")
		assert.Equal(t, want, c, method+" "+path)
		return b
	}
	type key struct {
		Id, Name, Login, Key string
		Read_only            bool
		Expires              time.Time
		Last_used            *time.Time
		Last_address         string
	}
	make1 := func(as, query string) (k key) {
		t.Helper()
		assert.NoError(t, json.Unmarshal(is(200, as, "POST", "/user/keys?"+query), &k))
		assert.True(t, strings.HasPrefix(k.Key, "shockkey_"))
		return
	}
	list := func(as, query string) (l []key) {
		t.Helper()
		assert.NoError(t, json.Unmarshal(is(200, as, "GET", "/user/keys"+query), &l))
		return
	}
	create := func(as, content string) string {
		t.Helper()
		c, b := do(as, "POST", "/node", content)
		assert.Equal(t, 200, c)
		var n struct{ Id string }
		json.Unmarshal(b, &n)
		return n.Id
	}

	mine, others := create("main", "m"), create("other", "o")

	// making one
	for _, q := range []string{"", "name=", "name=a%0ab", "name=" + strings.Repeat("x", 65), "name=a&days=0", "name=a&days=366", "name=a&days=x",
		"name=a&read_only=yes", "name=a&readonly=true", "name=a&read_only=true&read_only=false"} {
		is(400, "main", "POST", "/user/keys?"+q)
	}
	is(401, "", "POST", "/user/keys?name=a")
	is(400, "robot", "POST", "/user/keys?name=a") // a delegate
	assert.Empty(t, list("main", ""))
	full := make1("main", "name=full")
	ro := make1("main", "name=ro&days=7&read_only=true")
	assert.WithinDuration(t, time.Now().AddDate(0, 0, 365), full.Expires, time.Minute)
	assert.WithinDuration(t, time.Now().AddDate(0, 0, 7), ro.Expires, time.Minute)
	assert.True(t, ro.Read_only)
	assert.False(t, full.Read_only)

	// the secret is not stored or shown again
	l := list("main", "")
	assert.Len(t, l, 2)
	assert.Empty(t, l[0].Key+l[1].Key)
	assert.Nil(t, l[0].Last_used)
	ctx, cancel := db.Ctx()
	defer cancel()
	var stored []db.M
	cur, err := db.Collection("APIKeys").Find(ctx, db.M{})
	assert.NoError(t, err)
	assert.NoError(t, cur.All(ctx, &stored))
	assert.NotContains(t, fmt.Sprint(stored), strings.TrimPrefix(full.Key, "shockkey_"))

	// using them
	is(200, full.Key, "GET", "/node/"+mine)
	is(401, full.Key, "GET", "/node/"+others)
	byKey := create(full.Key, "k")
	is(200, "main", "DELETE", "/node/"+byKey) // it is main's
	is(200, ro.Key, "GET", "/node/"+mine)
	assert.Equal(t, "m", string(is(200, ro.Key, "GET", "/node/"+mine+"?download")))
	c, _ := do(ro.Key, "POST", "/node", "x")
	assert.Equal(t, 403, c)
	is(403, ro.Key, "PUT", "/node/"+mine)
	is(403, ro.Key, "DELETE", "/node/"+mine)
	is(403, ro.Key, "PUT", "/node/"+mine+"/acl/read?users=other")
	is(403, ro.Key, "PUT", "/node/"+mine+"/index/line")
	is(401, "shockkey_00", "GET", "/node/"+mine)
	is(401, full.Key+"0", "GET", "/node/"+mine)
	for _, k := range list("main", "") {
		assert.NotNil(t, k.Last_used)
		assert.Equal(t, "127.0.0.1", k.Last_address)
	}

	// a key manages neither keys nor links
	assert.NoError(t, user.Link(users["main"], users["login"]))
	auth.ForgetLogins()
	for _, k := range []key{full, ro} {
		is(403, k.Key, "GET", "/user/keys")
		is(403, k.Key, "POST", "/user/keys?name=x")
		is(403, k.Key, "DELETE", "/user/keys/"+full.Id)
		is(403, k.Key, "DELETE", "/user/links/login")
		is(200, k.Key, "GET", "/user")
	}

	// linked accounts: a key belongs to the login it was made with
	viaLogin := make1("login", "name=l")
	assert.Equal(t, "login", viaLogin.Login)
	assert.Len(t, list("main", ""), 3)
	assert.Len(t, list("login", ""), 3)
	is(200, viaLogin.Key, "GET", "/node/"+mine)
	is(200, "main", "DELETE", "/user/links/login")
	is(401, viaLogin.Key, "GET", "/node/"+mine)
	assert.Len(t, list("main", ""), 2)
	is(404, "main", "DELETE", "/user/keys/"+viaLogin.Id)

	// no admin rights, also not through a download URL
	rootKey := make1("root", "name=r")
	is(200, "root", "GET", "/node/"+mine)
	is(401, rootKey.Key, "GET", "/node/"+mine)
	is(401, rootKey.Key, "GET", "/locker")
	downloadURL := func(as, id string) string {
		t.Helper()
		var d struct{ Url string }
		assert.NoError(t, json.Unmarshal(is(200, as, "GET", "/node/"+id+"?download_url"), &d))
		u, _ := url.Parse(d.Url)
		return u.Path
	}
	is(200, "main", "PUT", "/node/"+mine+"/acl/read?users=root")
	granted := downloadURL(rootKey.Key, mine)
	is(200, "main", "DELETE", "/node/"+mine+"/acl/read?users=root")
	is(401, "", "GET", granted)

	// revoking: at once, with the download URLs
	link := downloadURL(ro.Key, mine)
	assert.Equal(t, "m", string(is(200, "", "GET", downloadURL(ro.Key, mine))))
	is(404, "other", "DELETE", "/user/keys/"+ro.Id)
	is(200, ro.Key, "GET", "/node/"+mine)
	is(200, "main", "DELETE", "/user/keys/"+ro.Id)
	is(401, ro.Key, "GET", "/node/"+mine)
	is(401, "", "GET", link)
	is(200, full.Key, "GET", "/node/"+mine)
	is(404, "main", "DELETE", "/user/keys/"+ro.Id)

	// an admin sees and revokes those of others
	is(401, "other", "GET", "/user/keys?username=main")
	is(404, "root", "GET", "/user/keys?username=nobody")
	assert.Len(t, list("root", "?username=main"), 1)
	is(200, "root", "DELETE", "/user/keys/"+full.Id)
	is(401, full.Key, "GET", "/node/"+mine)

	other0 := make1("other", "name=o0")

	// the end of a key, for the key and its download URLs
	short := make1("main", "name=short&days=1")
	link = downloadURL(short.Key, mine)
	_, err = db.Collection("APIKeys").UpdateOne(ctx, db.M{"id": short.Id}, db.M{"$set": db.M{"expires": time.Now().Add(-time.Second)}})
	assert.NoError(t, err)
	auth.ForgetLogins()
	is(401, short.Key, "GET", "/node/"+mine)
	is(401, "", "GET", link)
	assert.Len(t, list("main", ""), 1) // still listed

	// off: refused, not unknown to every method
	conf.AUTH_API_KEYS = false
	auth.ForgetLogins()
	is(401, other0.Key, "GET", "/node/"+others)
	conf.AUTH_API_KEYS = true

	// a user that becomes a delegate has no key any more
	other := make1("other", "name=o")
	is(200, other.Key, "GET", "/node/"+others)
	conf.Delegates = []string{"robot", "other"}
	auth.ForgetLogins()
	is(401, other.Key, "GET", "/node/"+others)

	// the most allowed; expired ones do not count
	for i := 0; i < 20; i++ {
		make1("main", fmt.Sprintf("name=n%d", i))
	}
	is(400, "main", "POST", "/user/keys?name=onemore")
}
