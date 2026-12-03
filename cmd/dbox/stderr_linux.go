package main

import (
	"os"

	"golang.org/x/sys/unix"
)

// redirectStderr points fd 2 at a log file while the full-screen UI runs,
// so nothing written to stderr (by Go code or by native libraries) draws
// over the screen. restore puts it back.
func redirectStderr(path string) (restore func(), err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	saved, err := unix.Dup(2)
	if err != nil {
		f.Close()
		return nil, err
	}
	if err := unix.Dup3(int(f.Fd()), 2, 0); err != nil {
		unix.Close(saved)
		f.Close()
		return nil, err
	}
	return func() {
		unix.Dup3(saved, 2, 0)
		unix.Close(saved)
		f.Close()
	}, nil
}
