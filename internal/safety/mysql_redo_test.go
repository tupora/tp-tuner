// SPDX-License-Identifier: FSL-1.1-ALv2

package safety

import (
	"slices"
	"strings"
	"testing"

	"github.com/tupora/tp-tuner/internal/recommend"
)

const diskCheck = "tp-tuner cannot see free disk space: before applying, check that the volume holding the redo log " +
	"has clearly more than "

const diskRisk = " free, because data, undo and binary logs can also grow there " +
	"while the log is resized; without that room MySQL can crash and may not start again"

// Before 8.0.30 the redo log is resized at the next start, so the risk differs.
const diskRiskAtStart = " free, because data, undo and binary logs can also grow there; " +
	"without that room MySQL can refuse to start with the new size; " +
	"if that happens, put the old innodb_log_file_size back in my.cnf and start it again"

// diskNotes are the notes about disk space on every recommendation of out.
func diskNotes(out []recommend.Recommendation) []string {
	return slices.DeleteFunc(notes(out), func(n string) bool { return !strings.Contains(n, "disk space") })
}

func TestMySQLRedoDiskNote(t *testing.T) {
	step := func(total, more string) string {
		return "this step puts the redo log at " + total + " on disk, about " + more + " more than now; " +
			diskCheck + more + diskRisk
	}
	const capacity, fileSize = "innodb_redo_log_capacity", "innodb_log_file_size"
	for name, c := range map[string]struct {
		knob, current, proposed, files string
		applied, want                  string
	}{
		// The note is about the capped step, not the target of 4096 MB.
		"capped":          {capacity, "100", "4096", "", "200", step("200 MB", "100 MB")},
		"uncapped":        {capacity, "1024", "1536", "", "1536", step("1536 MB", "512 MB")},
		"catalog maximum": {capacity, "100000", "131072", "", "131072", step("131072 MB", "31072 MB")},
		"two files": {fileSize, "48", "512", "2", "96",
			"this step puts the redo log at 192 MB on disk, about 96 MB more than now; " + diskCheck +
				"96 MB" + diskRiskAtStart},
		"unknown file count": {fileSize, "48", "512", "", "96",
			"this step makes each redo log file 96 MB, about 48 MB more than now; " + diskCheck +
				"48 MB free for each file, because data, undo and binary logs can also grow " +
				"there; without that room MySQL can refuse to start with the new size; " +
				"if that happens, put the old innodb_log_file_size back in my.cnf and start it again"},
		"reduction":  {capacity, "1024", "512", "", "512", ""},
		"other knob": {"innodb_io_capacity", "200", "2000", "", "400", ""},
	} {
		ctx := mysqlContext(t)
		if c.files != "" {
			ctx.Current["innodb_log_files_in_group"] = Setting{Value: c.files}
		}
		out, _ := Apply([]recommend.Recommendation{rec(c.knob, c.current, c.proposed, "MB")}, ctx)
		var want []string
		if c.want != "" {
			want = []string{c.want}
		}
		if len(out) != 1 || out[0].Recommended != c.applied || !slices.Equal(diskNotes(out), want) {
			t.Errorf("%s: %+v, want %s with %q", name, out, c.applied, want)
		}
	}
}

func TestMySQLRedoDiskNoteNotGiven(t *testing.T) {
	// A raise that the cap withholds leaves no note behind.
	out, warnings := Apply([]recommend.Recommendation{rec("innodb_redo_log_capacity", "0", "4096", "MB")}, mysqlContext(t))
	if len(out) != 0 || contains(warnings, "disk") {
		t.Errorf("dropped: %+v %q", out, warnings)
	}
	// The budget drops the pool raise; the note stays with the redo log raise.
	c := mysqlContext(t)
	c.RAMRatio = 0.01
	out, _ = Apply([]recommend.Recommendation{
		rec("innodb_buffer_pool_size", "128", "256", "MB"),
		rec("innodb_redo_log_capacity", "100", "200", "MB"),
	}, c)
	if len(out) != 1 || out[0].Knob != "innodb_redo_log_capacity" || len(diskNotes(out)) != 1 {
		t.Errorf("beside a dropped raise: %+v", out)
	}
	// Other engines have no such note.
	out, _ = Apply([]recommend.Recommendation{rec("innodb_redo_log_capacity", "100", "200", "MB")}, testContext(t))
	if len(out) != 1 || len(diskNotes(out)) != 0 {
		t.Errorf("postgres: %+v", out)
	}
}

// Too large a redo log can leave the server unable to start.
func TestMySQLRedoCapacityRisk(t *testing.T) {
	if k, ok := mysqlContext(t).Catalog.Get("innodb_redo_log_capacity", "8.4.3"); !ok || k.Risk != recommend.RiskCaution {
		t.Errorf("innodb_redo_log_capacity: %t %+v", ok, k)
	}
}
