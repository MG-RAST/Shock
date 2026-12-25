package preauth

import (
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/db"
	"github.com/stretchr/testify/assert"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestExpired(t *testing.T) {
	assert.True(t, (&PreAuth{ValidTill: time.Now().Add(-time.Second)}).Expired())
	assert.False(t, (&PreAuth{ValidTill: time.Now().Add(time.Hour)}).Expired())
	// a record without validtill is not valid
	assert.True(t, (&PreAuth{}).Expired())
}

// rawPreAuth returns the stored document of a preauth.
func rawPreAuth(t *testing.T, id string) bson.M {
	t.Helper()
	ctx, cancel := db.Ctx()
	defer cancel()
	doc := bson.M{}
	assert.NoError(t, collection().FindOne(ctx, db.M{"id": id}).Decode(&doc))
	return doc
}

func TestNewStoresCreator(t *testing.T) {
	needDB(t)
	defer Delete("creator_user")
	defer Delete("creator_public")
	defer Delete("creator_none")

	p, err := New("creator_user", "download", []string{"n1"}, nil, "uuid-1", "", "")
	if !assert.NoError(t, err) {
		return
	}
	assert.Equal(t, "uuid-1", p.Creator)
	assert.False(t, p.Expired())
	l, err := Load("creator_user")
	if assert.NoError(t, err) {
		assert.Equal(t, "uuid-1", l.Creator)
	}
	assert.Equal(t, "uuid-1", rawPreAuth(t, "creator_user")["creator"])

	_, err = New("creator_public", "download", []string{"n1"}, nil, "public", "", "")
	assert.NoError(t, err)
	l, err = Load("creator_public")
	if assert.NoError(t, err) {
		assert.Equal(t, "public", l.Creator)
	}

	// an empty creator is not stored (omitempty), like in old records
	_, err = New("creator_none", "download", []string{"n1"}, nil, "", "", "")
	assert.NoError(t, err)
	_, has := rawPreAuth(t, "creator_none")["creator"]
	assert.False(t, has)
}

// Records written before the creator field existed load with an empty creator.
func TestLoadRecordWithoutCreator(t *testing.T) {
	needDB(t)
	defer Delete("creator_old")
	ctx, cancel := db.Ctx()
	defer cancel()
	_, err := collection().InsertOne(ctx, bson.M{"id": "creator_old", "type": "download", "nodes": []string{"n1"},
		"options": bson.M{"filename": "f"}, "validtill": time.Now().Add(-time.Hour)})
	if !assert.NoError(t, err) {
		return
	}
	p, err := Load("creator_old")
	if assert.NoError(t, err) {
		assert.Equal(t, "", p.Creator)
		assert.Equal(t, []string{"n1"}, p.Nodes)
		assert.True(t, p.Expired())
	}
}
