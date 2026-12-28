// SPDX-License-Identifier: FSL-1.1-ALv2

package mysql

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/tupora/tp-tuner/internal/engine"
)

// groupChannels are the replication channels group replication creates on
// every member.
var groupChannels = []string{"group_replication_applier", "group_replication_recovery"}

const (
	uptimeSQL = `SHOW GLOBAL STATUS LIKE 'Uptime'`

	replicationSQL = `SELECT 1 AS ok FROM performance_schema.replication_connection_configuration
WHERE CHANNEL_NAME NOT IN ('group_replication_applier', 'group_replication_recovery') LIMIT 1`
	memberRoleSQL = `SELECT MEMBER_ROLE AS role FROM performance_schema.replication_group_members
WHERE MEMBER_ID = @@server_uuid`
	// SHOW REPLICA STATUS exists from 8.0.22; 8.4 removed SHOW SLAVE STATUS.
	replicaStatusSQL = `SHOW REPLICA STATUS`
	slaveStatusSQL   = `SHOW SLAVE STATUS`

	replicasSQL = `SELECT COUNT(*) AS replicas FROM performance_schema.threads
WHERE PROCESSLIST_COMMAND IN ('Binlog Dump', 'Binlog Dump GTID')`

	processProbeSQL = `SELECT 1 AS ok FROM information_schema.INNODB_METRICS LIMIT 1`
	digestsProbeSQL = `SELECT 1 AS ok FROM performance_schema.events_statements_summary_by_digest LIMIT 1`
	waitsProbeSQL   = `SELECT 1 AS ok FROM performance_schema.events_waits_summary_global_by_event_name LIMIT 1`
	sysProbeSQL     = `SELECT 1 AS ok FROM sys.x$memory_global_total LIMIT 1`
)

// Inspect describes the server and names missing privileges.
func (a *Adapter) Inspect(ctx context.Context) (engine.InspectResult, error) {
	var res engine.InspectResult
	v, err := a.version(ctx)
	if err != nil {
		return res, err
	}
	res.Version = v.text

	vars, err := a.variables(ctx)
	if err != nil {
		return res, err
	}

	up, err := a.one(ctx, uptimeSQL)
	if err != nil {
		return res, fmt.Errorf("read uptime: %w", err)
	}
	n, _ := number(up["Value"])
	res.Uptime = seconds(n)

	missing := func(name, detail string) {
		res.MissingPrivileges = append(res.MissingPrivileges, engine.Privilege{Name: name, Detail: detail})
	}
	// probe reports whether every query can be run.
	probe := func(queries ...string) bool {
		for _, q := range queries {
			if _, err := a.q.Query(ctx, q); err != nil {
				return false
			}
		}
		return true
	}

	role, ok := a.role(ctx, v)
	res.Topology.Role = role
	if !ok {
		missing("REPLICATION CLIENT", "needed to tell whether the server is a replica; "+
			"GRANT REPLICATION CLIENT ON *.* TO the tuning user")
	}
	// The threads table is empty without performance_schema, and Replicas has
	// no value for unknown, so say so beside the zero.
	perfSchema := strings.EqualFold(vars["performance_schema"], "ON")
	row, countErr := a.one(ctx, replicasSQL)
	if countErr == nil && perfSchema {
		replicas, _ := number(row["replicas"])
		res.Topology.Replicas = int(replicas)
	}

	if !probe(processProbeSQL) {
		missing("PROCESS", "needed to read InnoDB metrics; GRANT PROCESS ON *.* TO the tuning user")
	}
	if !perfSchema {
		missing("performance_schema", "is OFF; set performance_schema=ON in my.cnf and restart "+
			"to read statement and wait statistics; until then the replica count is unknown")
		// Collect on this adapter need not say it again.
		a.performanceSchemaReported = true
	} else {
		if !probe(digestsProbeSQL, waitsProbeSQL) {
			missing("SELECT on performance_schema", "needed to read statement and wait statistics; "+
				"GRANT SELECT ON performance_schema.* TO the tuning user")
		}
		if !probe(sysProbeSQL) {
			missing("SELECT on sys", "needed to read memory usage; GRANT SELECT ON sys.* TO the tuning user")
		}
	}

	if perfSchema && countErr != nil {
		unknown := "the replica count is unknown rather than zero"
		i := slices.IndexFunc(res.MissingPrivileges, func(p engine.Privilege) bool {
			return p.Name == "SELECT on performance_schema"
		})
		if i >= 0 {
			res.MissingPrivileges[i].Detail += "; " + unknown
		} else {
			missing("replica count", "could not be read, so "+unknown+"; "+
				"GRANT SELECT ON performance_schema.* TO the tuning user")
		}
	}

	res.ManagedService = detectManaged(vars, a.host)
	return res, ctx.Err()
}

// role reports whether the server is a primary or a replica. It returns false
// when that could not be read.
//
// A replication channel other than group replication's own makes a replica.
// Group replication has its channels on the primary too, so a group member
// takes the role the group gives it.
func (a *Adapter) role(ctx context.Context, v serverVersion) (string, bool) {
	rows, err := a.q.Query(ctx, replicationSQL)
	if err != nil {
		status := slaveStatusSQL
		if v.atLeast(8, 0, 22) {
			status = replicaStatusSQL
		}
		rows, err = a.q.Query(ctx, status)
		rows = slices.DeleteFunc(slices.Clone(rows), func(r map[string]any) bool {
			return slices.Contains(groupChannels, text(r["Channel_Name"]))
		})
	}
	if err != nil {
		return engine.RolePrimary, false
	}
	if len(rows) > 0 {
		return engine.RoleReplica, true
	}
	// Empty when this server is not in a group, and unreadable without SELECT
	// on performance_schema, which Inspect reports.
	members, err := a.q.Query(ctx, memberRoleSQL)
	if err == nil && len(members) > 0 && text(members[0]["role"]) == "SECONDARY" {
		return engine.RoleReplica, true
	}
	return engine.RolePrimary, true
}

// detectManaged recognizes managed services from their variables and host
// names. Azure sets no variable of its own, so it is recognised only by its
// host name.
func detectManaged(vars map[string]string, host string) string {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	hasPrefix := func(prefix string) bool {
		for name := range vars {
			if strings.HasPrefix(name, prefix) {
				return true
			}
		}
		return false
	}
	_, aurora := vars["aurora_version"]
	switch {
	case aurora:
		return "Amazon Aurora"
	case strings.HasPrefix(vars["basedir"], "/rdsdbbin/"), hasPrefix("rds_"),
		strings.HasSuffix(host, ".rds.amazonaws.com"), strings.HasSuffix(host, ".rds.amazonaws.com.cn"):
		return "Amazon RDS"
	case hasPrefix("cloudsql_"), strings.Contains(vars["version"], "-google"):
		return "Google Cloud SQL"
	case strings.HasSuffix(host, ".mysql.database.azure.com"):
		return "Azure Database for MySQL"
	}
	return ""
}
