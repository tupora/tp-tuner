// SPDX-License-Identifier: FSL-1.1-ALv2

package change

import (
	"fmt"
	"math/big"
	"strings"

	"github.com/tupora/tp-tuner/internal/engine"
	"github.com/tupora/tp-tuner/internal/recommend"
)

const logFileSize = "innodb_log_file_size"

// standbyOrdered are the PostgreSQL settings a standby must not hold lower than
// its primary.
var standbyOrdered = map[string]bool{
	"max_connections": true, "max_worker_processes": true, "max_wal_senders": true,
	"max_prepared_transactions": true, "max_locks_per_transaction": true,
}

const standbyOrder = "raise on every standby first, then the primary; lower on the primary first"

// StandbyWarning tells the order to change the settings in when a server has
// standbys; empty when it has none or none of them is concerned.
func StandbyWarning(replicas int, knobs []string) string {
	var concerned []string
	for _, k := range knobs {
		if standbyOrdered[k] {
			concerned = append(concerned, k)
		}
	}
	if replicas <= 0 || len(concerned) == 0 {
		return ""
	}
	return fmt.Sprintf("this server has %d standby(s); for %s, %s", replicas,
		strings.Join(concerned, ", "), standbyOrder)
}

// FragmentName is the file a fragment is written to.
func FragmentName(engineName, id string) string {
	if engineName == "mysql" {
		return id + ".my.cnf"
	}
	return id + ".postgresql.conf"
}

// Fragment is the config file text for the settings that need a restart. Only
// names and values that pass the statement whitelists are written, so that no
// server-supplied text can add a line.
func Fragment(engineName, id string, steps []Step) string {
	stored, reset := "ALTER SYSTEM", "ALTER SYSTEM RESET <name>"
	if engineName == "mysql" {
		stored, reset = "SET PERSIST", "RESET PERSIST <name>"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# tp-tuner change %s\n"+
		"# These settings take effect only after a server RESTART.\n"+
		"# tp-tuner did not install this file: add the settings to the server's configuration yourself.\n"+
		"# A value stored by %s overrides the configuration file; remove it with %s.\n", id, stored, reset)
	if engineName == "mysql" {
		b.WriteString("\n[mysqld]\n")
	}
	for _, s := range steps {
		if engine.CheckName(s.Knob) != nil || engine.CheckValue("postgres", s.To) != nil {
			continue
		}
		from := "unknown"
		if engine.CheckValue("postgres", s.From) == nil {
			from = sized(engineName, s.From, s.Unit)
		}
		fmt.Fprintf(&b, "\n# previous value: %s\n", from)
		if engineName != "mysql" && standbyOrdered[s.Knob] {
			b.WriteString("# " + standbyOrder + "\n")
		}
		if s.Knob == logFileSize {
			b.WriteString("# check the free disk space first: the server keeps " +
				"innodb_log_files_in_group redo log files of this size\n")
		}
		value := sized(engineName, s.To, s.Unit)
		if engineName != "mysql" {
			value = "'" + value + "'"
		}
		fmt.Fprintf(&b, "%s = %s\n", s.Knob, value)
	}
	return b.String()
}

// sized writes a value with a unit suffix the config file takes, in the
// largest of MB and kB that holds it exactly.
func sized(engineName, value, unit string) string {
	factor, ok := recommend.UnitBytes(unit)
	n, isInt := new(big.Int).SetString(value, 10)
	if !ok || !isInt || n.Sign() < 0 {
		return value
	}
	bytes := n.Mul(n, big.NewInt(factor))
	suffixes := []struct {
		name  string
		bytes int64
	}{{"MB", 1 << 20}, {"kB", 1 << 10}}
	if engineName == "mysql" {
		suffixes[0].name, suffixes[1].name = "M", "K"
	}
	for _, s := range suffixes {
		q, r := new(big.Int).QuoRem(bytes, big.NewInt(s.bytes), new(big.Int))
		if r.Sign() == 0 {
			return q.String() + s.name
		}
	}
	if engineName == "mysql" {
		return bytes.String()
	}
	return bytes.String() + "B"
}
