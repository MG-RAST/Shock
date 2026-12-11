package node

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/cache"
	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/MG-RAST/Shock/shock-server/db"
	"github.com/MG-RAST/Shock/shock-server/node/file"
	"github.com/stretchr/testify/assert"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// s3dSmallParts makes s3pContent (48 bytes) a multipart object of three
// 16-byte parts for the rest of the test.
func s3dSmallParts(t *testing.T) {
	t.Helper()
	pt, pc := s3MultipartThreshold, s3MultipartChunk
	t.Cleanup(func() { s3MultipartThreshold, s3MultipartChunk = pt, pc })
	s3MultipartThreshold, s3MultipartChunk = 16, 16
}

// s3dMultipart is the multipart ETag of content in parts of partSize bytes.
func s3dMultipart(t *testing.T, content string, partSize int64) string {
	t.Helper()
	etag, err := multipartETag(strings.NewReader(content), int64(len(content)), partSize)
	mustOK(t, err)
	return etag
}

// Known vectors, computed with python3 hashlib: md5 of the concatenated
// binary md5s of the parts, "-<parts>".
func TestS3dMultipartETagVectors(t *testing.T) {
	for _, c := range []struct {
		content  string
		partSize int64
		want     string
	}{
		{"0123456789", 4, "61e3716e3a7767581863b67c4e785584-3"},
		{"0123456789", 5, "9a6dbec798b1bfe66cc7659d2bb41720-2"},
		{"0123456789", 10, "8e938564cd1410f0ec1c1781466a6738-1"},
	} {
		got, err := multipartETag(strings.NewReader(c.content), int64(len(c.content)), c.partSize)
		assert.NoError(t, err)
		assert.Equal(t, c.want, got, "%q in parts of %d", c.content, c.partSize)
	}

	// s3ETag with the defaults: below 8 MiB the md5, from 8 MiB on 8 MiB parts
	const mib = 1 << 20
	etag, err := s3ETag(strings.NewReader("0123456789"), 10)
	assert.NoError(t, err)
	assert.Equal(t, "781e5e245d69b566979b86e28d23f2c7", etag)
	a := bytes.Repeat([]byte("a"), 8*mib+1)
	etag, err = s3ETag(bytes.NewReader(a), int64(len(a)))
	assert.NoError(t, err)
	assert.Equal(t, "b62778a5dbf858d29ac84f718e3a8374-2", etag)
	m := make([]byte, 16*mib)
	for i := range m {
		m[i] = byte(i % 251)
	}
	etag, err = s3ETag(bytes.NewReader(m), int64(len(m)))
	assert.NoError(t, err)
	assert.Equal(t, "c6f57ab91799c96d38c98664ee613a41-2", etag)

	// the threshold itself is multipart (boto3: size >= threshold)
	s3MultipartThreshold, s3MultipartChunk = 10, 4
	etag, err = s3ETag(strings.NewReader("0123456789"), 10)
	s3MultipartThreshold, s3MultipartChunk = 8*mib, 8*mib
	assert.NoError(t, err)
	assert.Equal(t, "61e3716e3a7767581863b67c4e785584-3", etag)

	// a file shorter than the node is an error, not an ETag
	_, err = multipartETag(strings.NewReader("01234"), 10, 4)
	assert.Error(t, err)
	_, err = s3ETag(strings.NewReader("01234"), 10)
	assert.Error(t, err)

	// part size: 8 MiB, doubled until at most 10000 parts (as boto3 does)
	for size, want := range map[int64]int64{1: 8 * mib, 8 * mib * 10000: 8 * mib, 8*mib*10000 + 1: 16 * mib, 5 << 40: 1024 * mib} {
		assert.Equal(t, want, s3PartSize(size), "size %d", size)
	}
}

