package node

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/cache"
	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/node/file"
	"github.com/MG-RAST/Shock/shock-server/node/locker"
	"github.com/stretchr/testify/assert"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// s3dScriptRuns installs a fake boto-s3-upload.py that appends its arguments
// to a file for every run and prints "48 <ETag>": the ETag in $S3D_ETAG1 on
// the first run, $S3D_ETAG2 on later ones. It returns a function that lists
// the runs so far.
func s3dScriptRuns(t *testing.T, etag1, etag2 string) func() []string {
	t.Helper()
	runs := filepath.Join(t.TempDir(), "runs")
	t.Setenv("S3D_RUNS", runs)
	t.Setenv("S3D_ETAG1", etag1)
	t.Setenv("S3D_ETAG2", etag2)
	fakeTool(t, "boto-s3-upload.py", `n=0
[ -f "$S3D_RUNS" ] && n=$(wc -l < "$S3D_RUNS")
echo "$@" >> "$S3D_RUNS"
if [ "$n" -eq 0 ]; then echo 48 $S3D_ETAG1; else echo 48 $S3D_ETAG2; fi
`)
	return func() []string {
		b, err := os.ReadFile(runs)
		if err != nil {
			return nil
		}
		return strings.Split(strings.TrimSpace(string(b)), "\n")
	}
}

// Decision 1: an ETag of the right form but not the one of the content
// right after this server's own successful upload (SSE-KMS on AWS) does not
// loop: the file is uploaded once more in the same attempt; if the ETag
// still does not match, the upload is final like an unverifiable one (an
// error wrapping errS3Unverifiable that names the node and both ETags). The
// worker then clears the mark, records no stored location and leaves the
// data file a normal local file. If the second upload is confirmed, the node
// is stored and released as usual.
func TestS3dUploadETagMismatchIsFinal(t *testing.T) {
	for _, c := range []struct {
		name      string
		multipart bool
		etag      string // what the store reports
	}{
		{"single-part, md5 form", false, md5Of("other content")},
		{"multipart, multipart form", true, s3dMultipart(t, strings.ToUpper(s3pContent), 16)},
		{"multipart, md5 form", true, md5Of(s3pContent)},
	} {
		t.Run(c.name, func(t *testing.T) {
			gs, _ := s3pEnv(t)
			s3Upload, s3Verify = S3Upload, S3Verify
			want := md5Of(s3pContent)
			if c.multipart {
				s3dSmallParts(t)
				want = s3dMultipart(t, s3pContent, 16)
			}

			// S3Upload itself
			id := uid("s3d-mismatch-upload")
			n := s3pNode(t, gs, id)
			runs := s3dScriptRuns(t, c.etag, c.etag)
			err, ok := S3Upload(id, n, s3pLocation)
			assert.False(t, ok)
			assert.Len(t, runs(), 2, "uploaded twice")
			if assert.ErrorIs(t, err, errS3Unverifiable) {
				for _, s := range []string{id, want, c.etag} {
					assert.Contains(t, err.Error(), s)
				}
			}

			// through the worker: final for the node
			id = uid("s3d-mismatch-worker")
			s3pNode(t, gs, id)
			s3dMark(gs, id, time.Now().Add(-2*time.Hour))
			runs = s3dScriptRuns(t, c.etag, c.etag)
			s3pProcess(id)
			assert.Len(t, runs(), 2, "uploaded twice, no more")
			stored := s3pLoad(t, gs, id)
			assert.Nil(t, stored.UploadPending, "final: mark cleared")
			assert.False(t, stored.storedAt("s3"), "not recorded as stored")
			s3pAssertKept(t, id)

			// the second upload gives the right ETag: confirmed, released
			id = uid("s3d-mismatch-then-ok")
			s3pNode(t, gs, id)
			runs = s3dScriptRuns(t, c.etag, want)
			err, ok = S3Upload(id, n, s3pLocation)
			assert.NoError(t, err)
			assert.True(t, ok)
			assert.Len(t, runs(), 2)
		})
	}
}

