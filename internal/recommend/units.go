// SPDX-License-Identifier: FSL-1.1-ALv2

package recommend

import (
	"strconv"
	"strings"
)

// UnitBytes returns the size in bytes of one memory unit as used by
// PostgreSQL's pg_settings, for example "kB", "8kB" or "MB".
func UnitBytes(unit string) (int64, bool) {
	digits := len(unit) - len(strings.TrimLeft(unit, "0123456789"))
	mult := int64(1)
	if digits > 0 {
		n, err := strconv.ParseInt(unit[:digits], 10, 64)
		if err != nil {
			return 0, false
		}
		mult = n
	}
	switch unit[digits:] {
	case "B":
		return mult, true
	case "kB":
		return mult << 10, true
	case "MB":
		return mult << 20, true
	case "GB":
		return mult << 30, true
	case "TB":
		return mult << 40, true
	}
	return 0, false
}

// FormatNumber renders a knob value without exponent or trailing zeros.
func FormatNumber(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}
