package node

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/stretchr/testify/assert"
)

// na2Nodes creates n nodes (naNode) marked one after the other and returns
// their ids.
func na2Nodes(t *testing.T, prefix string, n int) []string {
	t.Helper()
	ids := []string{}
	for i := 0; i < n; i++ {
		id := uid(fmt.Sprintf("%s-%d", prefix, i))
		naNode(t, id, false)
		ids = append(ids, id)
		time.Sleep(time.Millisecond)
	}
	return ids
}

// na2PassSettings replaces archiveBatch and archiveInterval for a test.
func na2PassSettings(t *testing.T, batch int, interval time.Duration) {
	t.Helper()
	prevBatch, prevInterval := archiveBatch, archiveInterval
	t.Cleanup(func() { archiveBatch, archiveInterval = prevBatch, prevInterval })
	archiveBatch, archiveInterval = batch, interval
}

// One pass keeps reading batches until no record is due: with batches of 2,
// 5 marked nodes are all uploaded in one pass (3 batches and one empty
// read), each once.
func TestNaPassTakesBatchesUntilNoneDue(t *testing.T) {
	e := naEnv(t)
	na2PassSettings(t, 2, 10*time.Minute)
	ids := na2Nodes(t, "na2-batches", 5)

	done, err := RunNodeArchives(time.Now().Add(2 * time.Minute))
	assert.NoError(t, err)
	assert.Equal(t, 5, done)
	assert.Equal(t, 5, e.b.count(), "each node uploaded once")
	for _, id := range ids {
		r, _ := e.m.rec(id)
		assert.Nil(t, r.DirtySince, id)
	}
	assert.Equal(t, 4, e.m.dues)
}

// A node saved while its archive is uploaded stays marked but is not taken
// again by the same pass, also when more batches follow.
func TestNaPassTakesNodeOncePerPass(t *testing.T) {
	e := naEnv(t)
	na2PassSettings(t, 1, 10*time.Minute)
	ids := na2Nodes(t, "na2-once", 3)
	saved, err := Load(ids[0])
	mustOK(t, err)
	var once sync.Once
	e.b.during = func() {
		once.Do(func() {
			saved.Attributes = map[string]interface{}{"changed": true}
			mustOK(t, saved.Save())
		})
	}
	done, err := RunNodeArchives(time.Now().Add(2 * time.Minute))
	assert.NoError(t, err)
	assert.Equal(t, 3, done)
	assert.Equal(t, 3, e.b.count(), "no node uploaded twice in the pass")
	r, _ := e.m.rec(ids[0])
	assert.NotNil(t, r.DirtySince, "saved during the upload: still marked for the next pass")
}

// At most archiveParallel (4) records are handled at the same time: with 6
// due records, 4 uploads run together and the 5th starts only after one of
// them has ended.
func TestNaPassHandlesFourAtATime(t *testing.T) {
	e := naEnv(t)
	na2Nodes(t, "na2-parallel", 6)
	var mu sync.Mutex
	running, most := 0, 0
	release := make(chan struct{})
	e.b.during = func() {
		mu.Lock()
		running++
		if running > most {
			most = running
		}
		mu.Unlock()
		<-release
		mu.Lock()
		running--
		mu.Unlock()
	}
	result := make(chan int, 1)
	go func() {
		done, err := RunNodeArchives(time.Now().Add(2 * time.Minute))
		assert.NoError(t, err)
		result <- done
	}()
	deadline := time.Now().Add(5 * time.Second)
	for e.b.count() < archiveParallel && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, archiveParallel, e.b.count(), "4 started, the others wait")
	close(release)
	assert.Equal(t, 6, <-result)
	assert.Equal(t, 6, e.b.count())
	assert.Equal(t, archiveParallel, most)
}

// A failure that ends the pass lets the records already running finish and
// starts no other: with 6 due records and every upload failing, 4 are tried.
func TestNaPassStopStartsNoMore(t *testing.T) {
	e := naEnv(t)
	na2Nodes(t, "na2-stop", 6)
	e.b.err = errors.New("Could not connect")
	done, err := RunNodeArchives(time.Now().Add(2 * time.Minute))
	assert.ErrorContains(t, err, "pass stopped at node")
	assert.Zero(t, done)
	assert.Equal(t, archiveParallel, e.b.count())
}

// The pass starts no record once its time budget (archiveInterval) is used
// up: the running ones are finished, the rest waits for the next pass.
func TestNaPassTimeBudget(t *testing.T) {
	e := naEnv(t)
	na2PassSettings(t, 10, 50*time.Millisecond)
	ids := na2Nodes(t, "na2-budget", 6)
	e.b.during = func() { time.Sleep(150 * time.Millisecond) }
	done, err := RunNodeArchives(time.Now().Add(2 * time.Minute))
	assert.NoError(t, err)
	assert.Equal(t, archiveParallel, done, "the first 4 started at once, then the budget was used up")
	marked := 0
	for _, id := range ids {
		if r, _ := e.m.rec(id); r.DirtySince != nil {
			marked++
		}
	}
	assert.Equal(t, 2, marked, "left for the next pass")

	// the same with one record per batch: no further batch is read
	e.b.during = func() { time.Sleep(150 * time.Millisecond) }
	archiveBatch = 1
	dues := e.m.dues
	done, err = RunNodeArchives(time.Now().Add(2 * time.Minute))
	assert.NoError(t, err)
	assert.Equal(t, 1, done)
	assert.Equal(t, dues+1, e.m.dues)
}

