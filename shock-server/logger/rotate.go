package logger

import (
	"fmt"
	"os"
	"sync"
	"time"
)

// logFile appends to a log file. With daily rotation, the first write on a
// new day renames the file to the next free <name>.001, <name>.002, ... and
// starts a new one (the naming log4go used).
type logFile struct {
	mu     sync.Mutex
	path   string
	daily  bool
	f      *os.File
	opened int // day of month the current file was opened
}

func openLogFile(path string, daily bool) (*logFile, error) {
	lf := &logFile{path: path, daily: daily}
	if err := lf.open(); err != nil {
		return nil, err
	}
	return lf, nil
}

func (lf *logFile) open() error {
	f, err := os.OpenFile(lf.path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0600)
	if err != nil {
		return err
	}
	lf.f = f
	lf.opened = time.Now().Day()
	return nil
}

func (lf *logFile) rotate() error {
	lf.f.Close()
	var renameErr error
	for n := 1; n <= 999; n++ {
		name := fmt.Sprintf("%s.%03d", lf.path, n)
		if _, err := os.Lstat(name); os.IsNotExist(err) {
			renameErr = os.Rename(lf.path, name)
			break
		}
	}
	if err := lf.open(); err != nil { // reopen even if the rename failed
		lf.f = nil
		return err
	}
	return renameErr
}

func (lf *logFile) Write(p []byte) (int, error) {
	lf.mu.Lock()
	defer lf.mu.Unlock()
	if lf.daily && time.Now().Day() != lf.opened {
		if err := lf.rotate(); err != nil {
			fmt.Fprintf(os.Stderr, "log rotation of %s failed: %s\n", lf.path, err.Error())
			if lf.f == nil {
				return 0, err
			}
		}
	}
	return lf.f.Write(p)
}
