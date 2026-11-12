// Package db connects to MongoDB with the official Go driver (v2).
package db

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/logger"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

const (
	// OpTimeout bounds a single database operation.
	OpTimeout = 5 * time.Minute
	// connectTimeout bounds one connection attempt at startup.
	connectTimeout = 10 * time.Second
)

// M is a driver-neutral filter or update document.
type M = map[string]any

// ErrNotFound is returned when a single document was requested but none
// matched. Its text matches what mgo returned, which API responses show.
var ErrNotFound = errors.New("not found")

// IsNotFound reports whether err means "no document matched".
func IsNotFound(err error) bool {
	return errors.Is(err, ErrNotFound) || errors.Is(err, mongo.ErrNoDocuments)
}

// NotFound translates the driver's "no documents" error into ErrNotFound and
// returns other errors unchanged.
func NotFound(err error) error {
	if errors.Is(err, mongo.ErrNoDocuments) {
		return ErrNotFound
	}
	return err
}

// BSONOptions make the driver encode and decode like mgo did: nil slices and
// maps are stored as empty arrays/documents (the API returns [] and {}, not
// null), and embedded documents (node attributes) decode as map[string]any.
var BSONOptions = &options.BSONOptions{
	DefaultDocumentMap:  true,
	NilMapAsEmpty:       true,
	NilSliceAsEmpty:     true,
	NilByteSliceAsEmpty: true,
}

var (
	client   *mongo.Client
	database *mongo.Database
)

// Ctx returns a context bounded by OpTimeout; callers must call cancel.
func Ctx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), OpTimeout)
}

// ErrNotInitialized is returned when the database is used before Initialize.
var ErrNotInitialized = errors.New("database not initialized")

// Collection returns a handle to the named collection of the configured database.
// It panics if Initialize has not been called; see CollectionE.
func Collection(name string) *mongo.Collection {
	return database.Collection(name)
}

// CollectionE is like Collection but returns ErrNotInitialized instead of panicking.
func CollectionE(name string) (*mongo.Collection, error) {
	if database == nil {
		return nil, ErrNotInitialized
	}
	return database.Collection(name), nil
}

// Database returns the configured database.
func Database() *mongo.Database {
	return database
}

// isURI reports whether hosts is a connection string rather than a host list.
func isURI(hosts string) bool {
	return strings.HasPrefix(hosts, "mongodb://") || strings.HasPrefix(hosts, "mongodb+srv://")
}

// clientOptions builds the client options from [Mongodb]. hosts is either a
// comma-separated host:port list or a mongodb:// or mongodb+srv:// connection
// string. user and the password (password_file, or password) replace the
// credentials of a connection string; without user, a password still
// replaces the password of a connection string that names a user.
func clientOptions() (*options.ClientOptions, error) {
	opts := options.Client()
	if isURI(conf.MONGODB_HOSTS) {
		opts.ApplyURI(conf.MONGODB_HOSTS)
		if err := opts.Validate(); err != nil {
			return nil, fmt.Errorf("mongodb hosts connection string: %w", err)
		}
	} else {
		opts.SetHosts(strings.Split(conf.MONGODB_HOSTS, ","))
	}
	// timeouts given in a connection string take precedence
	if opts.ConnectTimeout == nil {
		opts.SetConnectTimeout(connectTimeout)
	}
	if opts.ServerSelectionTimeout == nil {
		opts.SetServerSelectionTimeout(connectTimeout)
	}
	opts.SetBSONOptions(BSONOptions)

	password := conf.MONGODB_PASSWORD
	if conf.MONGODB_PASSWORD_FILE != "" {
		b, err := os.ReadFile(conf.MONGODB_PASSWORD_FILE)
		if err != nil {
			return nil, fmt.Errorf("reading mongodb password_file: %w", err)
		}
		password = strings.TrimSpace(string(b))
	}
	if conf.MONGODB_USER != "" {
		// mgo authenticated against the Shock database itself
		opts.SetAuth(options.Credential{
			Username:   conf.MONGODB_USER,
			Password:   password,
			AuthSource: conf.MONGODB_DATABASE,
		})
	} else if opts.Auth != nil && opts.Auth.Username != "" && password != "" {
		opts.Auth.Password = password
		opts.Auth.PasswordSet = true
	}
	return opts, nil
}

// isAuthError reports whether err is an authentication failure, which
// retrying cannot fix.
func isAuthError(err error) bool {
	var ce mongo.CommandError
	if errors.As(err, &ce) && (ce.Code == 18 || ce.Code == 13) { // AuthenticationFailed, Unauthorized
		return true
	}
	return strings.Contains(err.Error(), "auth error") || strings.Contains(err.Error(), "AuthenticationFailed")
}

// Initialize connects to MongoDB, retrying with backoff until the server is
// reachable. Authentication failures are returned immediately.
func Initialize() error {
	opts, err := clientOptions()
	if err != nil {
		return err
	}
	c, err := mongo.Connect(opts)
	if err != nil {
		return fmt.Errorf("mongodb client: %w", err)
	}
	wait := time.Second
	for {
		ctx, cancel := context.WithTimeout(context.Background(), connectTimeout)
		err = c.Ping(ctx, nil)
		cancel()
		if err == nil {
			break
		}
		if isAuthError(err) {
			c.Disconnect(context.Background())
			return fmt.Errorf("mongodb authentication failed (host: %s, user: %s): %w", conf.MongoHostsForDisplay(), conf.MONGODB_USER, err)
		}
		logger.Errorf("Could not connect to mongo (host: %s) (%s); retrying in %s", conf.MongoHostsForDisplay(), err.Error(), wait)
		time.Sleep(wait)
		if wait < time.Minute {
			wait *= 2
		}
	}
	client = c
	database = c.Database(conf.MONGODB_DATABASE)
	return nil
}

// Drop deletes the configured database.
func Drop() error {
	ctx, cancel := Ctx()
	defer cancel()
	return database.Drop(ctx)
}