// S3Upload tells the script the threshold and the part size it verifies the
// ETag with (so they cannot drift apart), and confirms a multipart object
// only with the ETag of the content; an ETag of another form is an error
// wrapping errS3Unverifiable, and so is another ETag of the right form after
// the second upload (see TestS3dUploadETagMismatchIsFinal).
func TestS3dUploadVerifiesMultipartETag(t *testing.T) {
	gs, _ := s3pEnv(t)
	s3dSmallParts(t)
	id := uid("s3d-upload-multipart")
	n := s3pNode(t, gs, id)
	args := filepath.Join(t.TempDir(), "args")
	t.Setenv("S3D_ARGS", args)
	t.Setenv("S3D_ETAG", s3dMultipart(t, s3pContent, 16))
	fakeTool(t, "boto-s3-upload.py", `echo "$@" > "$S3D_ARGS"
echo 48 "$S3D_ETAG"
`)

	err, ok := S3Upload(id, n, s3pLocation)
	assert.NoError(t, err)
	assert.True(t, ok)
	got, _ := os.ReadFile(args)
	assert.Contains(t, string(got), " --multipart-threshold=16 --multipart-chunksize=16")

	for _, c := range []struct {
		name         string
		etag         string
		unverifiable bool
	}{
		{"multipart ETag of other content", s3dMultipart(t, strings.ToUpper(s3pContent), 16), true},
		{"other part size", s3dMultipart(t, s3pContent, 32), true},
		{"md5 of the content (single part)", md5Of(s3pContent), true},
		{"SSE-KMS-like ETag", "0x8D9ABC", true},
	} {
		t.Setenv("S3D_ETAG", c.etag)
		err, ok := S3Upload(id, n, s3pLocation)
		assert.False(t, ok, c.name)
		assert.Equal(t, c.unverifiable, errors.Is(err, errS3Unverifiable), "%s: %v", c.name, err)
	}
}

// S3Head: the exit status 3 of the script means no such object (an answer),
// any other failure and a script that does not finish within s3HeadTimeout
// mean no answer.
func TestS3dHeadAnswers(t *testing.T) {
	s3pEnv(t)
	s3HeadTimeout = 300 * time.Millisecond
	for _, c := range []struct {
		name, body string
		found      bool
		err        string
	}{
		{"found", "echo 48 abc\n", true, ""},
		{"no such object", "echo 'Object not found: 404' >&2\nexit 3\n", false, ""},
		{"connection error", "echo 'EndpointConnectionError: Could not connect' >&2\nexit 1\n", false, "Could not connect"},
		{"hangs", "exec sleep 10\n", false, "no answer within 300ms"},
	} {
		t.Run(c.name, func(t *testing.T) {
			fakeTool(t, "boto-s3-upload.py", c.body)
			start := time.Now()
			out, found, err := S3Head(uid("s3d-head"), s3pLocation)
			assert.Less(t, time.Since(start), 3*time.Second)
			assert.Equal(t, c.found, found)
			if c.err == "" {
				assert.NoError(t, err)
			} else if assert.Error(t, err) {
				assert.Contains(t, err.Error(), c.err)
			}
			if c.found {
				assert.Equal(t, "48 abc\n", out)
			}
		})
	}
}

