package node

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/node/file"
	"github.com/stretchr/testify/assert"
)

// TestInitPartsCountLimit checks the accepted part counts of a parts node:
// 1 to 1000000 (2 MiB parts then cover about 1.9 TiB).
func TestInitPartsCountLimit(t *testing.T) {
	for _, count := range []string{"0", "-1", "1000001", "2000000"} {
		n := &Node{Id: "00000000-0000-0000-0000-0000000limit"}
		err := n.initParts(count, "")
		if assert.Error(t, err, "count %s", count) {
			assert.Equal(t, "parts value must be between 1 and 1000000", err.Error())
		}
		assert.Nil(t, n.Parts, "count %s", count)
	}
	n := &Node{Id: "00000000-0000-0000-0000-0000000limit"}
	defer os.RemoveAll(n.Path())
	for _, count := range []int{10001, 1000000} {
		n.Parts = nil
		if assert.NoError(t, n.initParts(strconv.Itoa(count), ""), "count %d", count) {
			assert.Equal(t, count, n.Parts.Count)
			assert.Len(t, n.Parts.Parts, count)
		}
	}
}

// TestUpdatePartsCountLimit checks that parts=N above the limit is refused
// before the parts list is created.
func TestUpdatePartsCountLimit(t *testing.T) {
	for _, count := range []string{"1000001", "2000000"} {
		n := &Node{Id: "00000000-0000-0000-0000-0000000limit", Type: "basic"}
		err := n.Update(map[string]string{"parts": count}, file.FormFiles{}, true)
		if assert.Error(t, err, "parts=%s", count) {
			assert.Equal(t, "parts value cannot be greater than 1000000", err.Error())
		}
		assert.Nil(t, n.Parts, "parts=%s", count)
		assert.Equal(t, "basic", n.Type, "parts=%s", count)
	}
}

// TestUpdatePartNumberLimit checks that a part number above the limit is
// refused on a parts=unknown node before anything is added.
func TestUpdatePartNumberLimit(t *testing.T) {
	for _, key := range []string{"1000001", "2000000"} {
		n := &Node{Id: "00000000-0000-0000-0000-0000000limit", Type: "parts"}
		n.Parts = &PartsList{Count: 0, VarLen: true, Parts: []partsFile{}}
		files := file.FormFiles{key: {Name: "px", Path: "/nonexistent/px", Checksum: map[string]string{}}}
		err := n.Update(map[string]string{}, files, true)
		if assert.Error(t, err, "key=%s", key) {
			assert.Equal(t, "part number out of range: "+key+" (the largest part number is 1000000)", err.Error())
		}
		assert.Equal(t, 0, n.Parts.Count, "key=%s", key)
		assert.Empty(t, n.Parts.Parts, "key=%s", key)
		assert.Equal(t, 0, n.Parts.Length, "key=%s", key)
	}
}

// TestAddPartNumberLimit checks addPart itself refuses part numbers above the
// limit on a parts=unknown node.
func TestAddPartNumberLimit(t *testing.T) {
	n := &Node{Id: "00000000-0000-0000-0000-0000000limit", Type: "parts"}
	n.Parts = &PartsList{VarLen: true, Parts: []partsFile{}}
	err := n.addPart(1000000, &file.FormFile{Name: "p", Path: "/nonexistent/p", Checksum: map[string]string{}})
	if assert.Error(t, err) {
		assert.Equal(t, "part number out of range: 1000001", err.Error())
	}
	assert.Equal(t, 0, n.Parts.Count)
	assert.Empty(t, n.Parts.Parts)
}

