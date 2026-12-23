package node

import (
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/db"
	"github.com/stretchr/testify/assert"
)

// rdelDelay sets [Cache] delete_remote_delay for the test.
func rdelDelay(t *testing.T, d time.Duration) {
	t.Helper()
	prev := remoteDeleteDelay
	t.Cleanup(func() { remoteDeleteDelay = prev })
	remoteDeleteDelay = func() time.Duration { return d }
}

// With a delay the objects of a deleted node stay at the location until the
// delay is over; then they are deleted as without one.
func TestRdelDelayKeepsObjectsUntilDue(t *testing.T) {
	e := rdelEnv(t)
	const delay = 14 * 24 * time.Hour
	rdelDelay(t, delay)
	id := uid("rdel-delay")
	e.rdelStored(t, id)

	start := time.Now()
	deleted, err := deleteNode(t, id)
	assert.NoError(t, err)
	assert.True(t, deleted)
	assert.False(t, e.ds.has(id), "node gone")
	r, ok := e.m.get(id, "s3")
	if !assert.True(t, ok, "queued") {
		t.FailNow()
	}
	assert.WithinDuration(t, start, r.Queued, time.Minute, "queued when the node was deleted")
	assert.Equal(t, r.Queued.Add(delay), r.NextTry, "due after the delay")

	for _, at := range []time.Time{start, start.Add(delay - time.Hour)} {
		done, err := RunRemoteDeletes(at)
		assert.NoError(t, err)
		assert.Zero(t, done)
		assert.True(t, e.hasObject(id), "object kept during the delay")
		assert.Equal(t, 1, e.m.count(), "record kept")
	}
	assert.Empty(t, e.deleted())

	done, err := RunRemoteDeletes(r.NextTry.Add(time.Minute))
	assert.NoError(t, err)
	assert.Equal(t, 1, done)
	assert.False(t, e.hasObject(id), "object deleted after the delay")
	assert.Zero(t, e.m.count())
	assert.Equal(t, []string{id + "@s3"}, e.deleted())
}

// A node that is back when its record is due keeps its objects: the delay
// is the time to bring a deleted node back.
func TestRdelDelayNodeBroughtBack(t *testing.T) {
	e := rdelEnv(t)
	rdelDelay(t, 24*time.Hour)
	id := uid("rdel-back")
	e.rdelStored(t, id)
	n := s3pLoad(t, e.gs, id)

	deleted, err := deleteNode(t, id)
	assert.NoError(t, err)
	assert.True(t, deleted)
	r, ok := e.m.get(id, "s3")
	if !assert.True(t, ok, "queued") {
		t.FailNow()
	}

	// the node record is restored (as restore-node-archives.py does)
	mustOK(t, e.gs.memStore.Upsert(n))

	done, err := RunRemoteDeletes(r.NextTry.Add(time.Minute))
	assert.NoError(t, err)
	assert.Equal(t, 1, done)
	assert.True(t, e.hasObject(id), "object kept")
	assert.Zero(t, e.m.count(), "record dropped")
	assert.Empty(t, e.deleted())
}

// Without a delay a record is due when it is written; the database update
// carries the due time of the delay.
func TestRdelAddUpdateDueTime(t *testing.T) {
	now := time.Date(2027, 1, 5, 12, 0, 0, 0, time.UTC)
	target := remoteDeleteTarget{Location: "s3", Bucket: "b", URL: "u"}

	u := rdAddUpdate("n1", target, now)
	assert.Equal(t, now, u["$set"].(db.M)["next_try"])
	assert.Equal(t, now, u["$setOnInsert"].(db.M)["queued"])
	assert.Equal(t, "", notBefore(now))

	rdelDelay(t, 3*time.Hour)
	u = rdAddUpdate("n1", target, now)
	assert.Equal(t, now.Add(3*time.Hour), u["$set"].(db.M)["next_try"])
	assert.Equal(t, now, u["$setOnInsert"].(db.M)["queued"])
	assert.Equal(t, ", not before 2027-01-05T15:00:00Z", notBefore(now))
}