// A(1): a node already marked stored is released only if S3Verify confirms
// the object with the size and the ETag of the content, here the real
// S3Verify against the bucket stand-in. A missing object, another size or
// another ETag (single-part md5 or multipart) are not released; the worker
// uploads again, and if that fails the file stays and the node stays marked
// for the recovery sweep. Once the object is right the file is released and
// the confirmed ETag recorded.
func TestS3dAlreadyStoredReleaseRefused(t *testing.T) {
	for _, multipart := range []bool{false, true} {
		t.Run(fmt.Sprintf("multipart=%t", multipart), func(t *testing.T) {
			gs, b := s3pEnv(t)
			s3Verify = S3Verify
			good := md5Of(s3pContent)
			if multipart {
				s3dSmallParts(t)
				good = s3dMultipart(t, s3pContent, 16)
			}
			b.uploadErr = errors.New("exit status 1")
			mark := time.Now().Add(-time.Hour)
			for _, c := range []struct {
				name  string
				setup func(id string)
			}{
				{"missing", func(id string) {}},
				{"other size", func(id string) { b.objects[id] = s3pContent[1:] }},
				{"other ETag", func(id string) {
					b.objects[id] = s3pContent
					b.etags[id] = md5Of("other content")
					if multipart {
						b.etags[id] = s3dMultipart(t, strings.ToUpper(s3pContent), 16)
					}
				}},
			} {
				id := uid(fmt.Sprintf("s3d-stored-%s-%t", c.name, multipart))
				s3pNode(t, gs, id)
				gs.nodes[id].Locations = []Location{{ID: "s3", Stored: true}}
				gs.nodes[id].UploadPending = &mark
				c.setup(id)

				s3pProcess(id)

				s3pAssertKept(t, id)
				n := s3pLoad(t, gs, id)
				assert.NotNil(t, n.UploadPending, "%s: still marked for the sweep", c.name)
				assert.Equal(t, "", n.Locations[0].ETag, c.name)
			}
			assert.Equal(t, 3, b.uploadCount(), "each one uploaded again")

			// the upload works but the object keeps another ETag: not released
			b.uploadErr = nil
			id := uid(fmt.Sprintf("s3d-stored-other ETag-%t", multipart))
			s3pProcess(id)
			s3pAssertKept(t, id)
			assert.Equal(t, "", s3pLoad(t, gs, id).Locations[0].ETag)

			// the right object: released, ETag recorded and saved, mark cleared
			ok := uid(fmt.Sprintf("s3d-stored-ok-%t", multipart))
			s3pNode(t, gs, ok)
			gs.nodes[ok].Locations = []Location{{ID: "s3", Stored: true}}
			gs.nodes[ok].UploadPending = &mark
			b.objects[ok] = s3pContent
			b.etags[ok] = good // what the store reports for the right object
			uploads := b.uploadCount()
			s3pProcess(ok)
			s3pAssertReleased(t, ok)
			assert.Equal(t, uploads, b.uploadCount(), "not uploaded again")
			n := s3pLoad(t, gs, ok)
			assert.Equal(t, good, n.Locations[0].ETag)
			assert.Nil(t, n.UploadPending)
		})
	}
}

// s3dReleased stores node id, uploads and releases it (ETag recorded) and
// returns the node as stored.
func s3dReleased(t *testing.T, gs *guardStore, id string) *Node {
	t.Helper()
	s3pNode(t, gs, id)
	s3pProcess(id)
	s3pAssertReleased(t, id)
	n := s3pLoad(t, gs, id)
	if !assert.NotEqual(t, "", n.Locations[0].ETag, "ETag recorded") {
		t.FailNow()
	}
	return n
}

// s3dGuard runs the eviction guard on id and evicts on GuardEvict.
func s3dGuard(t *testing.T, id string) cache.Decision {
	t.Helper()
	d, release := cacheEvictionGuard(id)
	if d == cache.GuardEvict {
		evicted, err := cache.Evict(id)
		release()
		assert.NoError(t, err)
		assert.True(t, evicted)
	}
	return d
}

