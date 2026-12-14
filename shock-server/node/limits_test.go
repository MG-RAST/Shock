package node

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MG-RAST/Shock/shock-server/node/file"
	"github.com/stretchr/testify/assert"
)

// TestInitPartsCountLimit checks the accepted part counts of a parts node.
func TestInitPartsCountLimit(t *testing.T) {
	for _, count := range []string{"0", "-1", "10001", "20000"} {
		n := &Node{Id: "00000000-0000-0000-0000-0000000limit"}
		err := n.initParts(count, "")
		if assert.Error(t, err, "count %s", count) {
			assert.Equal(t, "parts value must be between 1 and 10000", err.Error())
		}
		assert.Nil(t, n.Parts, "count %s", count)
	}
	n := &Node{Id: "00000000-0000-0000-0000-0000000limit"}
	defer os.RemoveAll(n.Path())
	if assert.NoError(t, n.initParts("10000", "")) {
		assert.Equal(t, 10000, n.Parts.Count)
	}
}

// TestUpdatePartsCountLimit checks that parts=N above the limit is refused
// before the parts list is created.
func TestUpdatePartsCountLimit(t *testing.T) {
	for _, count := range []string{"10001", "20000"} {
		n := &Node{Id: "00000000-0000-0000-0000-0000000limit", Type: "basic"}
		err := n.Update(map[string]string{"parts": count}, file.FormFiles{}, true)
		if assert.Error(t, err, "parts=%s", count) {
			assert.Equal(t, "parts value cannot be greater than 10000", err.Error())
		}
		assert.Nil(t, n.Parts, "parts=%s", count)
		assert.Equal(t, "basic", n.Type, "parts=%s", count)
	}
}

// TestUpdatePartNumberLimit checks that a part number above the limit is
// refused before anything is added, also on a parts=unknown node.
func TestUpdatePartNumberLimit(t *testing.T) {
	for _, varLen := range []bool{true, false} {
		for _, key := range []string{"10001", "1000000"} {
			n := &Node{Id: "00000000-0000-0000-0000-0000000limit", Type: "parts"}
			n.Parts = &PartsList{Count: 0, VarLen: varLen, Parts: []partsFile{}}
			if !varLen {
				n.Parts = &PartsList{Count: 10000, Parts: make([]partsFile, 10000)}
			}
			count := n.Parts.Count
			files := file.FormFiles{key: {Name: "px", Path: "/nonexistent/px", Checksum: map[string]string{}}}
			err := n.Update(map[string]string{}, files, true)
			if assert.Error(t, err, "varlen=%t key=%s", varLen, key) {
				assert.Equal(t, "part number out of range: "+key+" (the largest part number is 10000)", err.Error())
			}
			assert.Equal(t, count, n.Parts.Count, "varlen=%t key=%s", varLen, key)
			assert.Equal(t, count, len(n.Parts.Parts), "varlen=%t key=%s", varLen, key)
			assert.Equal(t, 0, n.Parts.Length, "varlen=%t key=%s", varLen, key)
		}
	}
}

// TestAddPartNumberLimit checks addPart itself refuses part numbers above the
// limit on a parts=unknown node.
func TestAddPartNumberLimit(t *testing.T) {
	n := &Node{Id: "00000000-0000-0000-0000-0000000limit", Type: "parts"}
	n.Parts = &PartsList{VarLen: true, Parts: []partsFile{}}
	err := n.addPart(10000, &file.FormFile{Name: "p", Path: "/nonexistent/p", Checksum: map[string]string{}})
	if assert.Error(t, err) {
		assert.Equal(t, "part number out of range: 10001", err.Error())
	}
	assert.Equal(t, 0, n.Parts.Count)
	assert.Empty(t, n.Parts.Parts)
}

// TestSetExpirationLimits checks that SetExpiration refuses a number that
// does not parse and an expiration more than 290 years ahead.
func TestSetExpirationLimits(t *testing.T) {
	for _, exp := range []string{"1000000D", "106752D", "2562048H", "153722868M", "106751991167300D"} {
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

	for exp, d := range map[string]time.Duration{"36500D": 36500 * 24 * time.Hour, "876000H": 876000 * time.Hour, "30M": 30 * time.Minute, "1D": 24 * time.Hour} {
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
