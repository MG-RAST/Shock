package db

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/conf"
)

func setMongoConf(t *testing.T, hosts, user, password, passwordFile string) {
	t.Helper()
	h, d, u, p, f := conf.MONGODB_HOSTS, conf.MONGODB_DATABASE, conf.MONGODB_USER, conf.MONGODB_PASSWORD, conf.MONGODB_PASSWORD_FILE
	t.Cleanup(func() {
		conf.MONGODB_HOSTS, conf.MONGODB_DATABASE, conf.MONGODB_USER, conf.MONGODB_PASSWORD, conf.MONGODB_PASSWORD_FILE = h, d, u, p, f
	})
	conf.MONGODB_HOSTS, conf.MONGODB_DATABASE = hosts, "ShockDB"
	conf.MONGODB_USER, conf.MONGODB_PASSWORD, conf.MONGODB_PASSWORD_FILE = user, password, passwordFile
}

func TestClientOptionsHostList(t *testing.T) {
	setMongoConf(t, "h1:27017,h2:27017", "", "", "")
	opts, err := clientOptions()
	if err != nil {
		t.Fatal(err)
	}
	if len(opts.Hosts) != 2 || opts.Hosts[0] != "h1:27017" || opts.Hosts[1] != "h2:27017" {
		t.Errorf("Hosts = %v", opts.Hosts)
	}
	if opts.Auth != nil {
		t.Errorf("Auth = %+v, want none", opts.Auth)
	}
	if *opts.ConnectTimeout != connectTimeout || *opts.ServerSelectionTimeout != connectTimeout {
		t.Errorf("timeouts = %v, %v", *opts.ConnectTimeout, *opts.ServerSelectionTimeout)
	}
}

// TestClientOptionsURI checks that hosts may be a connection string, as with mgo.
func TestClientOptionsURI(t *testing.T) {
	setMongoConf(t, "mongodb://u1:pw1@h1:27017,h2:27018/admin?replicaSet=rs0&connectTimeoutMS=3000", "", "", "")
	opts, err := clientOptions()
	if err != nil {
		t.Fatal(err)
	}
	if len(opts.Hosts) != 2 || opts.Hosts[0] != "h1:27017" || opts.Hosts[1] != "h2:27018" {
		t.Errorf("Hosts = %v", opts.Hosts)
	}
	if opts.ReplicaSet == nil || *opts.ReplicaSet != "rs0" {
		t.Errorf("ReplicaSet = %v", opts.ReplicaSet)
	}
	if opts.ConnectTimeout == nil || opts.ConnectTimeout.Milliseconds() != 3000 {
		t.Errorf("ConnectTimeout = %v, want the connection string's 3s", opts.ConnectTimeout)
	}
	if opts.Auth == nil || opts.Auth.Username != "u1" || opts.Auth.Password != "pw1" || opts.Auth.AuthSource != "admin" {
		t.Errorf("Auth = %+v, want the connection string's credentials", opts.Auth)
	}
}

func TestClientOptionsURIWithUser(t *testing.T) {
	pwFile := filepath.Join(t.TempDir(), "pw")
	if err := os.WriteFile(pwFile, []byte("filepw\n"), 0600); err != nil {
		t.Fatal(err)
	}
	setMongoConf(t, "mongodb://u1:pw1@h1,h2/admin?authMechanism=SCRAM-SHA-256", "shock", "", pwFile)
	opts, err := clientOptions()
	if err != nil {
		t.Fatal(err)
	}
	if opts.Auth == nil || opts.Auth.Username != "shock" || opts.Auth.Password != "filepw" || opts.Auth.AuthSource != "ShockDB" {
		t.Errorf("Auth = %+v, want user and password_file against the Shock database", opts.Auth)
	}
}

// TestClientOptionsURIPasswordFile checks that password_file supplies the
// password of a connection string that names only a user.
func TestClientOptionsURIPasswordFile(t *testing.T) {
	pwFile := filepath.Join(t.TempDir(), "pw")
	if err := os.WriteFile(pwFile, []byte("filepw\n"), 0600); err != nil {
		t.Fatal(err)
	}
	setMongoConf(t, "mongodb://u1@h1/admin?replicaSet=rs0", "", "", pwFile)
	opts, err := clientOptions()
	if err != nil {
		t.Fatal(err)
	}
	if opts.Auth == nil || opts.Auth.Username != "u1" || opts.Auth.Password != "filepw" || opts.Auth.AuthSource != "admin" {
		t.Errorf("Auth = %+v", opts.Auth)
	}
}

func TestClientOptionsBadURI(t *testing.T) {
	setMongoConf(t, "mongodb://h1/db?connectTimeoutMS=soon", "", "", "")
	if _, err := clientOptions(); err == nil {
		t.Error("invalid connection string accepted")
	}
}

// TestClientOptionsUserWithoutPassword: unlike mgo, a user without a password
// authenticates (with an empty password).
func TestClientOptionsUserWithoutPassword(t *testing.T) {
	setMongoConf(t, "h1", "shock", "", "")
	opts, err := clientOptions()
	if err != nil {
		t.Fatal(err)
	}
	if opts.Auth == nil || opts.Auth.Username != "shock" || opts.Auth.AuthSource != "ShockDB" {
		t.Errorf("Auth = %+v", opts.Auth)
	}
}

// TestInitializeURI connects with a connection string in hosts (MongoDB via
// SHOCK_TEST_MONGO).
func TestInitializeURI(t *testing.T) {
	host := os.Getenv("SHOCK_TEST_MONGO")
	if host == "" {
		t.Skip("needs MongoDB: set SHOCK_TEST_MONGO=host:port")
	}
	setMongoConf(t, "mongodb://"+host+"/?appName=shock-test&directConnection=true", "", "", "")
	if err := Initialize(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := Ctx()
	defer cancel()
	if err := Database().Client().Ping(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if Database().Name() != "ShockDB" {
		t.Errorf("database = %s, want the configured ShockDB", Database().Name())
	}
}