// TestUpdatePartNumberCountAboveLimit checks that a node whose fixed part
// count is above the limit (created before the limit existed) accepts part
// numbers up to its own count and refuses the next one.
func TestUpdatePartNumberCountAboveLimit(t *testing.T) {
	id := "00000000-0000-0000-0000-00000limitold"
	s, n := useMemStore(t, id)
	count := MaxPartsCount + 5
	n.Type = "parts"
	n.Parts = &PartsList{Count: count, Parts: make([]partsFile, count)}
	if err := os.MkdirAll(filepath.Join(n.Path(), "parts"), 0700); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(t.TempDir(), "part")
	if err := os.WriteFile(src, []byte("last part"), 0600); err != nil {
		t.Fatal(err)
	}

	next := strconv.Itoa(count + 1)
	err := n.Update(map[string]string{}, file.FormFiles{next: {Name: "p", Path: src, Checksum: map[string]string{}}}, true)
	if assert.Error(t, err) {
		assert.Equal(t, "part number out of range: "+next, err.Error())
	}
	assert.Equal(t, 0, n.Parts.Length)

	for _, key := range []string{strconv.Itoa(MaxPartsCount + 1), strconv.Itoa(count)} {
		err = n.Update(map[string]string{}, file.FormFiles{key: {Name: "p" + key, Path: src, Checksum: map[string]string{"md5": "m", "sha256": "s"}}}, true)
		if !assert.NoError(t, err, "part %s", key) {
			return
		}
		data, rerr := os.ReadFile(filepath.Join(n.Path(), "parts", key))
		assert.NoError(t, rerr, "part %s", key)
		assert.Equal(t, "last part", string(data), "part %s", key)
		if err = os.WriteFile(src, []byte("last part"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	assert.Equal(t, 2, n.Parts.Length)
	assert.Equal(t, count, n.Parts.Count)
	assert.Equal(t, partsFile{"p" + strconv.Itoa(count), "m", "s"}, n.Parts.Parts[count-1])
	stored, err := s.Load(id)
	if assert.NoError(t, err) {
		assert.Equal(t, 2, stored.Parts.Length)
	}
}

// TestSetExpirationLimits checks that SetExpiration refuses a number that
// does not parse and an expiration more than 290 years ahead.
func TestSetExpirationLimits(t *testing.T) {
	// 106000D and 2544000H lie between 290 and 292 years ahead (a time.Duration
	// would still hold them)
	for _, exp := range []string{"106000D", "2544000H", "1000000D", "106752D", "2562048H", "153722868M", "106751991167300D"} {
		n := &Node{}
		err := n.SetExpiration(exp)
		if assert.Error(t, err, exp) {
			assert.Equal(t, "expiration "+exp+" lies more than 290 years ahead", err.Error())
		}
		assert.True(t, n.Expiration.IsZero(), exp)
	}
	n := &Node{}
	err := n.SetExpiration("99999999999999999999M")
	if assert.Error(t, err) {
		assert.Equal(t, "expiration value 99999999999999999999 is not a valid number", err.Error())
	}
	assert.True(t, n.Expiration.IsZero())

	// 105800D and 2539200H lie just under 290 years ahead
	for exp, d := range map[string]time.Duration{"105800D": 105800 * 24 * time.Hour, "2539200H": 2539200 * time.Hour, "36500D": 36500 * 24 * time.Hour, "876000H": 876000 * time.Hour, "30M": 30 * time.Minute, "1D": 24 * time.Hour} {
		n := &Node{}
		before := time.Now()
		if assert.NoError(t, n.SetExpiration(exp), exp) {
			assert.False(t, n.Expiration.Before(before.Add(d)), exp)
			assert.False(t, n.Expiration.After(time.Now().Add(d)), exp)
		}
	}
}

// TestSetAttributesSizeLimit checks that an attributes file larger than
// 16 MiB is refused before it is read and removed, and that one of exactly
// 16 MiB is read.
func TestSetAttributesSizeLimit(t *testing.T) {
	dir := t.TempDir()
	big := filepath.Join(dir, "big.json")
	f, err := os.Create(big)
	if err != nil {
		t.Fatal(err)
	}
	if err = f.Truncate(16*1024*1024 + 1); err != nil {
		t.Fatal(err)
	}
	f.Close()
	n := &Node{}
	err = n.SetAttributes(file.FormFile{Name: "big.json", Path: big})
	if assert.Error(t, err) {
		assert.Equal(t, "attributes file is larger than the limit of 16777216 bytes (16 MiB)", err.Error())
	}
	_, serr := os.Stat(big)
	assert.True(t, os.IsNotExist(serr), "attributes file not removed")
	assert.Nil(t, n.Attributes)

	exact := filepath.Join(dir, "exact.json")
	pad := 16*1024*1024 - len(`{"a":""}`)
	if err = os.WriteFile(exact, []byte(`{"a":"`+strings.Repeat("x", pad)+`"}`), 0600); err != nil {
		t.Fatal(err)
	}
	n = &Node{}
	if assert.NoError(t, n.SetAttributes(file.FormFile{Name: "exact.json", Path: exact})) {
		m, _ := n.Attributes.(map[string]interface{})
		assert.Len(t, m["a"], pad)
	}
}
