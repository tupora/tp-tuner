// SPDX-License-Identifier: FSL-1.1-ALv2

//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package change

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

func lockFile(path string) (func(), error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		// flock works on a file opened for reading too, as on a read-only
		// file system.
		var readErr error
		if f, readErr = os.Open(path); readErr != nil {
			return nil, fmt.Errorf("%w: %w", ErrLockFile, err)
		}
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errLocked
		}
		return nil, err
	}
	// Closing releases the lock.
	return func() { _ = f.Close() }, nil
}