// Decision 2: without auto_upload_release, S3Upload confirms by the size
// alone as before (no ETag, an ETag of any form or value), and does not read
// the local file; S3Verify accepts an object marked stored as before: by
// size, plus the md5 for an md5 ETag, a multipart ETag of any part size.
// The worker records the location as stored, marks nothing, releases
// nothing.
func TestS3dReleaseOffConfirmsBySize(t *testing.T) {
	gs, _ := s3pEnv(t)
	s3Upload, s3Verify, s3Head = S3Upload, S3Verify, S3Head
	conf.AUTO_UPLOAD_RELEASE = false
	s3dSmallParts(t) // 48 bytes: three parts if an ETag were computed
	id := uid("s3d-off")
	n := s3pNode(t, gs, id)
	for _, etag := range []string{"", "0x8D9ABC", md5Of("other content"), s3dMultipart(t, s3pContent, 32)} {
		runs := s3dScriptRuns(t, etag, etag)
		err, ok := S3Upload(id, n, s3pLocation)
		assert.NoError(t, err, "ETag %q", etag)
		assert.True(t, ok, "ETag %q", etag)
		assert.Len(t, runs(), 1, "uploaded once")
	}
	if os.Geteuid() != 0 {
		// an unreadable data file: nothing reads it
		mustOK(t, os.Chmod(dataPath(id), 0))
		s3dScriptRuns(t, md5Of("other content"), "")
		err, ok := S3Upload(id, n, s3pLocation)
		assert.NoError(t, err)
		assert.True(t, ok, "confirmed without reading the file")
		mustOK(t, os.Chmod(dataPath(id), 0600))
	}

	// the worker: stored, no mark, file stays
	w := uid("s3d-off-worker")
	s3pNode(t, gs, w)
	runs := s3dScriptRuns(t, "", "")
	s3pProcess(w)
	assert.Len(t, runs(), 1)
	got := s3pLoad(t, gs, w)
	assert.True(t, got.storedAt("s3"), "recorded as stored")
	assert.Nil(t, got.UploadPending)
	s3pAssertKept(t, w)

	// already stored: accepted as before (one HEAD, no upload), also with a
	// multipart ETag of another part size; an md5 ETag of other content is
	// not accepted and the node is uploaded again
	for _, c := range []struct {
		etag     string
		accepted bool
	}{
		{s3dMultipart(t, s3pContent, 32), true},
		{md5Of(s3pContent), true},
		{"", true},
		{md5Of("other content"), false},
	} {
		a := uid("s3d-off-stored")
		s3pNode(t, gs, a)
		gs.nodes[a].Locations = []Location{{ID: "s3", Stored: true}}
		runs := s3dScriptRuns(t, c.etag, c.etag)
		s3pProcess(a)
		r := runs()
		if assert.NotEmpty(t, r) {
			assert.Contains(t, r[0], "--verify-only")
		}
		if c.accepted {
			assert.Len(t, r, 1, "ETag %q: accepted, not uploaded", c.etag)
		} else {
			assert.Len(t, r, 2, "ETag %q: uploaded again", c.etag)
		}
		s3pAssertKept(t, a)
	}
}

// Decision 3: S3Head reports the script's exit status 4 (the store answered
// with another client error for this object) as errS3ObjectError, not as no
// answer.
func TestS3dHeadObjectError(t *testing.T) {
	s3pEnv(t)
	fakeTool(t, "boto-s3-upload.py", "echo 'Error for this object: An error occurred (403) when calling the HeadObject operation: Forbidden' >&2\nexit 4\n")
	out, found, err := S3Head(uid("s3d-head-403"), s3pLocation)
	assert.Equal(t, "", out)
	assert.False(t, found)
	assert.ErrorIs(t, err, errS3ObjectError)
	assert.ErrorContains(t, err, "Forbidden")

	fakeTool(t, "boto-s3-upload.py", "echo 'Error: An error occurred (503) when calling the HeadObject operation: Slow Down' >&2\nexit 1\n")
	_, _, err = S3Head(uid("s3d-head-503"), s3pLocation)
	assert.Error(t, err)
	assert.False(t, errors.Is(err, errS3ObjectError), "no answer: %v", err)
}

