// SPDX-License-Identifier: FSL-1.1-ALv2

package postgres

import (
	"context"
	"fmt"
	"regexp"
	"testing"

	"github.com/tupora/tp-tuner/internal/engine"
)

var columnAlias = regexp.MustCompile(`AS ([a-z_]+)`)

// TestEveryMetricHasAKind fills every column the collector queries select, so
// that a new column without a declared kind fails here.
func TestEveryMetricHasAKind(t *testing.T) {
	kinds := engine.MetricKinds(Name)
	emitted := map[string]bool{}
	for _, major := range []int{13, 14, 16, 17} {
		t.Run(fmt.Sprintf("pg%d", major), func(t *testing.T) {
			q := server(major)
			queries := []string{databaseSQL, fmt.Sprintf(statementsSQLFormat, statementsView)}
			for _, c := range collectors {
				queries = append(queries, c.sql)
			}
			for _, sql := range queries {
				row := map[string]any{}
				for _, m := range columnAlias.FindAllStringSubmatch(sql, -1) {
					row[m[1]] = 1.0
				}
				if len(row) == 0 {
					t.Fatalf("no columns found in %s", sql)
				}
				if _, ok := q.results[sql]; ok {
					q.results[sql] = rows{row}
				}
			}
			snap, err := adapter(q).Collect(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			for name := range snap.Metrics {
				emitted[name] = true
				if k := kinds[name]; k != engine.MetricCounter && k != engine.MetricGauge {
					t.Errorf("metric %s has no declared kind", name)
				}
			}
		})
	}
	for name := range kinds {
		if !emitted[name] {
			t.Errorf("declared metric %s is never collected", name)
		}
	}
}
