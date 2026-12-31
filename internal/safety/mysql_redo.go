// SPDX-License-Identifier: FSL-1.1-ALv2

package safety

import (
	"fmt"
	"math"

	"github.com/tupora/tp-tuner/internal/recommend"
)

// guardRedoDisk notes the disk space a MySQL redo log raise needs, because a
// redo log that does not fit on its volume can crash the server. It runs after
// the 2x cap, so that it speaks of the value this step applies. Free disk space
// cannot be read over SQL, so the check is left to the user. Other files on the
// volume can grow during the resize, so more than the growth must be free.
func guardRedoDisk(recs []recommend.Recommendation, c Context) ([]recommend.Recommendation, []string) {
	if c.Catalog == nil || c.Catalog.Engine != "mysql" {
		return recs, nil
	}
	const (
		check = "tp-tuner cannot see free disk space: before applying, check that the volume holding the redo log " +
			"has clearly more than %s free%s, because data, undo and binary logs can also grow there while the log " +
			"is resized; without that room MySQL can crash and may not start again"
		filesKnob = "innodb_log_files_in_group"
	)
	mb := func(bytes float64) string { return fmt.Sprintf("%.0f MB", math.Ceil(bytes/(1<<20))) }
	for i, r := range recs {
		if r.Knob != "innodb_redo_log_capacity" && r.Knob != "innodb_log_file_size" {
			continue
		}
		current, okCurrent := amount(r.Current, r.Unit)
		want, okWant := amount(r.Recommended, r.Unit)
		if !okCurrent || !okWant || want <= current {
			continue
		}
		files := 1.0
		if r.Knob == "innodb_log_file_size" {
			n, ok := amount(c.Current[filesKnob].Value, c.Current[filesKnob].Unit)
			if !ok || n < 1 {
				recs[i].Notes = append(recs[i].Notes, fmt.Sprintf(
					"this step makes each redo log file %s, about %s more than now; "+check,
					mb(want), mb(want-current), mb(want-current), " for each file"))
				continue
			}
			files = n
		}
		more := mb(files * (want - current))
		recs[i].Notes = append(recs[i].Notes, fmt.Sprintf(
			"this step puts the redo log at %s on disk, about %s more than now; "+check, mb(files*want), more, more, ""))
	}
	return recs, nil
}
