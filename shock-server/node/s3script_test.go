package node

import (
	"errors"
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
	s3Head = S3Head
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
	ok, _ := S3Verify(id, n, s3pLocation)
	assert.False(t, ok)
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
	s3Head = S3Head
	id := uid("s3p-env")
	n := s3pNode(t, gs, id)
	s3pFakeScripts(t, fmt.Sprintf(`[ "$AWS_ACCESS_KEY_ID" = AKIAEXAMPLE ] && [ "$AWS_SECRET_ACCESS_KEY" = s3cr3t ] || exit 9
echo %d %s
`, len(s3pContent), md5Of(s3pContent)))

	err, verified := S3Upload(id, n, s3pLocation)
	assert.NoError(t, err)
	assert.True(t, verified)
	ok, etag := S3Verify(id, n, s3pLocation)
	assert.True(t, ok)
	assert.Equal(t, md5Of(s3pContent), etag)
}

// TestS3Confirms: size and ETag must both match the expected ones; without an
// ETag, or with one that is neither an md5 nor a multipart ETag, the object
// is not confirmed (errS3Unverifiable); a multipart ETag is compared like an
// md5 one, no longer accepted by its size.
func TestS3Confirms(t *testing.T) {
	md5sum := md5Of(s3pContent)
	other := md5Of("something else")
	multi := md5sum + "-3"
	for _, c := range []struct {
		name         string
		out          string
		expected     string
		want         bool
		unverifiable bool
	}{
		{"size and matching md5 ETag", "48 " + md5sum + "\n", md5sum, true, false},
		{"matching md5 ETag in upper case", "48 " + strings.ToUpper(md5sum), md5sum, true, false},
		{"md5 ETag of other content", "48 " + other + "\n", md5sum, false, false},
		{"matching multipart ETag", "48 " + multi + "\n", multi, true, false},
		{"multipart ETag of other content", "48 " + other + "-3\n", multi, false, false},
		{"multipart ETag of other part count", "48 " + md5sum + "-2\n", multi, false, false},
		{"multipart ETag where an md5 is expected", "48 " + md5sum + "-1\n", md5sum, false, false},
		{"size only (no ETag)", "48\n", md5sum, false, true},
		{"ETag that is no md5 (SSE-KMS, Azure-like)", "48 0x8D9\n", md5sum, false, true},
		{"other size", "47 " + md5sum + "\n", md5sum, false, false},
		{"other size, size only", "47\n", md5sum, false, false},
		{"no output", "", md5sum, false, false},
		{"not a number", "None " + md5sum, md5sum, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := s3Confirms(c.out, 48, func(string) (string, error) { return c.expected, nil })
			assert.Equal(t, c.want, err == nil, "%v", err)
			assert.Equal(t, c.unverifiable, errors.Is(err, errS3Unverifiable), "%v", err)
		})
	}

	// the expected ETag is computed only once size and form are right
	called := false
	assert.Error(t, s3Confirms("47 "+md5sum, 48, func(string) (string, error) { called = true; return md5sum, nil }))
	assert.Error(t, s3Confirms("48 0x8D9", 48, func(string) (string, error) { called = true; return md5sum, nil }))
	assert.False(t, called)
	err := s3Confirms("48 "+multi, 48, func(etag string) (string, error) {
		assert.Equal(t, multi, etag)
		return "", errors.New("no local file")
	})
	assert.ErrorContains(t, err, "no local file")
}

// TestS3VerifyUsesETag: S3Verify does not confirm an object of the right
// size whose ETag is not the one of the content (for a node below the
// multipart threshold: its md5), nor one without an ETag.
func TestS3VerifyUsesETag(t *testing.T) {
	gs, _ := s3pEnv(t)
	s3Head = S3Head
	id := uid("s3p-etag")
	n := s3pNode(t, gs, id)
	for _, c := range []struct {
		name string
		etag string
		want bool
	}{
		{"md5 of the node", " " + md5Of(s3pContent), true},
		{"md5 of other content", " " + md5Of("something else"), false},
		{"multipart", " " + md5Of("something else") + "-2", false},
		{"none", "", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			fakeTool(t, "boto-s3-upload.py", fmt.Sprintf("echo '%d%s'\n", len(s3pContent), c.etag))
			ok, _ := S3Verify(id, n, s3pLocation)
			assert.Equal(t, c.want, ok)
		})
	}
}
