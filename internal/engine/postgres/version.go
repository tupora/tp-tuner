// SPDX-License-Identifier: FSL-1.1-ALv2

package postgres

import (
	"context"
	"fmt"
	"strconv"
	"strings"
)

// minMajor is the oldest supported major version.
const minMajor = 13

const versionSQL = `SELECT current_setting('server_version_num') AS version_num,
       current_setting('server_version') AS version`

type serverVersion struct {
	major int
	text  string // for example "16.4"
}

func (a *Adapter) version(ctx context.Context) (serverVersion, error) {
	row, err := a.one(ctx, versionSQL)
	if err != nil {
		return serverVersion{}, fmt.Errorf("read server version: %w", err)
	}
	num, err := strconv.Atoi(text(row["version_num"]))
	if err != nil {
		return serverVersion{}, fmt.Errorf("unexpected server_version_num %q", text(row["version_num"]))
	}
	v := serverVersion{major: num / 10000}
	// Drop distribution suffixes such as "16.4 (Debian 16.4-1)".
	v.text, _, _ = strings.Cut(text(row["version"]), " ")
	if v.major < minMajor {
		return serverVersion{}, fmt.Errorf("PostgreSQL %s is not supported: version %d or later is required", v.text, minMajor)
	}
	return v, nil
}
