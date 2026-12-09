package logger

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestLogFileDailyRotation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "error.log")
	lf, err := openLogFile(path, true)
	if !assert.NoError(t, err) {
		return
	}
	lf.Write([]byte("day one\n"))

	lf.opened-- // pretend the file was opened yesterday
	lf.Write([]byte("day two\n"))
	lf.opened--
	lf.Write([]byte("day three\n"))

	read := func(name string) string {
		b, _ := os.ReadFile(filepath.Join(dir, name))
		return string(b)
	}
	assert.Equal(t, "day one\n", read("error.log.001"))
	assert.Equal(t, "day two\n", read("error.log.002"))
	assert.Equal(t, "day three\n", read("error.log"))
}

func TestLogFileNoRotation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "access.log")
	lf, err := openLogFile(path, false)
	if !assert.NoError(t, err) {
		return
	}
	lf.Write([]byte("a\n"))
	lf.opened--
	lf.Write([]byte("b\n"))
	b, _ := os.ReadFile(path)
	assert.Equal(t, "a\nb\n", string(b))
	_, err = os.Stat(path + ".001")
	assert.True(t, os.IsNotExist(err))
}

// TestLogFileMode checks that log files, also after rotation, are created with mode 0600.
func TestLogFileMode(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "access.log")
	lf, err := openLogFile(path, true)
	if !assert.NoError(t, err) {
		return
	}
	lf.Write([]byte("one\n"))
	lf.opened--
	lf.Write([]byte("two\n"))
	for _, name := range []string{"access.log", "access.log.001"} {
		fi, err := os.Stat(filepath.Join(dir, name))
		if assert.NoError(t, err) {
			assert.Equal(t, os.FileMode(0600), fi.Mode().Perm(), name)
		}
	}
}