// A(2): with auto_upload_release the guard evicts a released copy only after
// a HEAD request shows the object with the node's size and the ETag recorded
// at the release; a missing object, another size or another ETag keep it.
func TestS3dEvictionVerifiesObject(t *testing.T) {
	gs, b := s3pEnv(t)
	ok := uid("s3d-evict-ok")
	missing := uid("s3d-evict-missing")
	short := uid("s3d-evict-short")
	other := uid("s3d-evict-other")
	for _, id := range []string{ok, missing, short, other} {
		s3dReleased(t, gs, id)
	}
	delete(b.objects, missing)
	b.objects[short] = s3pContent[1:]
	b.etags[other] = md5Of("other content")
	inPass(t, storeIDs(gs.memStore)...)
	b.heads = nil

	assert.Equal(t, cache.GuardEvict, s3dGuard(t, ok))
	for _, id := range []string{missing, short, other} {
		assert.Equal(t, cache.GuardSkip, s3dGuard(t, id), id)
		assert.True(t, cache.IsCachedCopy(id), "kept: %s", id)
		assert.True(t, lockFree(id))
	}
	assert.Equal(t, []string{ok, missing, short, other}, b.heads, "one HEAD per candidate")
	assert.Empty(t, conf.TransitMap)

	// an object of the right size whose ETag is not the recorded one, while
	// the recorded one is the md5: kept (the recorded ETag rules)
	b.objects[short] = s3pContent
	b.etags[short] = s3dMultipart(t, s3pContent, 16)
	assert.Equal(t, cache.GuardSkip, s3dGuard(t, short))

	// without auto_upload_release nothing is asked (eviction as before)
	conf.AUTO_UPLOAD_RELEASE = false
	heads := b.headCount()
	assert.Equal(t, cache.GuardEvict, s3dGuard(t, other))
	assert.Equal(t, heads, b.headCount())
}

// A(2): the first check without an answer keeps the copy and stops the S3
// checks for the rest of the pass, so the pass does not wait on an
// unreachable store once per copy; the next pass checks again.
func TestS3dEvictionStoreUnreachable(t *testing.T) {
	gs, b := s3pEnv(t)
	first, second := uid("s3d-unreach-1"), uid("s3d-unreach-2")
	s3dReleased(t, gs, first)
	s3dReleased(t, gs, second)
	inPass(t, storeIDs(gs.memStore)...)
	b.heads = nil
	b.headErr = errors.New("EndpointConnectionError: Could not connect")

	assert.Equal(t, cache.GuardSkip, s3dGuard(t, first))
	assert.Equal(t, cache.GuardSkip, s3dGuard(t, second))
	assert.Equal(t, []string{first}, b.heads, "no check after the first failure")
	assert.True(t, cache.IsCachedCopy(first) && cache.IsCachedCopy(second), "both kept")
	assert.True(t, lockFree(first) && lockFree(second))

	b.headErr = nil
	inPass(t, storeIDs(gs.memStore)...)
	assert.Equal(t, cache.GuardEvict, s3dGuard(t, second))
	assert.Equal(t, []string{first, second}, b.heads)
}

// The same through the real S3Head and a script that hangs: the reaper pass
// waits s3HeadTimeout once, then goes on without checking (and evicting)
// further copies.
func TestS3dEvictionStoreHangs(t *testing.T) {
	gs, _ := s3pEnv(t)
	ids := []string{uid("s3d-hang-1"), uid("s3d-hang-2"), uid("s3d-hang-3")}
	for _, id := range ids {
		s3dReleased(t, gs, id)
	}
	inPass(t, storeIDs(gs.memStore)...)
	s3Head, s3HeadTimeout = S3Head, 300*time.Millisecond
	runs := filepath.Join(t.TempDir(), "runs")
	t.Setenv("S3D_RUNS", runs)
	fakeTool(t, "boto-s3-upload.py", "echo run >> \"$S3D_RUNS\"\nexec sleep 10\n")

	start := time.Now()
	for _, id := range ids {
		assert.Equal(t, cache.GuardSkip, s3dGuard(t, id), id)
		assert.True(t, cache.IsCachedCopy(id), id)
	}
	assert.Less(t, time.Since(start), 3*time.Second)
	got, _ := os.ReadFile(runs)
	assert.Equal(t, "run\n", string(got), "one script run in the pass")
}