// Decision 3: a refused request for one object (e.g. 403 for this key) keeps
// that copy and is logged, but the S3 checks of the pass go on: the next
// candidates are checked and evicted. In every pass the failing copy is
// skipped and the others are tried, so it cannot starve eviction for space.
// No answer still stops the checks for the rest of the pass.
func TestS3dEvictionObjectErrorDoesNotStopPass(t *testing.T) {
	gs, b := s3pEnv(t)
	bad, ok1, ok2 := uid("s3d-objerr-bad"), uid("s3d-objerr-ok1"), uid("s3d-objerr-ok2")
	for _, id := range []string{bad, ok1, ok2} {
		s3dReleased(t, gs, id)
	}
	head := s3Head
	s3Head = func(uuid string, loc *conf.LocationConfig) (string, bool, error) {
		if uuid == bad {
			b.mu.Lock()
			b.heads = append(b.heads, uuid)
			b.mu.Unlock()
			return "", false, fmt.Errorf("%w: exit status 4: An error occurred (403) when calling the HeadObject operation: Forbidden", errS3ObjectError)
		}
		return head(uuid, loc)
	}

	inPass(t, storeIDs(gs.memStore)...)
	b.heads = nil
	assert.Equal(t, cache.GuardSkip, s3dGuard(t, bad))
	assert.Equal(t, "", s3ChecksStopped(), "checks go on")
	assert.Equal(t, cache.GuardEvict, s3dGuard(t, ok1))
	assert.True(t, cache.IsCachedCopy(bad), "kept")
	assert.True(t, lockFree(bad))

	// the next pass: the failing copy first again, then the next candidate
	inPass(t, storeIDs(gs.memStore)...)
	assert.Equal(t, cache.GuardSkip, s3dGuard(t, bad))
	assert.Equal(t, cache.GuardEvict, s3dGuard(t, ok2))
	assert.Equal(t, []string{bad, ok1, bad, ok2}, b.heads)
}

// s3dFakeBoto writes stand-ins for the boto3 and botocore modules that
// boto-s3-upload.py imports into a new directory and returns it (for
// PYTHONPATH). head_object answers as $S3D_HEAD says: {"status": 403,
// "code": "AccessDenied"} raises a ClientError with that HTTP status and
// code, {"raise": "..."} another exception (no connection), {} returns an
// object of 48 bytes with ETag "abc".
func s3dFakeBoto(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for name, src := range map[string]string{
		"botocore/__init__.py": "from . import exceptions\n",
		"botocore/exceptions.py": `class ClientError(Exception):
    def __init__(self, error_response, operation_name):
        self.response = error_response
        super().__init__('An error occurred (%s) when calling the %s operation' % (error_response.get('Error', {}).get('Code'), operation_name))
`,
		"boto3/__init__.py": `import json, os
import botocore.exceptions

class _Client:
    def head_object(self, **kw):
        spec = json.loads(os.environ['S3D_HEAD'])
        if 'raise' in spec:
            raise Exception(spec['raise'])
        if 'status' in spec:
            raise botocore.exceptions.ClientError({'Error': {'Code': spec['code'], 'Message': 'm'}, 'ResponseMetadata': {'HTTPStatusCode': spec['status']}}, 'HeadObject')
        return {'ContentLength': 48, 'ETag': '"abc"'}

def client(*a, **k):
    return _Client()
`,
		"boto3/s3/__init__.py": "",
		"boto3/s3/transfer.py": "class TransferConfig:\n    def __init__(self, **kw):\n        pass\n",
	} {
		p := filepath.Join(dir, name)
		mustOK(t, os.MkdirAll(filepath.Dir(p), 0700))
		mustOK(t, os.WriteFile(p, []byte(src), 0600))
	}
	return dir
}

