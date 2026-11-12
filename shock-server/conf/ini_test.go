package conf_test

import (
	"testing"

	"github.com/MG-RAST/Shock/shock-server/conf"
	"github.com/stretchr/testify/assert"
)

// The expected values are what the previous goconfig parser returned for
// testdata/edge.conf (compared key by key when go-ini replaced it).
func TestINIParsing(t *testing.T) {
	c, err := conf.ReadINI("testdata/edge.conf")
	if !assert.NoError(t, err) {
		return
	}
	strs := map[string]string{
		"k1":    "v1",
		"k2":    "v2",
		"k3":    "v3",
		"k4":    "v4;notcomment",
		"k5":    "v5",
		"k6":    `"quoted"`,
		"k7":    "http://example.org/x",
		"k8":    "a=b",
		"k9":    "spaced",
		"pw":    "abc#def",
		"url":   "mongodb://u:p@h:27017/db",
		"k10":   "v10",
		"empty": "",
	}
	for k, want := range strs {
		got, err := c.String("A", k)
		assert.NoError(t, err, k)
		assert.Equal(t, want, got, k)
	}
	for k, want := range map[string]bool{"b1": true, "b2": false, "b3": true} {
		got, err := c.Bool("A", k)
		assert.NoError(t, err, k)
		assert.Equal(t, want, got, k)
	}
	_, err = c.Bool("A", "k1")
	assert.Error(t, err)
	i, err := c.Int("A", "i1")
	assert.NoError(t, err)
	assert.Equal(t, 42, i)

	// [DEFAULT] keys are only used for %(name)s expansion.
	assert.False(t, c.Has("A", "dkey"))
	_, err = c.String("B", "host")
	assert.Error(t, err)
	assert.True(t, c.Has("B", "own"))
	assert.False(t, c.Has("Missing", "own"))
	assert.Equal(t, []string{"own"}, c.Keys("B"))
	assert.Nil(t, c.Keys("Missing"))

	_, err = conf.ReadINI("testdata/does-not-exist.conf")
	assert.Error(t, err)
}

// Blank lines, indented comments and indented keys after a value do not
// change it, and a trailing backslash does not join the next line.
func TestINIIndentedAndContinuationLines(t *testing.T) {
	c, err := conf.ReadINI("testdata/edge.conf")
	if !assert.NoError(t, err) {
		return
	}
	for k, want := range map[string]bool{"write": false, "delete": false, "indented": true} {
		got, err := c.Bool("Anonymous", k)
		assert.NoError(t, err, k)
		assert.Equal(t, want, got, k)
	}
	for k, want := range map[string]string{
		"password": `secret\`,
		"hosts":    "shock-mongo",
		"tick":     "x", // go-ini removes backticks
	} {
		got, err := c.String("Anonymous", k)
		assert.NoError(t, err, k)
		assert.Equal(t, want, got, k)
	}
	assert.Equal(t, []string{"write", "delete", "indented", "password", "hosts", "tick"}, c.Keys("Anonymous"))
	i, err := c.Int("Address", "port")
	assert.NoError(t, err)
	assert.Equal(t, 7445, i)

	// goconfig appended a line without "=" or ":" to the previous value;
	// now the file is rejected.
	_, err = conf.ReadINI("testdata/continuation.conf")
	assert.Error(t, err)
}