// A(2)/B: a copy released without a recorded ETag (older version, failed
// save) is checked against the node's md5 for a single-part object and
// against the ETag computed from the cached copy for a multipart one; with a
// recorded ETag the cached copy is not read.
func TestS3dEvictionWithoutRecordedETag(t *testing.T) {
	gs, b := s3pEnv(t)
	s3dSmallParts(t)
	single, multi, wrong, recorded := uid("s3d-norec-single"), uid("s3d-norec-multi"), uid("s3d-norec-wrong"), uid("s3d-rec-unreadable")
	for _, id := range []string{single, multi, wrong, recorded} {
		s3dReleased(t, gs, id)
	}
	for _, id := range []string{single, multi, wrong} {
		gs.nodes[id].Locations[0].ETag = ""
	}
	b.etags[multi] = s3dMultipart(t, s3pContent, 16)
	b.etags[wrong] = s3dMultipart(t, strings.ToUpper(s3pContent), 16)
	gs.nodes[recorded].Locations[0].ETag = s3dMultipart(t, s3pContent, 16)
	b.etags[recorded] = s3dMultipart(t, s3pContent, 16)
	mustOK(t, os.Chmod(cachePath(recorded), 0))
	inPass(t, storeIDs(gs.memStore)...)

	assert.Equal(t, cache.GuardEvict, s3dGuard(t, single), "md5 ETag = node md5")
	assert.Equal(t, cache.GuardEvict, s3dGuard(t, multi), "computed from the cached copy")
	assert.Equal(t, cache.GuardSkip, s3dGuard(t, wrong))
	assert.True(t, cache.IsCachedCopy(wrong))
	assert.Equal(t, cache.GuardEvict, s3dGuard(t, recorded), "recorded ETag, the unreadable copy is not read")
}

// s3dQueued drains UploadQueue and returns what was in it.
func s3dQueued() (ids []string) {
	for {
		select {
		case id := <-UploadQueue:
			ids = append(ids, id)
		default:
			return ids
		}
	}
}

// s3dMark marks node id as queued at t in the store.
func s3dMark(gs *guardStore, id string, at time.Time) {
	gs.mu.Lock()
	defer gs.mu.Unlock()
	gs.nodes[id].UploadPending = &at
}

// C: the sweep queues the nodes still marked before the cutoff: one that was
// never queued (lost at a restart or dropped from a full queue), one whose
// release was refused until its retries ran out, one whose release was
// interrupted by a crash (leftovers in the cache dir). Each is released by
// the queued attempt and its mark cleared. A node marked after the cutoff, an
// unmarked node and a node refused for good (mark cleared) are not queued.
func TestS3dSweepQueuesUnfinished(t *testing.T) {
	gs, b := s3pEnv(t)
	UploadQueue = make(chan string, 10)
	old := time.Now().Add(-2 * time.Hour)

	lost := uid("s3d-sweep-lost")
	s3pNode(t, gs, lost)
	s3dMark(gs, lost, old)

	refused := uid("s3d-sweep-refused")
	s3pNode(t, gs, refused)
	s3dMark(gs, refused, old.Add(time.Minute))
	verify := s3Verify
	s3Verify = func(string, *Node, *conf.LocationConfig) (bool, string) { return false, "" }
	s3pProcess(refused)
	for i := 1; i < releaseAttempts; i++ {
		if !assert.True(t, s3pNext(t, refused), "attempt %d", i+1) {
			return
		}
		s3pProcess(refused)
	}
	s3pNoNext(t, refused)
	s3Verify = verify
	s3pAssertKept(t, refused)
	assert.NotNil(t, s3pLoad(t, gs, refused).UploadPending, "still marked after the retries ran out")

	crashed := uid("s3d-sweep-crashed")
	s3pNode(t, gs, crashed)
	gs.nodes[crashed].Locations = []Location{{ID: "s3", Stored: true}}
	b.objects[crashed] = s3pContent
	s3dMark(gs, crashed, old.Add(2*time.Minute))
	mustOK(t, os.MkdirAll(uuid2CachePath(crashed), 0700))
	mustOK(t, os.WriteFile(cachePath(crashed), []byte("partial"), 0600))
	mustOK(t, os.WriteFile(filepath.Join(uuid2CachePath(crashed), ".release-1.tmp"), []byte("part"), 0600))
	mustOK(t, os.Symlink("nowhere", filepath.Join(uuid2Path(crashed), "."+crashed+".data.release-link")))

	recent := uid("s3d-sweep-recent")
	s3pNode(t, gs, recent)
	s3dMark(gs, recent, time.Now())
	unmarked := uid("s3d-sweep-unmarked")
	s3pNode(t, gs, unmarked)
	final := uid("s3d-sweep-final")
	s3pNode(t, gs, final)
	gs.nodes[final].File.Checksum = map[string]string{}
	s3dMark(gs, final, old)
	s3pProcess(final)
	assert.Nil(t, s3pLoad(t, gs, final).UploadPending, "refused for good: mark cleared")
	s3dQueued()

	queued, err := SweepUploads(time.Now().Add(-time.Hour))
	assert.NoError(t, err)
	assert.Equal(t, 3, queued)
	got := s3dQueued()
	assert.Equal(t, []string{lost, refused, crashed}, got, "oldest mark first")
	for _, id := range got {
		s3pProcess(id)
		s3pAssertReleased(t, id) // also: no leftover in the cache dir
		assert.Nil(t, s3pLoad(t, gs, id).UploadPending, id)
	}
	_, err = os.Lstat(filepath.Join(uuid2Path(crashed), "."+crashed+".data.release-link"))
	assert.True(t, os.IsNotExist(err), "leftover link removed")

	queued, err = SweepUploads(time.Now().Add(-time.Hour))
	assert.NoError(t, err)
	assert.Equal(t, 0, queued, "nothing left")

	// without a queue (auto_upload off) the sweep stops with an error
	UploadQueue = nil
	s3dMark(gs, unmarked, old)
	_, err = SweepUploads(time.Now())
	assert.ErrorIs(t, err, errNoUploadQueue)
}