// Decision 3: boto-s3-upload.py --verify-only exits with 3 for "no such
// object", 4 for another client error of the store for this request (403,
// 400), and 1 for no answer (server error, throttling, no connection); S3Head
// maps them to not found, errS3ObjectError and no answer. Runs the real
// script with python3 and stand-in boto3/botocore modules.
func TestS3dScriptHeadExitCodes(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("no python3")
	}
	s3pEnv(t)
	script, err := filepath.Abs(filepath.Join("..", "plug-ins", "boto-s3-upload.py"))
	mustOK(t, err)
	t.Setenv("PYTHONPATH", s3dFakeBoto(t))
	t.Setenv("PYTHONDONTWRITEBYTECODE", "1")
	t.Setenv("S3D_PY", py)
	t.Setenv("S3D_SCRIPT", script)
	fakeTool(t, "boto-s3-upload.py", `exec "$S3D_PY" "$S3D_SCRIPT" "$@"`+"\n")
	for _, c := range []struct {
		head      string
		exit      int
		found     bool
		objectErr bool
	}{
		{`{}`, 0, true, false},
		{`{"status": 404, "code": "404"}`, 3, false, false},
		{`{"status": 404, "code": "NoSuchKey"}`, 3, false, false},
		{`{"status": 403, "code": "403"}`, 4, false, true},
		{`{"status": 403, "code": "AccessDenied"}`, 4, false, true},
		{`{"status": 400, "code": "400"}`, 4, false, true},
		{`{"status": 500, "code": "InternalError"}`, 1, false, false},
		{`{"status": 503, "code": "SlowDown"}`, 1, false, false},
		{`{"status": 429, "code": "TooManyRequests"}`, 1, false, false},
		{`{"raise": "Could not connect to the endpoint URL"}`, 1, false, false},
	} {
		t.Setenv("S3D_HEAD", c.head)
		cmd := exec.Command(py, script, "--bucket=b", "--objectname=x.data", "--verify-only")
		out, rerr := cmd.Output()
		code := 0
		var exit *exec.ExitError
		if errors.As(rerr, &exit) {
			code = exit.ExitCode()
		} else {
			mustOK(t, rerr)
		}
		assert.Equal(t, c.exit, code, "%s: %s", c.head, scriptErr(rerr))

		hout, found, herr := S3Head("x", s3pLocation)
		assert.Equal(t, c.found, found, c.head)
		assert.Equal(t, c.objectErr, errors.Is(herr, errS3ObjectError), "%s: %v", c.head, herr)
		if c.found {
			assert.Equal(t, "48 abc\n", string(out))
			assert.Equal(t, "48 abc\n", hout)
			assert.NoError(t, herr)
		} else if c.exit == 1 {
			assert.Error(t, herr, "no answer: %s", c.head)
		}
	}
}

// Decision 4: when moving the data file into the cache fails (here: the
// cache dir cannot be created) after a confirmed upload, the node stays
// marked for the recovery sweep, and a later attempt releases it.
func TestS3dMoveToCacheFailureKeepsMark(t *testing.T) {
	gs, _ := s3pEnv(t)
	id := uid("s3d-movefail")
	s3pNode(t, gs, id)
	s3dMark(gs, id, time.Now().Add(-2*time.Hour))
	// a regular file where the node's cache dir belongs
	mustOK(t, os.MkdirAll(filepath.Dir(uuid2CachePath(id)), 0700))
	mustOK(t, os.WriteFile(uuid2CachePath(id), []byte("in the way"), 0600))

	s3pProcess(id)

	n := s3pLoad(t, gs, id)
	assert.True(t, n.storedAt("s3"), "the upload itself is recorded")
	assert.NotNil(t, n.UploadPending, "still marked for the sweep")
	fi, err := os.Lstat(dataPath(id))
	if assert.NoError(t, err) {
		assert.True(t, fi.Mode().IsRegular(), "data file in place")
	}
	_, cached := s3pCached(id)
	assert.False(t, cached)

	mustOK(t, os.Remove(uuid2CachePath(id)))
	s3pProcess(id)
	s3pAssertReleased(t, id)
	assert.Nil(t, s3pLoad(t, gs, id).UploadPending)
}

// Decision 4: an upload script that cannot run at all (its interpreter is
// missing: execve fails with ENOENT) is not taken for a missing data file:
// the error does not match fs.ErrNotExist and the node stays marked. A
// missing data file is still final.
func TestS3dScriptNotRunnableKeepsMark(t *testing.T) {
	gs, _ := s3pEnv(t)
	s3Upload = S3Upload
	dir := t.TempDir()
	mustOK(t, os.WriteFile(filepath.Join(dir, "boto-s3-upload.py"), []byte("#!/nonexistent/s3d/python\n"), 0o700))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	id := uid("s3d-noscript")
	n := s3pNode(t, gs, id)
	err, ok := S3Upload(id, n, s3pLocation)
	assert.False(t, ok)
	if assert.Error(t, err) {
		assert.False(t, errors.Is(err, fs.ErrNotExist), "%v", err)
		assert.Contains(t, err.Error(), "cannot run boto-s3-upload.py")
	}

	s3dMark(gs, id, time.Now().Add(-2*time.Hour))
	s3pProcess(id)
	assert.NotNil(t, s3pLoad(t, gs, id).UploadPending, "still marked")
	s3pAssertKept(t, id)

	// no data file: final, mark cleared
	gone := uid("s3d-noscript-nofile")
	s3pNode(t, gs, gone)
	s3dMark(gs, gone, time.Now().Add(-2*time.Hour))
	mustOK(t, os.Remove(dataPath(gone)))
	s3pProcess(gone)
	assert.Nil(t, s3pLoad(t, gs, gone).UploadPending)
}

