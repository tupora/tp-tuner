# tp-tuner

A command-line tool that analyzes a running PostgreSQL or MySQL server and recommends configuration changes, with the evidence, confidence and risk behind each one. It connects in read-only mode and never changes the server.

## Status

tp-tuner is in early development and has no release yet. It supports PostgreSQL 13 and later, and MySQL 8.0 and later. MariaDB is not supported.

| Command | Purpose |
|---|---|
| `tp-tuner inspect <target>` | Check connectivity, version, topology, managed service and privileges |
| `tp-tuner recommend <target>` | Analyze the server and print recommendations |
| `tp-tuner collect <target>` | Save metric snapshots to a local store |
| `tp-tuner snapshots <target>` | List the stored snapshots |
| `tp-tuner knobs list --engine postgres` | List the settings that tp-tuner knows for an engine (`postgres` or `mysql`) |
| `tp-tuner version` | Print the version |

Planned, and not available yet:

- ClickHouse, MongoDB and Elasticsearch support
- Prometheus history for MySQL
- the `diff`, `apply` and `rollback` commands

The [v1 spec](docs/SPEC.md) describes the full plan, including these features.

## Targets

A `<target>` is a name defined in `~/.config/tp-tuner/config.yaml`, or in the file named by `TP_TUNER_CONFIG`:

```yaml
targets:
  prod:
    engine: postgres
    host: db1.example.com
    user: tuner
    database: postgres
    password_env: TUNER_PASSWORD   # or password_file
  shop:
    engine: mysql
    host: db2.example.com
    user: tuner
    password_env: SHOP_PASSWORD
```

### MySQL

Create a user that can read statistics and nothing else:

```sql
CREATE USER 'tuner'@'%' IDENTIFIED BY '...';
GRANT PROCESS, REPLICATION CLIENT ON *.* TO 'tuner'@'%';
GRANT SELECT ON performance_schema.* TO 'tuner'@'%';
GRANT SELECT ON sys.* TO 'tuner'@'%';
```

`tp-tuner inspect` names the grants that are missing. Without them, `recommend` still runs on what it can read, and warns.

A connection to another machine must be encrypted. If the server offers no TLS, set `sslmode: disable` on the target to connect without it. `sslmode: verify-full` also checks the server's certificate.

Recommendations cover the InnoDB buffer pool, redo log and IO capacity, connections, the thread and table caches, and the limits for temporary tables. Most can be applied with `SET PERSIST`; the report says when one needs `my.cnf` and a restart.

MySQL rounds `innodb_buffer_pool_size` up to a multiple of its chunk size times its number of instances, and may use other values for these two after a restart. tp-tuner recommends only sizes that stay the same. When it cannot tell what the next start will use, for example because one of the two was changed with `SET PERSIST_ONLY`, it holds the size back, or keeps it below 1 GB, and says why.

## Host hardware

Neither PostgreSQL nor MySQL reports the RAM or CPU count of its host. For a remote target, `recommend` requires `--ram` and `--cpus`. For a local target on Linux or macOS, it detects both on the machine it runs on, so pass them if the database runs in a container, in a virtual machine or behind a tunnel.

The storage type is never detected. Without `--storage`, there are no recommendations for `random_page_cost`, `effective_io_concurrency` and `autovacuum_vacuum_cost_limit` on PostgreSQL, or for `innodb_io_capacity` and `innodb_io_capacity_max` on MySQL.

MySQL 8.4 and later sizes its buffer pool instances by the CPUs of the machine, even in a container with a CPU limit. For MySQL, pass the CPU count of the machine as `--cpus`, not the limit.

## Metrics history

Engine counters are cumulative: a live read says what happened since the statistics were last reset, which can be much longer than the period of interest or, for PostgreSQL, unknown. A history source turns them into what happened during a window, and recommendations then rest on those deltas. Settings are always read live, so `recommend` still connects to the server.

### Local snapshots

```sh
tp-tuner collect prod --interval 60s --duration 7d
tp-tuner snapshots prod --window 7d
tp-tuner recommend prod --source snapshots --window 7d --ram 16GB --cpus 4 --storage ssd
```

`collect` stores one snapshot at once, then one per interval, and a last one when `--duration` has passed since the first, so the snapshots span at least the duration. Interrupting it stops it without a last snapshot. It deletes snapshots of the target older than `--retention` (default `30d`, `0` keeps all).

A collection that takes longer than `--timeout` (default `30s`) is abandoned: the first one ends the command, later ones print a warning and reconnect. A collection still running when the duration ends is abandoned as well, and the last one gets at most `--timeout`, so the command ends no later than the duration plus `--timeout` after its first snapshot, apart from short waits to close a connection that no longer answers (at most 2s each time) or for a snapshot store locked by another process (at most 5s per write).

`snapshots` lists what is stored, warns when a target holds snapshots of several servers or addresses, and needs no database connection.

Snapshots go to the SQLite file named by `TP_TUNER_STORE`, else `$XDG_DATA_HOME/tp-tuner/snapshots.db`, else `~/.local/share/tp-tuner/snapshots.db`. The file holds metric values, target names and the identity of each server (identifier, host and port, role and process start), never user names, passwords or other secrets.

