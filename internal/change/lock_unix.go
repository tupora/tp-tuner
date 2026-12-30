// SPDX-License-Identifier: FSL-1.1-ALv2

//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package change

import (
	"errors"
	"os"
	"syscall"
)

func lockFile(path string) (func(), error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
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