// Decision 5: the startup sweep queues nothing before cache.Initialize has
// run (cacheInitialized), then the nodes marked before the start.
func TestS3dSweepWaitsForCacheInit(t *testing.T) {
	gs, _ := s3pEnv(t)
	UploadQueue = make(chan string, 10)
	prev := cacheInitialized
	t.Cleanup(func() { cacheInitialized = prev })
	ready := make(chan struct{})
	cacheInitialized = func() <-chan struct{} { return ready }
	id := uid("s3d-cacheinit")
	s3pNode(t, gs, id)
	s3dMark(gs, id, time.Now().Add(-2*time.Hour))

	startUploadSweep()
	time.Sleep(300 * time.Millisecond)
	assert.Empty(t, s3dQueued(), "nothing queued before cache.Initialize")

	close(ready)
	select {
	case got := <-UploadQueue:
		assert.Equal(t, id, got)
	case <-time.After(5 * time.Second):
		t.Fatal("not queued after cache.Initialize")
	}
}

// s3dInFlight returns the queued, unprocessed entries counted for id.
func s3dInFlight(id string) int {
	uploadsInFlight.Lock()
	defer uploadsInFlight.Unlock()
	return uploadsInFlight.m[id]
}

// Decision 6: the sweep does not queue a node that is still queued, being
// processed by a worker, or waiting for a release retry; it queues the
// others. Once the worker is done the node is no longer in flight.
func TestS3dSweepSkipsBusyNodes(t *testing.T) {
	gs, _ := s3pEnv(t)
	UploadQueue = make(chan string, 10)
	releaseRetryDelay = time.Hour
	old := time.Now().Add(-2 * time.Hour)
	queued, working, retrying, idle := uid("s3d-busy-queued"), uid("s3d-busy-working"), uid("s3d-busy-retry"), uid("s3d-busy-idle")
	for i, id := range []string{queued, working, retrying, idle} {
		s3pNode(t, gs, id)
		s3dMark(gs, id, old.Add(time.Duration(i)*time.Minute))
	}

	// working: taken from the queue by a worker that waits for the node lock
	unblock, entered := make(chan struct{}), make(chan struct{})
	real := lockUploadNode
	lockUploadNode = func(id string) error {
		if id == working {
			close(entered)
			<-unblock
		}
		return real(id)
	}
	assert.True(t, QueueUpload(working))
	done := make(chan struct{})
	go func() { s3pProcess(<-UploadQueue); close(done) }()
	<-entered
	assert.True(t, QueueUpload(queued))
	retryRelease(retrying, "test")

	n, err := SweepUploads(time.Now().Add(-time.Hour))
	assert.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, []string{queued, idle}, s3dQueued(), "only idle added")

	close(unblock)
	<-done
	assert.Equal(t, 0, s3dInFlight(working), "done")
	s3pAssertReleased(t, working)
	s3pProcess(queued)
	s3pProcess(idle)
	assert.Equal(t, 0, s3dInFlight(queued))
	assert.Equal(t, 0, s3dInFlight(idle))
}

