// SPDX-License-Identifier: FSL-1.1-ALv2

//go:build !windows

package change

import (
	"errors"
	"fmt"
	"os"
)

// syncDir makes a new or replaced file of dir durable.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

// checkOwnerOnlyWrite refuses a path that the group or others may write to,
// who could then plant what a rollback runs.
func checkOwnerOnlyWrite(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if info.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%s is writable by others (mode %04o)", path, info.Mode().Perm())
	}
	return nil
}
