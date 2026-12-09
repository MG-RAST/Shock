package node

import (
	"testing"

	"github.com/MG-RAST/Shock/shock-server/conf"
)

// The S3 download passed "AWS_ACCESS_KEY_ID = key" (spaces around "="), which
// sets a variable named "AWS_ACCESS_KEY_ID " that boto3 does not read.
func TestS3EnvEntriesAreWellFormed(t *testing.T) {
	env := s3Env(&conf.LocationConfig{AuthKey: "AKIAEXAMPLE", SecretKey: "s3cr3t"})
	want := map[string]bool{"AWS_ACCESS_KEY_ID=AKIAEXAMPLE": false, "AWS_SECRET_ACCESS_KEY=s3cr3t": false}
	for _, e := range env {
		if _, ok := want[e]; ok {
			want[e] = true
		}
	}
	for e, found := range want {
		if !found {
			t.Errorf("environment lacks %q", e)
		}
	}
}