// Decision 6: every way processUpload ends removes the node from the
// in-flight set (also errors that keep the mark).
func TestS3dInFlightClearedOnEveryPath(t *testing.T) {
	gs, b := s3pEnv(t)
	UploadQueue = make(chan string, 10)
	releaseRetryDelay = time.Hour // no retry queues it again here
	run := func(name string, id string, setup func(), undo func()) {
		setup()
		assert.True(t, QueueUpload(id), name)
		assert.Equal(t, 1, s3dInFlight(id), name)
		s3pProcess(<-UploadQueue)
		undo()
		assert.Equal(t, 0, s3dInFlight(id), name)
	}
	nop := func() {}
	real := lockUploadNode

	id := uid("s3d-path-lock")
	s3pNode(t, gs, id)
	run("node lock", id, func() { lockUploadNode = func(string) error { return errors.New("timeout") } }, func() { lockUploadNode = real })
	run("load fails", uid("s3d-path-missing"), nop, nop)
	id = uid("s3d-path-empty")
	s3pNode(t, gs, id)
	gs.nodes[id].File.Size = 0
	run("no file", id, nop, nop)
	id = uid("s3d-path-uploadfails")
	s3pNode(t, gs, id)
	run("upload fails", id, func() { b.uploadErr = errors.New("exit status 1") }, func() { b.uploadErr = nil })
	id = uid("s3d-path-unconfirmed")
	s3pNode(t, gs, id)
	run("not confirmed", id, func() { b.verified = false }, func() { b.verified = true })
	id = uid("s3d-path-unsaved")
	s3pNode(t, gs, id)
	run("save fails", id, func() { gs.failUpsert = errors.New("write conflict") }, func() { gs.failUpsert = nil })
	id = uid("s3d-path-released")
	s3pNode(t, gs, id)
	run("released", id, nop, nop)
	s3pAssertReleased(t, id)

	// a full queue counts nothing
	UploadQueue = make(chan string)
	assert.False(t, QueueUpload(id))
	assert.Equal(t, 0, s3dInFlight(id))
}

// Decision 7: while listIndexes does not show upload_pending_1 the sweep
// sends no query (no collection scan) and returns ErrNoUploadPendingIndex;
// it starts the build once, in the background, with its own context of
// uploadPendingIndexTimeout (not the 5 minutes of db.Ctx()); later sweeps
// skip while that build runs. A failed build is started again by the next
// sweep; once the index exists the sweep runs.
func TestS3dSweepWaitsForIndex(t *testing.T) {
	s3pEnv(t)
	UploadQueue = make(chan string, 10)
	ph, pc := hasUploadPendingIndex, createUploadPendingIndex
	t.Cleanup(func() { hasUploadPendingIndex, createUploadPendingIndex = ph, pc })
	var mu sync.Mutex
	exists, builds := false, 0
	var deadlines []time.Duration
	hasUploadPendingIndex = func() (bool, error) { mu.Lock(); defer mu.Unlock(); return exists, nil }
	release := make(chan error)
	createUploadPendingIndex = func(ctx context.Context) error {
		dl, ok := ctx.Deadline()
		mu.Lock()
		builds++
		if ok {
			deadlines = append(deadlines, time.Until(dl))
		} else {
			deadlines = append(deadlines, 0)
		}
		mu.Unlock()
		err := <-release
		if err == nil {
			mu.Lock()
			exists = true
			mu.Unlock()
		}
		return err
	}
	sent := useFakeFind(t, func(bson.D) []any { return nil }, nil)
	waitBuild := func() {
		t.Helper()
		for start := time.Now(); uploadPendingIndexBuilding(); time.Sleep(5 * time.Millisecond) {
			if time.Since(start) > 5*time.Second {
				t.Fatal("build does not end")
			}
		}
	}
	buildsSoFar := func() int { mu.Lock(); defer mu.Unlock(); return builds }

	n, err := SweepUploads(time.Now())
	assert.ErrorIs(t, err, ErrNoUploadPendingIndex)
	assert.Equal(t, 0, n)
	_, err = SweepUploads(time.Now())
	assert.ErrorIs(t, err, ErrNoUploadPendingIndex, "skipped while building")
	assert.Empty(t, *sent, "no query without the index")
	assert.Eventually(t, func() bool { return buildsSoFar() == 1 }, 5*time.Second, 5*time.Millisecond)
	mu.Lock()
	assert.InDelta(t, float64(uploadPendingIndexTimeout), float64(deadlines[0]), float64(time.Minute), "own context, long timeout")
	mu.Unlock()
	assert.Equal(t, 24*time.Hour, uploadPendingIndexTimeout)

	release <- errors.New("interrupted")
	waitBuild()
	_, err = SweepUploads(time.Now())
	assert.ErrorIs(t, err, ErrNoUploadPendingIndex)
	assert.Eventually(t, func() bool { return buildsSoFar() == 2 }, 5*time.Second, 5*time.Millisecond, "started again")
	release <- nil
	waitBuild()

	_, err = SweepUploads(time.Now())
	assert.NoError(t, err)
	assert.Len(t, *sent, 1, "the sweep runs once the index exists")
	assert.Equal(t, 2, buildsSoFar())
}