// A pass started while another one runs does nothing and says so.
func TestNaPassNoOverlap(t *testing.T) {
	e := naEnv(t)
	na2Nodes(t, "na2-overlap", 1)
	entered, release := make(chan struct{}), make(chan struct{})
	e.b.during = func() {
		close(entered)
		<-release
	}
	first := make(chan error, 1)
	go func() {
		_, err := RunNodeArchives(time.Now().Add(2 * time.Minute))
		first <- err
	}()
	<-entered
	dues := e.m.dues
	done, err := RunNodeArchives(time.Now().Add(2 * time.Minute))
	assert.ErrorContains(t, err, "another pass is still running")
	assert.Zero(t, done)
	assert.Equal(t, dues, e.m.dues, "nothing read")
	close(release)
	assert.NoError(t, <-first)
	assert.Equal(t, 1, e.b.count())
}

// An archive upload whose script does not end within archiveScriptTimeout
// is killed and counts as a failed try with back-off; the error text does
// not speak of a data file.
func TestNaArchiveUploadTimeout(t *testing.T) {
	e := naEnv(t)
	prevTimeout := archiveScriptTimeout
	t.Cleanup(func() { archiveScriptTimeout = prevTimeout })
	archiveScriptTimeout = 200 * time.Millisecond
	s3UploadArchive = S3UploadObject
	conf.LocationsMap["s3"].Region = "r"
	fakeTool(t, "boto-s3-upload.py", "sleep 30\n")
	id := na2Nodes(t, "na2-timeout", 1)[0]
	now := time.Now().Add(2 * time.Minute)

	begin := time.Now()
	_, err := RunNodeArchives(now)
	assert.NoError(t, err, "a timeout of one object does not end the pass")
	assert.Less(t, time.Since(begin), 10*time.Second, "the script was killed")
	r, _ := e.m.rec(id)
	assert.Equal(t, 1, r.Tries)
	assert.Contains(t, r.LastError, "not finished within the time limit (200ms)")
	assert.NotContains(t, r.LastError, "data file")
	assert.True(t, r.NextTry.Equal(now.Add(archiveBackoff)), "next try %s", r.NextTry)
	assert.NotNil(t, r.DirtySince, "still marked")
}

// The upload of a data file (S3Upload) is not bounded by
// archiveScriptTimeout: a script that takes longer still confirms it.
func TestNaDataUploadNotBoundByArchiveTimeout(t *testing.T) {
	useLogger()
	prevTimeout, prevRel := archiveScriptTimeout, conf.AUTO_UPLOAD_RELEASE
	t.Cleanup(func() { archiveScriptTimeout, conf.AUTO_UPLOAD_RELEASE = prevTimeout, prevRel })
	archiveScriptTimeout = 50 * time.Millisecond
	conf.AUTO_UPLOAD_RELEASE = false
	prevData := conf.PATH_DATA
	t.Cleanup(func() { conf.PATH_DATA = prevData })
	conf.PATH_DATA = t.TempDir()
	id := uid("na2-data-upload")
	n := &Node{Id: id, Indexes: Indexes{}, File: fileWith(map[string]string{}, "")}
	mustOK(t, os.MkdirAll(getPath(id), 0700))
	mustOK(t, os.WriteFile(filepath.Join(getPath(id), id+".data"), []byte("data file"), 0600))
	fakeTool(t, "boto-s3-upload.py", `sleep 0.5
for a in "$@"; do case "$a" in --filepath=*) f="${a#--filepath=}";; esac; done
wc -c < "$f" | tr -d ' '
`)
	err, verified := S3Upload(id, n, s3pLocation)
	assert.NoError(t, err)
	assert.True(t, verified)
}

// The error of an archive upload the store's ETag cannot confirm names the
// object and does not speak of a data file; the one of a data file still
// says that the data file stays a local file.
func TestNaUnverifiableArchiveErrorText(t *testing.T) {
	useLogger()
	prevRel, prevData := conf.AUTO_UPLOAD_RELEASE, conf.PATH_DATA
	t.Cleanup(func() { conf.AUTO_UPLOAD_RELEASE, conf.PATH_DATA = prevRel, prevData })
	conf.AUTO_UPLOAD_RELEASE = true
	conf.PATH_DATA = t.TempDir()
	path := filepath.Join(conf.PATH_DATA, "a.node.zip")
	mustOK(t, os.WriteFile(path, []byte("archive bytes"), 0600))
	// an ETag of neither form: not verifiable
	fakeTool(t, "boto-s3-upload.py", `for a in "$@"; do case "$a" in --filepath=*) f="${a#--filepath=}";; esac; done
echo "$(wc -c < "$f" | tr -d ' ') not-an-etag"
`)
	_, err := S3UploadObject("a.node.zip", path, s3pLocation)
	if assert.ErrorIs(t, err, errS3Unverifiable) {
		assert.Contains(t, err.Error(), "a.node.zip uploaded to")
		assert.NotContains(t, err.Error(), "data file")
	}

	id := uid("na2-unverifiable-data")
	n := &Node{Id: id, Indexes: Indexes{}, File: fileWith(map[string]string{}, "")}
	mustOK(t, os.MkdirAll(getPath(id), 0700))
	mustOK(t, os.WriteFile(filepath.Join(getPath(id), id+".data"), []byte("data file"), 0600))
	err, _ = S3Upload(id, n, s3pLocation)
	if assert.ErrorIs(t, err, errS3Unverifiable) {
		assert.True(t, strings.Contains(err.Error(), "the data file stays a local file"), err.Error())
	}
}
