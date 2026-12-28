// SPDX-License-Identifier: FSL-1.1-ALv2

package report

import (
	"encoding/json"
	"io"

	"github.com/tupora/tp-tuner/internal/recommend"
)

func renderJSON(w io.Writer, r recommend.Report) error {
	if r.Recommendations == nil {
		r.Recommendations = []recommend.Recommendation{}
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(r)
}
