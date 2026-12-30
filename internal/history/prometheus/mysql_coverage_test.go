// SPDX-License-Identifier: FSL-1.1-ALv2

package prometheus

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/tupora/tp-tuner/internal/engine"
	_ "github.com/tupora/tp-tuner/internal/engine/mysql" // declares the kinds and registers the rules
)

const mysqlSources = "status|innodb_metrics|statement_digests|waits|sys|redo_log_files|variables"

var (
	// A literal that starts like a metric name has to be a whole one: any other
	// is the start or the format of a name built at run time, which this test
	// cannot follow.
	mysqlPrefixed   = regexp.MustCompile(`^(?:` + mysqlSources + `)\.`)
	mysqlMetricName = regexp.MustCompile(`^(?:` + mysqlSources + `)\.\w+$`)
)

// mysqlRead returns the metrics the MySQL rules read. kinds.go declares them
// and collect.go reads them from a server, so neither says what a rule reads.
func mysqlRead(t *testing.T) map[string]bool {
	t.Helper()
	files, err := filepath.Glob("../../engine/mysql/*.go")
	if err != nil {
		t.Fatal(err)
	}
	read := map[string]bool{}
	scanned, allVariables := 0, false
	for _, f := range files {
		if base := filepath.Base(f); base == "kinds.go" || base == "collect.go" || strings.HasSuffix(base, "_test.go") {
			continue
		}
		set := token.NewFileSet()
		file, err := parser.ParseFile(set, f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		scanned++
		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.ValueSpec:
				// The declaration of the prefix is no use of it.
				if len(n.Names) == 1 && n.Names[0].Name == "variablePrefix" && len(n.Values) == 1 {
					if v, ok := n.Values[0].(*ast.BasicLit); ok && v.Value == `"variables."` {
						return false
					}
				}
			case *ast.Ident:
				allVariables = allVariables || n.Name == "variablePrefix"
			case *ast.BasicLit:
				if n.Kind != token.STRING {
					break
				}
				s, err := strconv.Unquote(n.Value)
				switch {
				case err != nil:
					t.Fatal(err)
				case mysqlMetricName.MatchString(s):
					read[s] = true
				case mysqlPrefixed.MatchString(s):
					t.Errorf("%s: %s starts like a metric name but is not one, so a name may be built at run time",
						set.Position(n.Pos()), n.Value)
				}
			}
			return true
		})
	}
	if allVariables {
		for name := range engine.MetricKinds("mysql") {
			if strings.HasPrefix(name, "variables.") {
				read[name] = true
			}
		}
	}
	// A pattern or path that stopped matching would pass everything.
	if scanned < 4 || len(read) < 25 || !read["status.Max_used_connections"] || !read["variables.tmp_table_size"] {
		t.Fatalf("scanned %d files and found %d metrics, is the scan still right?", scanned, len(read))
	}
	return read
}

func mysqlMapped() map[string]Query {
	out := map[string]Query{}
	for _, q := range (mysqlMapping{}).Queries() {
		out[q.Metric] = q
	}
	return out
}

func TestMySQLMetricsAreAccountedFor(t *testing.T) {
	read, mapped := mysqlRead(t), mysqlMapped()
	for name := range read {
		_, isMapped := mapped[name]
		if reason, ok := mysqlUnread[name]; ok {
			t.Errorf("a rule reads %s, which is listed as unread: %s", name, reason)
		} else if _, unavailable := mysqlUnavailable[name]; !isMapped && !unavailable {
			t.Errorf("a rule reads %s, which is neither mapped nor listed as unavailable", name)
		}
	}
	kinds := engine.MetricKinds("mysql")
	for name := range kinds {
		lists := 0
		if _, ok := mapped[name]; ok {
			lists++
		}
		if _, ok := mysqlUnavailable[name]; ok {
			lists++
		}
		if _, ok := mysqlUnread[name]; ok {
			lists++
		}
		if lists != 1 {
			t.Errorf("declared metric %s is in %d of the mapped, unavailable and unread lists", name, lists)
		}
	}
	for _, list := range []map[string]string{mysqlUnavailable, mysqlUnread} {
		for name := range list {
			if kinds[name] == "" {
				t.Errorf("%s is listed but not declared", name)
			}
		}
	}
}

func TestMySQLKindsMatchTheSnapshotSource(t *testing.T) {
	kinds, mapped := engine.MetricKinds("mysql"), mysqlMapped()
	if len(kinds) == 0 || len(mapped) != len((mysqlMapping{}).Queries()) {
		t.Fatalf("%d declared kinds, %d distinct mapped metrics", len(kinds), len(mapped))
	}
	for name, q := range mapped {
		if q.Kind != kinds[name] {
			t.Errorf("%s is mapped as %q, declared %q", name, q.Kind, kinds[name])
		}
	}
}
