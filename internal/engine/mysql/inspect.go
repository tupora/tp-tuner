// SPDX-License-Identifier: FSL-1.1-ALv2

package mysql

import (
	"context"
	"fmt"
	"net"
	"slices"
	"strings"

	"github.com/tupora/tp-tuner/internal/engine"
)

// groupChannels are the replication channels group replication creates on
// every member.
var groupChannels = []string{"group_replication_applier", "group_replication_recovery"}

// The grants Inspect can name as missing.
const (
	grantProcess    = "PROCESS"
	grantPerfSchema = "SELECT on performance_schema"
	grantSys        = "SELECT on sys"
)

// roleUnknown is reported when the role cannot be read.
const roleUnknown = "unknown"

const (
	uptimeSQL = `SHOW GLOBAL STATUS LIKE 'Uptime'`

	gtidSQL = `SELECT @@GLOBAL.gtid_executed AS executed`

	replicationSQL = `SELECT 1 AS ok FROM performance_schema.replication_connection_configuration
WHERE CHANNEL_NAME NOT IN ('group_replication_applier', 'group_replication_recovery') LIMIT 1`
	memberRoleSQL = `SELECT MEMBER_ROLE AS role, MEMBER_STATE AS state FROM performance_schema.replication_group_members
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
	// The view above also reads performance_schema as the caller; this table
	// needs the sys grant alone.
	sysGrantProbeSQL = `SELECT 1 AS ok FROM sys.sys_config LIMIT 1`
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

	a.missingGrants = map[string]bool{}
	missing := func(name, detail string) {
		a.missingGrants[name] = true
		res.MissingPrivileges = append(res.MissingPrivileges, engine.Privilege{Name: name, Detail: detail})
	}
	// probe returns the first failure to run the queries.
	probe := func(queries ...string) error {
		for _, q := range queries {
			if _, err := a.q.Query(ctx, q); err != nil {
				return err
			}
		}
		return nil
	}
	// refused reports whether a grant would put err right. Any other failure
	// is reported as it is.
	refused := func(source string, err error) bool {
		if accessDenied(err) {
			return true
		}
		if err != nil {
			res.Warnings = append(res.Warnings, fmt.Sprintf("could not read %s: %s", source, firstLine(err)))
		}
		return false
	}

	var repl replication
	res.Server, repl = a.identity(ctx, v, vars)
	res.Topology.Role = res.Server.Role
	// SHOW GLOBAL VARIABLES cuts the value at 1024 characters. Without it the
	// history of an earlier primary is left out, which is reported there.
	if row, err := a.one(ctx, gtidSQL); err == nil {
		res.Predecessors = predecessors(text(row["executed"]), res.Server.ID)
	}
	if !repl.statusRead && refused("the replication status", repl.statusErr) {
		missing("REPLICATION CLIENT", "needed to tell whether the server is a replica; "+
			"GRANT REPLICATION CLIENT ON *.* TO the tuning user")
	}
	// What stays unknown without SELECT on performance_schema.
	var unknown []string
	// Outside a group the missing REPLICATION CLIENT says it all.
	if res.Server.Role == roleUnknown && repl.grouped {
		const role = "the role of this group replication member, which may be a secondary"
		// Without the replication status the members were not asked.
		err := repl.membersErr
		if !repl.statusRead {
			err = repl.statusErr
		}
		if refused(role, err) {
			unknown = append(unknown, role)
		}
	}
	if repl.offline {
		state := ""
		if repl.memberState != "" {
			state = " (MEMBER_STATE " + repl.memberState + ")"
		}
		res.Warnings = append(res.Warnings, "this server is not online in its replication group"+state+
			", so its role is unknown")
	}
	// The threads table is empty without performance_schema, and Replicas has
	// no value for unknown, so say so beside the zero.
	perfSchema := strings.EqualFold(vars["performance_schema"], "ON")
	row, countErr := a.one(ctx, replicasSQL)
	if countErr == nil && perfSchema {
		replicas, _ := number(row["replicas"])
		res.Topology.Replicas = int(replicas)
	} else if perfSchema && refused("the replica count (not zero)", countErr) {
		unknown = append(unknown, "the replica count (not zero)")
	}

	if refused("InnoDB metrics", probe(processProbeSQL)) {
		missing(grantProcess, "InnoDB metrics are not read without it; GRANT PROCESS ON *.* TO the tuning user")
	}
	if !perfSchema {
		missing("performance_schema", "is OFF; "+enablePerfSchema(detectManaged(vars, a.host),
			"to read statement and wait statistics")+"; until then the replica count is unknown")
		// Collect on this adapter need not say it again.
		a.performanceSchemaReported = true
	} else {
		if refused("statement digests and wait summaries", probe(digestsProbeSQL, waitsProbeSQL)) {
			detail := "statement digests, wait summaries, redo log files and sys views are not read without it, " +
				"so a temporary table limit at its default counts as changed even after only a SET SESSION"
			if len(unknown) > 0 {
				detail += ", and these are unknown: " + strings.Join(unknown, "; ")
				unknown = nil
			}
			missing(grantPerfSchema, detail+"; GRANT SELECT ON performance_schema.* TO the tuning user")
		}
		// A refusal of the view may be for performance_schema, so the grant on
		// sys is checked apart.
		if refused("memory usage", probe(sysProbeSQL)) && refused("memory usage", probe(sysGrantProbeSQL)) {
			missing(grantSys, "memory usage is not read without it; GRANT SELECT ON sys.* TO the tuning user")
		}
	}
	if len(unknown) > 0 {
		missing("replication details", "unknown: "+strings.Join(unknown, "; ")+
			"; GRANT SELECT ON performance_schema.* TO the tuning user")
	}

	res.ManagedService = detectManaged(vars, a.host)
	return res, ctx.Err()
}

// identity says which server the adapter is connected to, for Inspect and
// Collect alike, so that snapshots match the server they came from. It also
// returns what was learnt about replication.
//
// The ID is @@server_uuid, which SHOW GLOBAL VARIABLES lists. It belongs to one
// server, so after an asynchronous replication failover the new primary has
// another ID; predecessors ties the two together.
//
// Instance stays empty: MySQL reports its uptime in whole seconds, so a start
// time computed from it would wobble by a second and look like a restart in
// every interval. History compares uptimes instead, with a tolerance.
//
// A role that cannot be read is unknown, never primary. An unknown role only
// matches an unknown role (see Identity.Mismatch). Its samples may come from a
// secondary, so they are left out once the role can be read, rather than mixed
// with those of a primary.
func (a *Adapter) identity(ctx context.Context, v serverVersion, vars map[string]string) (engine.Identity, replication) {
	repl := a.role(ctx, v)
	id := engine.Identity{ID: vars["server_uuid"], Endpoint: a.endpoint, Role: repl.role}
	repl.grouped = repl.groupChannel || vars["group_replication_group_name"] != ""
	if repl.grouped && repl.role != engine.RoleReplica {
		// Before group replication starts, the server's row has no MEMBER_ID.
		repl.offline = repl.offline || repl.membersRead && !repl.listed
		if !repl.membersRead || repl.offline {
			id.Role = roleUnknown
		}
	}
	return id, repl
}

// predecessors lists the servers whose transactions the set of executed GTIDs
// holds, other than the server itself: a new primary has those of the one it
// took over from. Without GTIDs there is none. Group replication writes under
// the ID of the group, so there the set does not name the members.
func predecessors(executed, self string) []string {
	var out []string
	for _, set := range strings.Split(executed, ",") {
		id, _, ok := strings.Cut(strings.TrimSpace(set), ":")
		if ok && !strings.EqualFold(id, self) && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out
}

// endpoint formats the address that is dialled. A Unix socket is its path.
func endpoint(network, addr string) string {
	if network == "unix" {
		return addr
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	return net.JoinHostPort(strings.ToLower(strings.TrimSuffix(host, ".")), port)
}

// replication is what could be learnt about the server's part in replication.
type replication struct {
	role         string
	statusRead   bool // the replication channels could be read
	groupChannel bool // a group replication channel was among them
	grouped      bool // the server is in a replication group
	membersRead  bool // the group's member table could be read
	listed       bool // that table has a row for this server
	offline      bool // the server is not online in its group
	memberState  string
	statusErr    error
	membersErr   error
}

// role reports whether the server is a primary or a replica, or unknown when
// neither the replication tables nor SHOW REPLICA STATUS can be read.
//
// A replication channel other than group replication's own makes a replica.
// Group replication has its channels on the primary too, so a group member
// takes the role the group gives it. That needs SELECT on performance_schema;
// Inspect says when a member's role is unknown for lack of it. A member that
// the group gives no role, as in state ERROR or OFFLINE, is unknown too.
func (a *Adapter) role(ctx context.Context, v serverVersion) replication {
	out := replication{role: engine.RolePrimary}
	rows, err := a.q.Query(ctx, replicationSQL)
	if err != nil {
		status := slaveStatusSQL
		if v.atLeast(8, 0, 22) {
			status = replicaStatusSQL
		}
		rows, err = a.q.Query(ctx, status)
		rows = slices.DeleteFunc(slices.Clone(rows), func(r map[string]any) bool {
			group := slices.Contains(groupChannels, text(r["Channel_Name"]))
			out.groupChannel = out.groupChannel || group
			return group
		})
	}
	if err != nil {
		out.role, out.statusErr = roleUnknown, err
		return out
	}
	out.statusRead = true
	if len(rows) > 0 {
		out.role = engine.RoleReplica
		return out
	}
	// Empty when this server is not in a group.
	members, err := a.q.Query(ctx, memberRoleSQL)
	out.membersRead, out.membersErr = err == nil, err
	if err == nil && len(members) > 0 {
		out.listed, out.memberState = true, text(members[0]["state"])
		switch text(members[0]["role"]) {
		case "PRIMARY":
		case "SECONDARY":
			out.role = engine.RoleReplica
		default:
			out.role, out.offline = roleUnknown, true
		}
	}
	return out
}

const selfManagedPerfSchema = "set performance_schema=ON in my.cnf and restart"

// enablePerfSchema says how to turn performance_schema on and what for. A
// managed service's customers have no my.cnf, and some providers limit which
// instances should or can run it:
// https://docs.aws.amazon.com/AmazonRDS/latest/AuroraUserGuide/AuroraMySQL.BestPractices.Performance.html
// https://docs.cloud.google.com/sql/docs/mysql/flags#tips-performance-schema
func enablePerfSchema(service, purpose string) string {
	if service == "" {
		return selfManagedPerfSchema + " " + purpose
	}
	advice := "turn performance_schema on through the provider (" + service + ") and restart " + purpose
	switch service {
	case "Amazon Aurora":
		advice += " (AWS advises against it on db.t2, db.t3 and db.t4g instances, which may run out of memory)"
	case "Google Cloud SQL":
		advice += " (not possible on shared-core instances)"
	}
	return advice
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