// C: the sweep feeds the queue only while it holds fewer than sweepQueueLow
// entries, reads sweepBatch nodes at a time, and queues the nodes sharing the
// mark of the last node of a batch exactly once.
func TestS3dSweepFeedsAsQueueDrains(t *testing.T) {
	gs, _ := s3pEnv(t)
	UploadQueue = make(chan string, 10)
	pb, pl, pp := sweepBatch, sweepQueueLow, sweepPoll
	t.Cleanup(func() { sweepBatch, sweepQueueLow, sweepPoll = pb, pl, pp })
	sweepBatch, sweepQueueLow, sweepPoll = 2, 2, 5*time.Millisecond

	base := time.Now().Add(-2 * time.Hour).Truncate(time.Millisecond)
	a, x, y, d := uid("s3d-feed-a"), uid("s3d-feed-b"), uid("s3d-feed-c"), uid("s3d-feed-d")
	if y < x {
		x, y = y, x // nodes with the same mark come in id order
	}
	for id, at := range map[string]time.Time{a: base, x: base.Add(time.Millisecond), y: base.Add(time.Millisecond), d: base.Add(time.Second)} {
		s3pNode(t, gs, id)
		s3dMark(gs, id, at)
	}
	want := []string{a, x, y, d}

	done := make(chan int, 1)
	go func() {
		n, err := SweepUploads(time.Now())
		assert.NoError(t, err)
		done <- n
	}()
	var got []string
	for len(got) < len(want) {
		time.Sleep(100 * time.Millisecond)
		assert.LessOrEqual(t, len(UploadQueue), sweepQueueLow, "after %v", got)
		if len(got) == 0 {
			assert.Equal(t, sweepQueueLow, len(UploadQueue), "waits with a full queue")
		}
		select {
		case id := <-UploadQueue:
			got = append(got, id)
		case <-time.After(5 * time.Second):
			t.Fatalf("nothing queued after %v", got)
		}
	}
	select {
	case n := <-done:
		assert.Equal(t, len(want), n)
	case <-time.After(5 * time.Second):
		t.Fatal("sweep did not end")
	}
	assert.Equal(t, want, got)
	assert.Empty(t, s3dQueued())
}

