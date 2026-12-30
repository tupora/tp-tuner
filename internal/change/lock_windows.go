// SPDX-License-Identifier: FSL-1.1-ALv2

package change

import (
	"errors"
	"syscall"
)

// ERROR_SHARING_VIOLATION
const sharingViolation = syscall.Errno(32)

// lockFile opens the file sharing it with nobody, until it is closed.
func lockFile(path string) (func(), error) {
	name, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := syscall.CreateFile(name, syscall.GENERIC_WRITE, 0, nil, syscall.OPEN_ALWAYS,
		syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if errors.Is(err, sharingViolation) {
		return nil, errLocked
	}
	if err != nil {
		return nil, err
	}
	return func() { _ = syscall.CloseHandle(h) }, nil
}
