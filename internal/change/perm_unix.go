// SPDX-License-Identifier: FSL-1.1-ALv2

//go:build !windows

package change

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// syncDir makes a new or replaced file of dir durable.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

// checkOwnerOnlyWrite refuses a path that another user owns, or that the group
// or others may write to, who could then plant what a rollback runs. Root is
// held to it too: under sudo with the HOME of another user, that user chooses
// what the file says.
func checkOwnerOnlyWrite(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if st, ok := info.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != currentUser() {
		return fmt.Errorf("%s is not owned by the user tp-tuner runs as; run as its owner", path)
	}
	if info.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%s is writable by others (mode %04o)", path, info.Mode().Perm())
	}
	return nil
}