// Decision 8: a path import (SetFileFromPath through Update) and completed
// parts (SetFileFromParts) mark the node, save the mark with it and queue
// it, only with auto_upload_release.
func TestS3dSetFileFromPathAndPartsSaveMark(t *testing.T) {
	gs, _ := s3pEnv(t)
	base := importLayout(t)
	src := filepath.Join(base, "import/sub/f.txt")
	for _, rel := range []bool{true, false} {
		conf.AUTO_UPLOAD_RELEASE = rel
		UploadQueue = make(chan string, 10)
		before := time.Now()
		check := func(name, id string) {
			t.Helper()
			n := s3pLoad(t, gs, id)
			if rel {
				if assert.NotNil(t, n.UploadPending, "%s: mark saved", name) {
					assert.False(t, n.UploadPending.Before(before), name)
				}
			} else {
				assert.Nil(t, n.UploadPending, "%s: release off", name)
			}
			assert.Equal(t, []string{id}, s3dQueued(), name)
		}

		p := New("")
		mustOK(t, p.Mkdir())
		t.Cleanup(func() { os.RemoveAll(p.Path()) })
		mustOK(t, p.Update(map[string]string{"path": src, "action": "copy_file"}, file.FormFiles{}, true))
		check("SetFileFromPath", p.Id)

		id := uid(fmt.Sprintf("s3d-parts-%t", rel))
		n := &Node{Id: id, Indexes: Indexes{}, File: fileWith(map[string]string{}, "")}
		mustOK(t, n.Mkdir())
		t.Cleanup(func() { os.RemoveAll(n.Path()) })
		mustOK(t, os.MkdirAll(filepath.Join(uuid2Path(id), "parts"), 0700))
		mustOK(t, os.WriteFile(filepath.Join(uuid2Path(id), "parts", "1"), []byte(s3pContent), 0600))
		gs.mu.Lock()
		gs.nodes[id] = copyNode(n)
		gs.mu.Unlock()
		locker.FileLockMgr.Add(id)
		t.Cleanup(func() { locker.FileLockMgr.Remove(id) })
		SetFileFromParts(id, "", 1, false)
		assert.Nil(t, locker.FileLockMgr.Get(id), "parts closed without error")
		assert.Equal(t, int64(len(s3pContent)), s3pLoad(t, gs, id).File.Size)
		check("SetFileFromParts", id)
	}
}

// When the store refuses every check (credentials, policy), the checks of the
// pass stop after maxS3ObjectErrors in a row; an answer in between ends the row.
func TestS3dEvictionManyObjectErrorsStopPass(t *testing.T) {
	gs, b := s3pEnv(t)
	var ids []string
	for i := 0; i < maxS3ObjectErrors+2; i++ {
		id := uid(fmt.Sprintf("s3d-objerrs-%d", i))
		s3dReleased(t, gs, id)
		ids = append(ids, id)
	}
	good := uid("s3d-objerrs-good")
	s3dReleased(t, gs, good)
	head := s3Head
	s3Head = func(uuid string, loc *conf.LocationConfig) (string, bool, error) {
		if uuid == good {
			return head(uuid, loc)
		}
		b.mu.Lock()
		b.heads = append(b.heads, uuid)
		b.mu.Unlock()
		return "", false, fmt.Errorf("%w: exit status 4: An error occurred (403) when calling the HeadObject operation: Forbidden", errS3ObjectError)
	}

	// a row of refusals, one short of the limit, then an answer: the checks go on
	inPass(t, storeIDs(gs.memStore)...)
	b.heads = nil
	for _, id := range ids[:maxS3ObjectErrors-1] {
		assert.Equal(t, cache.GuardSkip, s3dGuard(t, id))
	}
	assert.Equal(t, cache.GuardEvict, s3dGuard(t, good))
	assert.Equal(t, cache.GuardSkip, s3dGuard(t, ids[0]))
	assert.Equal(t, "", s3ChecksStopped(), "the answer ended the row")

	// a new pass: the limit is reached, the remaining copies are kept without a check
	inPass(t, storeIDs(gs.memStore)...)
	b.heads = nil
	for _, id := range ids {
		assert.Equal(t, cache.GuardSkip, s3dGuard(t, id))
		assert.True(t, cache.IsCachedCopy(id), "kept")
	}
	assert.NotEqual(t, "", s3ChecksStopped())
	assert.Equal(t, ids[:maxS3ObjectErrors], b.heads, "no check after the limit")
}
