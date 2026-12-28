// SPDX-License-Identifier: FSL-1.1-ALv2

// Package report renders recommendation reports.
package report

import (
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/tupora/tp-tuner/internal/recommend"
)

// Output formats.
const (
	FormatTable    = "table"
	FormatJSON     = "json"
	FormatMarkdown = "md"
)

// Formats lists the supported output formats.
var Formats = []string{FormatTable, FormatJSON, FormatMarkdown}

// ValidFormat returns an error for an unsupported format.
func ValidFormat(format string) error {
	if !slices.Contains(Formats, format) {
		return fmt.Errorf("unknown format %q (want %s)", format, strings.Join(Formats, ", "))
	}
	return nil
}

// Render writes r to w in the given format.
func Render(w io.Writer, format string, r recommend.Report) error {
	switch format {
	case FormatTable:
		return renderTable(w, r)
	case FormatJSON:
		return renderJSON(w, r)
	case FormatMarkdown:
		return renderMarkdown(w, r)
	}
	return ValidFormat(format)
}

// errWriter keeps the first write error so renderers can check it once.
type errWriter struct {
	w   io.Writer
	err error
}

func (e *errWriter) Write(p []byte) (int, error) {
	if e.err != nil {
		return 0, e.err
	}
	n, err := e.w.Write(p)
	e.err = err
	return n, err
}

// printf writes formatted text; a failure is kept in e.err.
func (e *errWriter) printf(format string, args ...any) {
	_, _ = fmt.Fprintf(e, format, args...)
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

// clean keeps server-supplied text on one line and free of control characters.
func clean(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || (r >= 0x7f && r < 0xa0) {
			return ' '
		}
		return r
	}, s)
}
