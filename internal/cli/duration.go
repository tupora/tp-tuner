// SPDX-License-Identifier: FSL-1.1-ALv2

package cli

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// defaultWindow is how far back the history commands look.
const defaultWindow = "7d"

// parseDuration reads a Go duration, or a number of days ("7d") or weeks
// ("2w"). Negative durations are rejected.
func parseDuration(s string) (time.Duration, error) {
	var unit time.Duration
	switch {
	case strings.HasSuffix(s, "d"):
		unit = 24 * time.Hour
	case strings.HasSuffix(s, "w"):
		unit = 7 * 24 * time.Hour
	}
	var d time.Duration
	var err error
	if unit == 0 {
		d, err = time.ParseDuration(s)
	} else {
		var n float64
		n, err = strconv.ParseFloat(s[:len(s)-1], 64)
		if math.IsNaN(n) || math.Abs(n) > float64(math.MaxInt64/unit) {
			err = strconv.ErrRange
		}
		d = time.Duration(n * float64(unit))
	}
	if err != nil || d < 0 {
		return 0, fmt.Errorf("invalid duration %q (for example 90s, 24h, 7d or 2w)", s)
	}
	return d, nil
}

// durationFlag parses the value of a duration flag. allowZero permits 0.
func durationFlag(name, value string, allowZero bool) (time.Duration, error) {
	d, err := parseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("--%s: %w", name, err)
	}
	if d == 0 && !allowZero {
		return 0, fmt.Errorf("--%s must be greater than 0", name)
	}
	return d, nil
}