// C: the query of the sweep as sent to MongoDB: hinted on the sparse index
// upload_pending_1, which gives bounds and order (no server-side sort of
// anything else), only id and the mark read, a batch at a time, with the
// time limit; the next batch starts at the last mark read.
func TestS3dSweepCommand(t *testing.T) {
	s3pEnv(t)
	UploadQueue = make(chan string, 10)
	pb, pe := sweepBatch, hasUploadPendingIndex
	t.Cleanup(func() { sweepBatch, hasUploadPendingIndex = pb, pe })
	sweepBatch = 2
	ensured := 0
	hasUploadPendingIndex = func() (bool, error) { ensured++; return true, nil }
	t0 := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	cutoff := t0.Add(time.Hour)
	// three marked nodes n1, n2, n3, a minute apart; the fake answers the
	// filter's $gte with at most two of them (sweepBatch)
	marks := []time.Time{t0, t0.Add(time.Minute), t0.Add(2 * time.Minute)}
	sent := useFakeFind(t, func(cmd bson.D) []any {
		from := cmd[1].Value.(db.M)["upload_pending"].(db.M)["$gte"].(time.Time)
		var docs []any
		for i, m := range marks {
			if !m.Before(from) && len(docs) < 2 {
				docs = append(docs, bson.D{{Key: "id", Value: fmt.Sprintf("n%d", i+1)}, {Key: "upload_pending", Value: m}})
			}
		}
		return docs
	}, nil)

	queued, err := SweepUploads(cutoff)
	assert.NoError(t, err)
	assert.Equal(t, 3, queued)
	assert.Equal(t, []string{"n1", "n2", "n3"}, s3dQueued())
	assert.Equal(t, 1, ensured)
	hint := bson.D{{Key: "upload_pending", Value: 1}}
	cmd := func(from time.Time) bson.D {
		return bson.D{{Key: "find", Value: "Nodes"},
			{Key: "filter", Value: db.M{"upload_pending": db.M{"$gte": from, "$lt": cutoff}}},
			{Key: "sort", Value: hint},
			{Key: "projection", Value: bson.D{{Key: "id", Value: 1}, {Key: "upload_pending", Value: 1}, {Key: "_id", Value: 0}}},
			{Key: "hint", Value: hint},
			{Key: "limit", Value: 2},
			{Key: "singleBatch", Value: true}}
	}
	if assert.Len(t, *sent, 3) {
		for i, from := range []time.Time{{}, t0.Add(time.Minute), t0.Add(2 * time.Minute)} {
			assert.Equal(t, cmd(from), (*sent)[i].cmd, "batch %d", i)
			assert.InDelta(t, float64(sweepMaxTime), float64((*sent)[i].left), float64(5*time.Second))
		}
	}
	assert.Equal(t, time.Minute, sweepMaxTime)

	// a failing query stops the sweep with its error
	useFakeFind(t, nil, context.DeadlineExceeded)
	_, err = SweepUploads(cutoff)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
}

// C: SetFile marks the node for the sweep (saved by the caller) only with
// auto_upload_release.
func TestS3dSetFileMarks(t *testing.T) {
	s3pEnv(t)
	for _, release := range []bool{true, false} {
		conf.AUTO_UPLOAD_RELEASE = release
		n := &Node{Id: uid(fmt.Sprintf("s3d-mark-%t", release)), Indexes: Indexes{}}
		mustOK(t, n.Mkdir())
		t.Cleanup(func() { os.RemoveAll(n.Path()) })
		src := filepath.Join(conf.PATH_DATA, "s3d-upload-"+n.Id)
		mustOK(t, os.WriteFile(src, []byte(s3pContent), 0600))
		before := time.Now()
		mustOK(t, n.SetFile(file.FormFile{Name: "f", Path: src, Checksum: map[string]string{"md5": md5Of(s3pContent)}}))
		if release {
			if assert.NotNil(t, n.UploadPending) {
				assert.False(t, n.UploadPending.Before(before))
			}
		} else {
			assert.Nil(t, n.UploadPending)
		}
	}
}
