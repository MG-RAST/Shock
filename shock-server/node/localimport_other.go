//go:build !linux

package node

import "errors"

var errMoveUnsupported = errors.New("move_file is only supported on Linux, try copy_file action instead.")

func (li *localImport) sameDevice(dir string) error { return errMoveUnsupported }

func moveLocalImport(li *localImport, dst string) error { return errMoveUnsupported }

func moveBackLocalImport(li *localImport, from string) error { return errMoveUnsupported }
