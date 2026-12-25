package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math/rand"
	"os"
	"strings"
	"time"

	sc "github.com/MG-RAST/Shock/clients/shock-go"
)

const letterBytes = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"

var CV = map[string]map[string]bool{
	"acl":         {"all": true, "delete": true, "read": true, "write": true},
	"archive":     {"tar": true, "tar.gz": true, "tar.bz2": true, "zip": true},
	"compression": {"bzip2": true, "gzip": true},
	"direction":   {"asc": true, "desc": true},
	"index":       {"bai": true, "chunkrecord": true, "column": true, "line": true, "record": true, "size": true},
}

func validateCV(name string, value string) bool {
	if _, ok := CV[name]; ok {
		if _, ok := CV[name][value]; ok {
			return true
		}
	}
	return false
}

func exitHelp() {
	fmt.Fprint(os.Stdout, USAGE)
	os.Exit(0)
}

func exitError(msg string) {
	if msg != "" {
		fmt.Fprintln(os.Stderr, "Error: "+msg)
	}
	os.Exit(1)
}

func exitOutput(v interface{}) {
	var b []byte
	var e error
	if pretty {
		b, e = json.MarshalIndent(v, "", "   ")
	} else {
		b, e = json.Marshal(v)
	}
	if e != nil {
		exitError(e.Error())
	}
	if (output == "") || (output == "-") || (output == "stdout") {
		fmt.Println(string(b))
	} else {
		b = append(b, '\n')
		e = os.WriteFile(output, b, 0644)
		if e != nil {
			exitError(e.Error())
		}
	}
	os.Exit(0)
}

func getUserInfo(command string) (host string, tkn string, br string) {
	// set from env if exists
	if os.Getenv("SHOCK_URL") != "" {
		shock_url = os.Getenv("SHOCK_URL")
	}
	if token == "" && tokenFile == "" {
		token = os.Getenv("TOKEN")
	}
	bearerSet := os.Getenv("BEARER") != ""
	if bearerSet {
		bearer = os.Getenv("BEARER")
	}
	flags.Visit(func(f *flag.Flag) { bearerSet = bearerSet || f.Name == "bearer" })
	host = shock_url
	tkn = token
	br = bearer
	if tkn == "" && tokenFile != "" {
		b, err := os.ReadFile(tokenFile)
		if err != nil {
			exitError(err.Error())
		}
		if tkn = strings.TrimSpace(string(b)); tkn == "" {
			exitError(tokenFile + " is empty")
		}
	}
	if strings.HasPrefix(tkn, "shockkey_") {
		br = "Bearer" // a personal API key has no other scheme
		return
	}
	// "mgrast" is no scheme of the logins that can be linked
	if !bearerSet && (tokenFile != "" && token == "" || command == "link") {
		br = "OAuth"
	}
	return
}

// createKey makes an API key and writes it to the new file path, readable by
// the user only. The returned key is without the secret.
func createKey(ctx context.Context, name, path string) (*sc.APIKey, error) {
	// first, since a key that cannot be saved would be lost
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return nil, err
	}
	k, err := client.CreateKey(ctx, name, days, readOnly)
	if err != nil {
		f.Close()
		os.Remove(path)
		var ae *sc.APIError
		if !errors.As(err, &ae) || ae.StatusCode >= 500 { // or a proxy gave up
			err = fmt.Errorf("%w\nA key may have been made all the same: see \"shock-client keys\" and revoke it with delete_key", err)
		}
		return nil, err
	}
	_, err = f.WriteString(k.Key + "\n")
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, fmt.Errorf("the key %s was made but not saved, revoke it with delete_key: %w", k.ID, err)
	}
	k.Key = ""
	return k, nil
}

func buildDownloadUrl(host string, id string) string {
	return host + "/node/" + id + "?download"
}

func isDir(d string) bool {
	fi, err := os.Stat(d)
	if err != nil {
		return false
	}
	return fi.IsDir()
}

func randomStr(n int) string {
	rand.Seed(time.Now().UnixNano())
	b := make([]byte, n)
	for i := range b {
		b[i] = letterBytes[rand.Intn(len(letterBytes))]
	}
	return string(b)
}
