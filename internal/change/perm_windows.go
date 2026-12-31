// SPDX-License-Identifier: FSL-1.1-ALv2

package change

// checkOwnerOnlyWrite checks nothing on Windows: its file modes do not say who
// may write.
func checkOwnerOnlyWrite(string) error { return nil }

// syncDir does nothing on Windows, which cannot flush a directory opened this
// way.
func syncDir(string) error { return nil }
