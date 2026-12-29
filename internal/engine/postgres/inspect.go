// SPDX-License-Identifier: FSL-1.1-ALv2

package postgres

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/tupora/tp-tuner/internal/engine"
)

const (
	topologySQL = `SELECT pg_is_in_recovery() AS in_recovery,
       (SELECT count(*) FROM pg_stat_replication)::float8 AS replicas`

	// PostgreSQL 15 began to require that a predefined role is inherited.
	// Before that membership was enough, also for a NOINHERIT role.
	rolesSQL = `SELECT pg_has_role(current_user, 'pg_read_all_stats', mode) AS pg_read_all_stats,
       pg_has_role(current_user, 'pg_read_all_stats', 'member') AS pg_read_all_stats_member,
       pg_has_role(current_user, 'pg_read_all_settings', mode) AS pg_read_all_settings,
       pg_has_role(current_user, 'pg_read_all_settings', 'member') AS pg_read_all_settings_member,
       (SELECT rolinherit FROM pg_roles WHERE rolname = current_user) AS inherits
FROM (SELECT CASE WHEN current_setting('server_version_num')::int >= 150000
                  THEN 'usage' ELSE 'member' END AS mode) AS check_mode`

	managedSQL = `SELECT name FROM pg_settings
WHERE name LIKE 'rds.%' OR name LIKE 'cloudsql.%' OR name LIKE 'azure.%'
ORDER BY name`

	// The start time is formatted here so that it does not depend on the
	// session's time zone or date style.
	processSQL = `SELECT pg_is_in_recovery() AS in_recovery,
       to_char(pg_postmaster_start_time() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"') AS started`

	// Any role may run this on PostgreSQL 13 to 17 unless EXECUTE was revoked.
	systemSQL = `SELECT system_identifier::text AS system_identifier FROM pg_control_system()`

	// %s is the schema-qualified, quoted view name.
	statementsProbeFormat = `SELECT 1 AS ok FROM %s LIMIT 1`
)

// Inspect describes the server and names missing privileges.
func (a *Adapter) Inspect(ctx context.Context) (engine.InspectResult, error) {
	var res engine.InspectResult
	v, err := a.version(ctx)
	if err != nil {
		return res, err
	}
	res.Version = v.text

	up, err := a.one(ctx, uptimeSQL)
	if err != nil {
		return res, fmt.Errorf("read uptime: %w", err)
	}
	res.Uptime = seconds(up["uptime_seconds"])

	if res.Server, err = a.identity(ctx); err != nil {
		return res, err
	}

	topo, err := a.one(ctx, topologySQL)
	if err != nil {
		return res, fmt.Errorf("read topology: %w", err)
	}
	res.Topology.Role = engine.RolePrimary
	if standby, _ := topo["in_recovery"].(bool); standby {
		res.Topology.Role = engine.RoleReplica
	}
	replicas, _ := number(topo["replicas"])
	res.Topology.Replicas = int(replicas)

	roles, err := a.one(ctx, rolesSQL)
	if err != nil {
		return res, fmt.Errorf("read role membership: %w", err)
	}
	for _, p := range []engine.Privilege{
		{Name: "pg_read_all_stats", Detail: "needed to read other users' statistics; GRANT pg_monitor to the tuning role"},
		{Name: "pg_read_all_settings", Detail: "needed to read restricted settings; GRANT pg_monitor to the tuning role"},
	} {
		if usable, _ := roles[p.Name].(bool); !usable {
			if member, _ := roles[p.Name+"_member"].(bool); member {
				inherits, _ := roles["inherits"].(bool)
				p.Detail = notInherited(v.major, inherits)
			}
			res.MissingPrivileges = append(res.MissingPrivileges, p)
		}
	}

	missingStatements := func(detail string) {
		res.MissingPrivileges = append(res.MissingPrivileges, engine.Privilege{Name: "pg_stat_statements", Detail: detail})
	}
	view, err := a.statementsView(ctx)
	switch {
	case err != nil:
		return res, fmt.Errorf("check pg_stat_statements: %w", err)
	case view == "":
		missingStatements("extension is not installed; add it to shared_preload_libraries and run CREATE EXTENSION pg_stat_statements")
	default:
		if _, err := a.q.Query(ctx, fmt.Sprintf(statementsProbeFormat, view)); err != nil {
			missingStatements("extension is installed but cannot be read: " + firstLine(err))
		}
	}

	rows, err := a.q.Query(ctx, managedSQL)
	if err != nil {
		return res, fmt.Errorf("detect managed service: %w", err)
	}
	names := make([]string, 0, len(rows))
	for _, r := range rows {
		names = append(names, text(r["name"]))
	}
	res.ManagedService = detectManaged(names, a.host)
	return res, nil
}

// notInherited explains a membership that gives no privilege, which happens
// from PostgreSQL 15 on. Since 16 inheritance is a property of each grant, and
// the role's INHERIT attribute no longer changes existing ones. On 15, a role
// that has the attribute is blocked by a NOINHERIT group it is a member
// through, so it needs a grant of its own.
func notInherited(major int, inherits bool) string {
	fix := "ALTER ROLE <tuning role> INHERIT"
	switch {
	case major >= 16:
		fix = "GRANT pg_monitor TO <tuning role> WITH INHERIT TRUE"
	case inherits:
		fix = "GRANT pg_monitor TO <tuning role>"
	}
	return "the tuning role is a member but does not inherit this role; run " + fix
}

// identity says which server the adapter is connected to. The ID stays empty
// when the server refuses to give it, as some managed services do.
func (a *Adapter) identity(ctx context.Context) (engine.Identity, error) {
	row, err := a.one(ctx, processSQL)
	if err != nil {
		return engine.Identity{}, fmt.Errorf("read server identity: %w", err)
	}
	id := engine.Identity{Endpoint: a.endpoint, Role: engine.RolePrimary, Instance: text(row["started"])}
	if standby, _ := row["in_recovery"].(bool); standby {
		id.Role = engine.RoleReplica
	}
	system, err := a.one(ctx, systemSQL)
	var refused *pgconn.PgError
	switch {
	case err == nil:
		id.ID = text(system["system_identifier"])
	case !errors.As(err, &refused):
		return engine.Identity{}, fmt.Errorf("read server identifier: %w", err)
	}
	return id, nil
}

// endpoint formats the host and port of a connection. A Unix socket keeps its
// directory as the host.
func endpoint(host string, port uint16) string {
	if !strings.HasPrefix(host, "/") {
		host = strings.ToLower(strings.TrimSuffix(host, "."))
	}
	return net.JoinHostPort(host, strconv.Itoa(int(port)))
}

// detectManaged recognizes managed services from their setting prefixes and
// host names.
func detectManaged(settings []string, host string) string {
	for _, m := range []struct{ prefix, service string }{
		{"rds.", "Amazon RDS/Aurora"},
		{"cloudsql.", "Google Cloud SQL"},
		{"azure.", "Azure Database for PostgreSQL"},
	} {
		for _, name := range settings {
			if strings.HasPrefix(name, m.prefix) {
				return m.service
			}
		}
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	for _, m := range []struct{ suffix, service string }{
		{".rds.amazonaws.com", "Amazon RDS/Aurora"},
		{".rds.amazonaws.com.cn", "Amazon RDS/Aurora"},
		{".sql.goog", "Google Cloud SQL"},
		{".database.azure.com", "Azure Database for PostgreSQL"},
	} {
		if strings.HasSuffix(host, m.suffix) {
			return m.service
		}
	}
	return ""
}
