// SPDX-License-Identifier: FSL-1.1-ALv2

//go:build !windows && !linux && !darwin && !freebsd && !netbsd && !openbsd && !dragonfly

package change

import "errors"

func lockFile(string) (func(), error) {
	return nil, errors.New("rollback files cannot be locked on this system")
}
