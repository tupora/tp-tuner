// SPDX-License-Identifier: FSL-1.1-ALv2

package mysql

import (
	"context"
	"slices"
	"testing"
)

// A managed service's customers have no my.cnf, so the advice names the
// provider. Each case finds the service without performance_schema being ON.
func TestPerformanceSchemaOffByService(t *testing.T) {
	const (
		detail = " to read statement and wait statistics"
		until  = "; until then the replica count is unknown"
		unread = "performance_schema is OFF: statement digests, wait summaries, redo log files and sys views were not read; "
		self   = "set performance_schema=ON in my.cnf and restart"
	)
	provider := func(name string) string {
		return "turn performance_schema on through the provider (" + name + ") and restart"
	}
	for name, tc := range map[string]struct {
		vars map[string]string
		host string
		fix  string
		// caveat follows the purpose of turning it on.
		caveat string
	}{
		"self-managed": {fix: self},
		"Amazon Aurora": {
			vars:   map[string]string{"aurora_version": "3.05.2", "basedir": "/rdsdbbin/mysql/"},
			fix:    provider("Amazon Aurora"),
			caveat: " (AWS advises against it on db.t2, db.t3 and db.t4g instances, which may run out of memory)",
		},
		"Amazon RDS": {vars: map[string]string{"basedir": "/rdsdbbin/mysql/"}, fix: provider("Amazon RDS")},
		"Google Cloud SQL": {
			vars:   map[string]string{"cloudsql_iam_authentication": "OFF"},
			fix:    provider("Google Cloud SQL"),
			caveat: " (not possible on shared-core instances)",
		},
		"Azure Database for MySQL": {
			host: "x.mysql.database.azure.com",
			fix:  provider("Azure Database for MySQL"),
		},
	} {
		off := func() *Adapter {
			q := server("8.4.3")
			q.results[performanceSchemaSQL] = rows{variable("performance_schema", "OFF")}
			vars := rows{variable("performance_schema", "OFF")}
			for k, v := range tc.vars {
				vars = append(vars, variable(k, v))
			}
			q.results[variablesSQL] = vars
			a := adapter(q)
			if tc.host != "" {
				a.host = tc.host
			}
			return a
		}
		ctx := context.Background()
		t.Run(name+"/Inspect", func(t *testing.T) {
			a := off()
			res, err := a.Inspect(ctx)
			if err != nil || len(res.MissingPrivileges) != 1 {
				t.Fatalf("Inspect = %+v, %v", res, err)
			}
			if got, want := res.MissingPrivileges[0].Detail, "is OFF; "+tc.fix+detail+tc.caveat+until; got != want {
				t.Errorf("detail = %q, want %q", got, want)
			}
			snap, err := a.Collect(ctx)
			if err != nil || len(snap.Warnings) != 0 {
				t.Errorf("Collect after Inspect = %v, %v", snap.Warnings, err)
			}
		})
		t.Run(name+"/Collect", func(t *testing.T) {
			snap, err := off().Collect(ctx)
			if want := []string{unread + tc.fix + " to get them" + tc.caveat}; err != nil || !slices.Equal(snap.Warnings, want) {
				t.Errorf("Collect = %q, %v, want %q", snap.Warnings, err, want)
			}
		})
	}
}
