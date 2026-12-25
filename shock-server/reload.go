package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/MG-RAST/Shock/shock-server/auth/apikey"
	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/db"
	"github.com/MG-RAST/Shock/shock-server/node"
	"github.com/MG-RAST/Shock/shock-server/preauth"
	"github.com/MG-RAST/Shock/shock-server/user"
	"github.com/MG-RAST/Shock/shock-server/versions"
)

var (
	dirExp, _ = regexp.Compile("(?i)([a-f0-9]{2}/){3}[a-f0-9]{8}-[a-f0-9]{4}-4[a-f0-9]{3}-[89ab][a-f0-9]{3}-[a-f0-9]{12}$")
)

func reload(source string) (err error) {
	fmt.Println("source:", conf.RELOAD)
	if strings.HasPrefix(conf.RELOAD, "http://") {
		fmt.Println("source-type: url")
		if err = reloadDB(); err != nil {
			return err
		}
		return reloadFromUrl(source)
	} else {
		fmt.Println("source-type: dir")
		if source == conf.PATH_DATA {
			fmt.Println("source dir is the same as conf data dir: db reload only.")
		} else {
			return errors.New("source dir is not the same as conf data dir: copy not implemented yet")
		}
		if err = reloadDB(); err != nil {
			return err
		}
		r := &dirReloader{}
		if err = filepath.Walk(source, r.walk); err != nil {
			return err
		}
		fmt.Printf("reloaded %d nodes (%d upgraded from a legacy schema), %d failed\n", r.loaded, r.upgraded, len(r.failed))
		if len(r.failed) > 0 {
			return fmt.Errorf("%d node directories could not be reloaded, first: %s", len(r.failed), r.failed[0])
		}
		return nil
	}
}

// reloadDB drops the database and recreates the indexes (and configured admin
// users) that the server set up at startup. It records the current schema
// versions right away: every node the reload stores is in the current schema,
// and a reload that stops partway must not leave nodes without versions, or
// the next start would run the in-database upgrades of package versions on
// them.
func reloadDB() (err error) {
	fmt.Printf("dropping & re-initializing database...")
	if err = db.Drop(); err != nil {
		return err
	}
	if err = versions.PushVersionsToDatabase(); err != nil {
		return err
	}
	if err = node.Initialize(); err != nil {
		return fmt.Errorf("creating node indexes (check [Mongodb] attribute_indexes): %w", err)
	}
	// the workers were started before the drop and read their collections
	// through these indexes (hinted queries)
	if err = node.EnsureRemoteDeleteIndexes(); err != nil {
		return fmt.Errorf("creating the RemoteDeletes indexes: %w", err)
	}
	if err = node.EnsureNodeArchiveIndexes(); err != nil {
		return fmt.Errorf("creating the NodeArchives indexes: %w", err)
	}
	if err = user.Initialize(); err != nil {
		return err
	}
	preauth.Initialize()
	if conf.AUTH_API_KEYS {
		if err = apikey.Initialize(); err != nil {
			return err
		}
	}
	if err = versions.Initialize(); err != nil {
		return err
	}
	fmt.Printf("done\n")
	return
}

func reloadFromUrl(url string) error {
	return errors.New("reload from url not implemented yet")
}

// dirReloader reloads every node directory below the data directory. A node
// that cannot be reloaded is reported and skipped, so that one bad sidecar
// does not abort the reload of a large installation.
type dirReloader struct {
	loaded, upgraded int
	failed           []string
}

func (r *dirReloader) walk(path string, info os.FileInfo, err error) error {
	if err != nil {
		// path (or the listing of directory path) could not be read; its
		// contents are skipped and the reload reports it as failed
		fmt.Printf("%s: FAILED: %s\n", path, err.Error())
		r.failed = append(r.failed, path+": "+err.Error())
		return nil
	}
	if dirExp.MatchString(path) {
		id := filepath.Base(path)
		fmt.Print(id + "...")
		steps, err := node.ReloadNode(path)
		if err != nil {
			fmt.Printf("FAILED: %s\n", err.Error())
			r.failed = append(r.failed, path+": "+err.Error())
			return nil
		}
		r.loaded++
		if len(steps) > 0 {
			r.upgraded++
			fmt.Printf("upgraded (%s)...", strings.Join(steps, ", "))
		}
		fmt.Printf("done\n")
	}
	return nil
}
