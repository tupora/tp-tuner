// SPDX-License-Identifier: FSL-1.1-ALv2

package mysql

import (
	"slices"
	"testing"
	"time"

	"github.com/tupora/tp-tuner/internal/hostinfo"
	"github.com/tupora/tp-tuner/internal/recommend"
	"github.com/tupora/tp-tuner/internal/safety"
)

// The guardrails halve a value at most, so the rule has to go on until the
// target is reached.
func TestIOCapacityComesDownToTheHDDTarget(t *testing.T) {
	const io = "innodb_io_capacity"
	in := fixture(t)
	in.HostInfo.Storage = hostinfo.StorageHDD
	set(&in, io, "10000")
	var steps []string
	for range 10 {
		rec, ok := run(t, in)[io]
		if !ok {
			break
		}
		applied, _ := safety.Apply([]recommend.Recommendation{rec}, safety.Context{Catalog: in.Catalog,
			Version: in.Version, Host: in.HostInfo, Uptime: 72 * time.Hour})
		if len(applied) != 1 {
			break
		}
		steps = append(steps, applied[0].Recommended)
		set(&in, io, applied[0].Recommended)
	}
	if want := []string{"5000", "2500", "1250", "625", "313", "200"}; !slices.Equal(steps, want) {
		t.Errorf("steps = %q, want %q", steps, want)
	}
}