#### Which snapshots are used

`recommend --source snapshots` uses only the snapshots of the server it is connected to, and warns about those it leaves out. PostgreSQL gives the server identifier through `pg_control_system()`, which any role may run unless that right was revoked. Physical replicas, and clones restored from a physical backup, share the identifier, so it is not enough on its own:

- With an identifier on both sides, the identifier and the role (primary or replica) must be equal, and either the host and port or the server process.
- Without an identifier on both sides, the host and port and the role must be equal.
- An identifier on one side only never matches.

A failover behind the same address keeps the history of both servers if they share an identifier, and skips the interval across it. MySQL servers never share an identifier. There, the history of an earlier primary at the same address is kept when the connected primary holds its transactions (GTIDs) and the snapshots show one handover: an unbroken run of the earlier server's, followed by the first of the connected one's. A target that now points at a replica, a clone or another server uses none of the old history, except that a writable MySQL copy with the GTIDs of its origin cannot be told from a failover once it has snapshots of its own. When no snapshot in the window matches, `recommend` fails and says that they belong to another server.

An engine that does not yet declare which metrics are counters cannot use this source: `recommend --source snapshots` fails at once, and `collect` warns.

### Prometheus

Add a `prometheus` block to the target in the config file:

```yaml
targets:
  prod:
    engine: postgres
    host: db1.example.com
    prometheus:
      url: https://prometheus.example.com
      selector: instance="db1:9187"   # label matchers, without braces
      step: 5m                        # optional
      bearer_token_env: PROM_TOKEN    # or bearer_token_file
      # or basic authentication:
      # username: tuner
      # password_env: PROM_PASSWORD   # or password_file
```

Then select the source:

```sh
tp-tuner recommend prod --source prometheus --window 7d --ram 16GB --cpus 4 --storage ssd
```

The Prometheus source supports PostgreSQL only for now.

A `*_env` setting that names a variable which is unset or empty is an error, here and for the target's own `password_env`. The selector must match one server. The URL must not contain a user name or password. Without `step`, the larger of 60s and a 500th of the window is used. The queries run on a grid that starts at or before the start of the window, spans at least the window and ends at most one step before now.

Prometheus history is not checked against the identity of the connected server: the selector alone says which server it is.

Only the `datid` and `datname` labels of `pg_stat_database` metrics are added up. If series still differ in any other label, such as `job`, `instance`, `replica` or `cluster`, the command fails and names those labels and their values. This also happens when a label of the one server changed within the window.

With a bearer token or basic authentication configured, a redirect to another scheme, host or port is refused, so set the final URL in `url`. Redirects within the same origin are followed, at most 10.

PostgreSQL metrics are read from [postgres_exporter](https://github.com/prometheus-community/postgres_exporter). Start it with `--collector.postmaster` so that restarts can be detected, and on PostgreSQL 17 or later with `--collector.stat_checkpointer` for the checkpoint counters. `pg_stat_wal`, `pg_stat_io` and `pg_stat_statements` are not read from Prometheus.

### Source and window

`--source` is `live` (the default), `snapshots` or `prometheus`. `--window` applies to the last two and defaults to `7d`; it takes Go durations and the `d` and `w` suffixes. The report warns when the data covers less than 90% of the window. Confidence is low when the data covers less than 24 hours; data that misses 24 hours by no more than one usual sampling interval (known from three samples or more), and by no more than 15 minutes, passes, and the report still shows the span it covers. Local snapshots also use the last one taken before the window when it is no further from it than one usual sampling interval.

Each counter is covered only by the intervals that have it at both ends. A counter seen for less than 90% of the time of the best covered one is left out with a warning, and the covered span is the shortest among the rest. Rules treat a left-out counter as unknown, not as zero.

In a live read, each PostgreSQL statistics view also has its own age: a recommendation resting on a view reset less than 24 hours ago is `low`, and one resting on a view with an unknown start is at most `medium`, both with a warning. History reads are not judged this way: their evidence is labelled `delta over` the covered span.

### Restarts and resets

An interval between two samples in which the server restarted, or in which any counter went down (for example after `pg_stat_reset`), is skipped entirely and reported. It adds nothing to the deltas and does not count towards the covered window. Long gaps between samples are kept and reported. PostgreSQL snapshots record when the server process started, so any change of it is a restart; MySQL snapshots and other sources compare the start time implied by the uptime.

## License

`tp-tuner` is licensed by Tupora, the licensor, under the Functional Source License, Version 1.1, ALv2 Future License (FSL-1.1-ALv2). The [LICENSE](LICENSE) file holds the binding terms; this is a summary.

- Internal use is free.
- You may not offer it in a competing product or service.
- Each release converts to the Apache License 2.0 two years after publication.

## SPDX headers

Every Go source file starts with this line:

```go
// SPDX-License-Identifier: FSL-1.1-ALv2
```

Add it to each new `.go` file, above the package comment or `package` clause.
