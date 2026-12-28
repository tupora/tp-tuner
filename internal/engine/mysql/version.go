// SPDX-License-Identifier: FSL-1.1-ALv2

package mysql

import (
	"cmp"
	"context"
	"fmt"
	"strconv"
	"strings"
)

// minMajor is the oldest supported major version.
const minMajor = 8

const versionSQL = `SELECT VERSION() AS version, @@version_comment AS version_comment`

type serverVersion struct {
	major, minor, patch int
	text                string // for example "8.0.40"
}

// atLeast reports whether the version is the given one or later.
func (v serverVersion) atLeast(major, minor, patch int) bool {
	return cmp.Or(cmp.Compare(v.major, major), cmp.Compare(v.minor, minor), cmp.Compare(v.patch, patch)) >= 0
}

// parseVersion reads "major.minor.patch" and drops distribution suffixes such
// as "-0ubuntu0.22.04.1". Parts that are not numbers count as zero.
func parseVersion(s string) serverVersion {
	v := serverVersion{text: s}
	if i := strings.IndexAny(s, "- "); i >= 0 {
		v.text = s[:i]
	}
	parts := strings.Split(v.text, ".")
	for i, dst := range []*int{&v.major, &v.minor, &v.patch} {
		if i < len(parts) {
			digits := len(parts[i]) - len(strings.TrimLeft(parts[i], "0123456789"))
			*dst, _ = strconv.Atoi(parts[i][:digits])
		}
	}
	return v
}

func (a *Adapter) version(ctx context.Context) (serverVersion, error) {
	row, err := a.one(ctx, versionSQL)
	if err != nil {
		return serverVersion{}, fmt.Errorf("read server version: %w", err)
	}
	full := text(row["version"])
	v := parseVersion(full)
	mariadb := strings.Contains(strings.ToLower(full+" "+text(row["version_comment"])), "mariadb")
	if mariadb || v.major < minMajor {
		name := "MySQL " + v.text
		if mariadb {
			name = "MySQL " + full + " (MariaDB)"
		}
		return serverVersion{}, fmt.Errorf("%s is not supported: version %d.0 or later is required", name, minMajor)
	}
	return v, nil
}
