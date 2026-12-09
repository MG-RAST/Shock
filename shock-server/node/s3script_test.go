package node

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/stretchr/testify/assert"
)

// s3pFakeScripts puts boto-s3-upload.py and boto-s3-download.py with the
// shell body in front of PATH.
func s3pFakeScripts(t *testing.T, body string) {
	t.Helper()
	fakeTool(t, "boto-s3-upload.py", body)
	fakeTool(t, "boto-s3-download.py", body)
}

var s3pLocation = &conf.LocationConfig{ID: "s3", Type: "S3", Bucket: "b", Region: "r", URL: "http://127.0.0.1:1", AuthKey: "AKIAEXAMPLE", SecretKey: "s3cr3t"}

// TestS3ScriptErrorCarriesStderr: a failing script's error says what the
// script wrote to stderr (its end, bounded), not only "exit status 1".
func TestS3ScriptErrorCarriesStderr(t *testing.T) {
	gs, _ := s3pEnv(t)
	id := uid("s3p-stderr")
	n := s3pNode(t, gs, id)
	s3pFakeScripts(t, `head -c 3000 /dev/zero | tr '\0' x >&2
echo "botocore.exceptions.EndpointConnectionError: Could not connect  " >&2
exit 1
`)

	err, verified := S3Upload(id, n, s3pLocation)
	assert.False(t, verified)
	derr, _ := S3Download(id, n, s3pLocation)
	for name, e := range map[string]error{"S3Upload": err, "S3Download": derr} {
		if assert.Error(t, e, name) {
			assert.Contains(t, e.Error(), "exit status 1", name)
			assert.True(t, strings.HasSuffix(e.Error(), "EndpointConnectionError: Could not connect"), "%s: %s", name, e)
			assert.Less(t, len(e.Error()), 600, name)
		}
	}

	// what S3Verify logs
	_, runErr := exec.Command("boto-s3-upload.py", "--verify-only").Output()
	assert.Contains(t, scriptErr(runErr).Error(), "Could not connect")
	assert.False(t, S3Verify(id, n, s3pLocation))
}

// TestS3ScriptsDoNotPrintCredentials: the boto3 scripts print neither the
// secret key nor anything from the environment, also not with -v.
func TestS3ScriptsDoNotPrintCredentials(t *testing.T) {
	printsKey := regexp.MustCompile(`print.*(args\.accesskey|environ|AWS_)`)
	for _, name := range []string{"boto-s3-upload.py", "boto-s3-download.py"} {
		src, err := os.ReadFile(filepath.Join("..", "plug-ins", name))
		mustOK(t, err)
		for i, line := range strings.Split(string(src), "\n") {
			assert.False(t, printsKey.MatchString(line), "%s:%d prints a credential: %s", name, i+1, line)
		}
	}
}

// TestS3UploadAndVerifyEnvironment: S3Upload and S3Verify hand the
// credentials of the location to the script as S3Download does (s3Env).
func TestS3UploadAndVerifyEnvironment(t *testing.T) {
	gs, _ := s3pEnv(t)
	id := uid("s3p-env")
	n := s3pNode(t, gs, id)
	s3pFakeScripts(t, fmt.Sprintf(`[ "$AWS_ACCESS_KEY_ID" = AKIAEXAMPLE ] && [ "$AWS_SECRET_ACCESS_KEY" = s3cr3t ] || exit 9
echo %d
`, len(s3pContent)))

	err, verified := S3Upload(id, n, s3pLocation)
	assert.NoError(t, err)
	assert.True(t, verified)
	assert.True(t, S3Verify(id, n, s3pLocation))
}

func TestS3Confirms(t *testing.T) {
	md5sum := md5Of(s3pContent)
	other := md5Of("something else")
	for _, c := range []struct {
		name string
		out  string
		md5  string
		want bool
	}{
		{"size only (old script)", "48\n", md5sum, true},
		{"size and matching md5 ETag", "48 " + md5sum + "\n", md5sum, true},
		{"matching md5 ETag in upper case", "48 " + strings.ToUpper(md5sum), md5sum, true},
		{"md5 ETag of other content", "48 " + other + "\n", md5sum, false},
		{"multipart ETag", "48 " + other + "-3\n", md5sum, true},
		{"ETag that is no md5", "48 0x8D9\n", md5sum, true},
		{"node without md5", "48 " + other + "\n", "", true},
		{"other size", "47 " + md5sum + "\n", md5sum, false},
		{"other size, size only", "47\n", md5sum, false},
		{"no output", "", md5sum, false},
		{"not a number", "None " + md5sum, md5sum, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			ok, why := s3Confirms(c.out, 48, c.md5)
			assert.Equal(t, c.want, ok, why)
			assert.Equal(t, c.want, why == "", "a reason exactly when not confirmed: %q", why)
		})
	}
}

// TestS3VerifyUsesETag: S3Verify does not confirm an object of the right
// size whose (single-part) ETag is not the node's md5.
func TestS3VerifyUsesETag(t *testing.T) {
	gs, _ := s3pEnv(t)
	id := uid("s3p-etag")
	n := s3pNode(t, gs, id)
	for _, c := range []struct {
		name string
		etag string
		want bool
	}{
		{"md5 of the node", " " + md5Of(s3pContent), true},
		{"md5 of other content", " " + md5Of("something else"), false},
		{"multipart", " " + md5Of("something else") + "-2", true},
		{"none", "", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			fakeTool(t, "boto-s3-upload.py", fmt.Sprintf("echo '%d%s'\n", len(s3pContent), c.etag))
			assert.Equal(t, c.want, S3Verify(id, n, s3pLocation))
		})
	}
}
