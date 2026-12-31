// SPDX-License-Identifier: FSL-1.1-ALv2

package change

import (
	"errors"
	"fmt"
	"path/filepath"
)

// errLocked is what lockFile returns while another holds the lock.
var errLocked = errors.New("locked")

// ErrLockFile is wrapped by Lock when the lock file cannot be opened, which
// says nothing about another holding it.
var ErrLockFile = errors.New("the lock file cannot be opened")

// Lock keeps an apply and a rollback of one change from running together. The
// system releases the lock of a process that ends. The file <id>.lock stays.
func Lock(dir, id string) (unlock func(), err error) {
	if err := CheckID(id); err != nil {
		return nil, err
	}
	unlock, err = lockFile(filepath.Join(dir, id+".lock"))
	if errors.Is(err, errLocked) {
		return nil, fmt.Errorf("change %s is in use: another tp-tuner is applying it or rolling it back", id)
	}
	if err != nil {
		return nil, fmt.Errorf("lock change %s: %w", id, err)
	}
	return unlock, nil
}
