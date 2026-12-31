# tp-tuner

A command-line tool that analyzes a running PostgreSQL or MySQL server and recommends configuration changes, with the evidence, confidence and risk behind each one. It connects in read-only mode and never changes the server.

## Status

tp-tuner is in early development and has no release yet. It analyzes PostgreSQL 13 and later and MySQL 8.0 and later. MariaDB is not supported and is rejected.

| Command | Purpose |
|---|---|
| `tp-tuner inspect <target>` | Check connectivity, version, topology, managed service and privileges |
| `tp-tuner recommend <target>` | Analyze the server and print recommendations |
| `tp-tuner collect <target>` | Save metric snapshots to a local store |
| `tp-tuner snapshots <target>` | List the stored snapshots |
| `tp-tuner knobs list --engine <engine>` | List the settings that tp-tuner knows, for `postgres` or `mysql` |
| `tp-tuner version` | Print the version |

Planned, and not available yet:

- ClickHouse, MongoDB and Elasticsearch support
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
```

The password comes from an environment variable or a file, never from a flag.

### MySQL targets

```yaml
targets:
  shop:
    engine: mysql
    host: db2.example.com
    port: 3306                     # the default
    user: tuner
    sslmode: verify-full           # optional
    password_env: TUNER_PASSWORD   # or password_file
```

`sslmode` is `disable`, `prefer`, `require` or `verify-full`. Without it, a remote server gets `require` and a local one gets `prefer`. Local means no `host`, `localhost`, a loopback address or a Unix socket path.

- `require` encrypts the connection but does not verify the server's certificate.
- `verify-full` also verifies the certificate and the host name.
- `prefer` uses TLS if the server offers it, without verifying the certificate.
- `disable` opts out of TLS.

The session is read-only. A least-privilege user needs these grants:

```sql
GRANT PROCESS, REPLICATION CLIENT ON *.* TO 'tuner'@'%';
GRANT SELECT ON performance_schema.* TO 'tuner'@'%';
GRANT SELECT ON sys.* TO 'tuner'@'%';
```

When `performance_schema` is OFF, statement digests, wait summaries, redo log files and `sys` views are not read, and tp-tuner says how to turn it on.

## Host hardware

Neither PostgreSQL nor MySQL reports the RAM or CPU count of its host over SQL. For a remote target, `recommend` requires `--ram` and `--cpus`. For a local target on Linux or macOS, it detects both on the machine it runs on, so pass them if the database runs in a container, in a virtual machine or behind a tunnel.

The storage type is never detected. Without `--storage`, there are no recommendations for these settings:

- PostgreSQL: `random_page_cost`, `effective_io_concurrency` and `autovacuum_vacuum_cost_limit`
- MySQL: `innodb_io_capacity` and `innodb_io_capacity_max`

Free disk space is not checked either. For a larger MySQL redo log, the recommendation names the growth of the redo log alone. Before you apply it, check that its volume has clearly more free space than that, because data, undo and binary logs can grow meanwhile.

## MySQL buffer pool size

MySQL rounds `innodb_buffer_pool_size`, and may refuse a change to it or take another size at the next start. So tp-tuner recommends a size only when it can tell that the server keeps it, both when set online and after a restart. On a very large pool the server may show up to a few chunks less after the online change, until the next restart, and a note says so.

Otherwise tp-tuner gives a warning instead. The warning says why and, where it can, what to set. More setups are tracked in [issue 70](https://github.com/tupora/tp-tuner/issues/70). tp-tuner never changes the server: you apply the settings yourself.

Whether the data already fits is judged by the free pages: more than a fifth free and no waits for a free page means no raise. This can mislead. The server itself keeps up to `innodb_lru_scan_depth` pages free in each pool instance, which in a small pool of large pages is over a fifth (1024 of the 4096 pages of a 128 MB pool with 32 KB pages), so a run at such a moment gives no advice. And pages of a large table that was since dropped can go on counting as used.

## Metrics history

Engine counters are cumulative: a live read says what happened since the statistics were last reset, which can be much longer than the period of interest or, for PostgreSQL, unknown. A history source turns them into what happened during a window, and recommendations then rest on those deltas. Settings are always read live, so `recommend` still connects to the server. Local snapshots and Prometheus work for PostgreSQL and MySQL.

### Local snapshots

```sh
tp-tuner collect prod --interval 60s --duration 7d
tp-tuner snapshots prod --window 7d
tp-tuner recommend prod --source snapshots --window 7d --ram 16GB --cpus 4 --storage ssd
```

`collect` stores one snapshot at once, then one per interval, and a last one when `--duration` has passed since the first, so the snapshots span at least the duration. Interrupting it stops it without a last snapshot. It deletes snapshots of the target older than `--retention` (default `30d`, `0` keeps all).

A collection that takes longer than `--timeout` (default `30s`) is abandoned: the first one ends the command, later ones print a warning and reconnect. A collection still running when the duration ends is abandoned as well, and the last one gets at most `--timeout`, so the command ends no later than the duration plus `--timeout` after its first snapshot, apart from short waits to close a connection that no longer answers (at most 2s each time) or for a snapshot store locked by another process (at most 5s per write).

`snapshots` lists what is stored, warns when a target holds snapshots of several servers, addresses or roles, and needs no database connection.

Snapshots go to the SQLite file named by `TP_TUNER_STORE`, else `$XDG_DATA_HOME/tp-tuner/snapshots.db`, else `~/.local/share/tp-tuner/snapshots.db`. The file holds metric values, target names and the identity of each server (identifier, host and port, role and, for PostgreSQL, process start), never user names, passwords or other secrets.

#### Which snapshots are used

`recommend --source snapshots` uses only the snapshots of the server it is connected to and, after a MySQL failover, of the earlier primary as described below, and warns about those it leaves out. PostgreSQL gives the server identifier through `pg_control_system()`, which any role may run unless that right was revoked. Physical replicas, and clones restored from a physical backup, share the identifier, so it is not enough on its own:

- With an identifier on both sides, the identifier and the role (primary or replica) must be equal, and either the host and port or the server process.
- Without an identifier on both sides, the host and port and the role must be equal.
- An identifier on one side only never matches.

MySQL uses `server_uuid` as the identifier. It records no process start, so the identifier, the role and the host and port must all be equal, except after a failover as described below. A role that cannot be read is unknown, and matches only unknown.

A failover behind the same address keeps the history of both servers if they share an identifier, and skips the interval across it. MySQL servers never share an identifier. There, the history of an earlier primary at the same address is kept when the connected primary holds its transactions (GTIDs) and the snapshots show one handover: an unbroken run of the earlier server's, followed by the first of the connected one's. The interval across the change is skipped here too. Without GTIDs, and in group replication, the history starts afresh. A target that now points at a replica, a clone or another server uses none of the old history, except that a writable MySQL copy with the GTIDs of its origin cannot be told from a failover once it has snapshots of its own. When a server changes its role and back, the snapshots taken in the other role are left out, and the interval across them is skipped. When no snapshot in the window matches, `recommend` fails and says why: they were taken in another role, or belong to another server.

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

A `*_env` setting that names a variable which is unset or empty is an error, here and for the target's own `password_env`. The selector must match one server. The URL must not contain a user name or password. Without `step`, the larger of 60s and a 500th of the window is used. The queries run on a grid that starts at or before the start of the window, spans at least the window and ends at most one step before now.

Prometheus history is not checked against the identity of the connected server: the selector alone says which server it is.

Only the `datid` and `datname` labels of `pg_stat_database` metrics are added up, and the `state` label of the MySQL buffer pool pages for their total. If series still differ in any other label, such as `job`, `instance`, `replica` or `cluster`, the command fails and names those labels and their values. This also happens when a label of the one server changed within the window.

With a bearer token or basic authentication configured, a redirect to another scheme, host or port is refused, so set the final URL in `url`. Redirects within the same origin are followed, at most 10.

PostgreSQL metrics are read from [postgres_exporter](https://github.com/prometheus-community/postgres_exporter). Start it with `--collector.postmaster` so that restarts can be detected, and on PostgreSQL 17 or later with `--collector.stat_checkpointer` for the checkpoint counters. `pg_stat_wal`, `pg_stat_io` and `pg_stat_statements` are not read from Prometheus.

MySQL metrics are read from [mysqld_exporter](https://github.com/prometheus/mysqld_exporter); the metric names were checked against v0.21.0 with MySQL 8.0 and 8.4. Its `global_status` and `global_variables` collectors, both on by default, are needed. Without `global_status`, `recommend` fails; without `global_variables`, only the server's own record says when the settings judged by ratios changed, and there is no `server_id` to tell a failover from the same server. Two more collectors are off by default:

| Flag | If it is off |
|---|---|
| `--collect.info_schema.innodb_metrics` | The redo log advice loses the checkpoint age against the point where flushing is forced, one of the two signs that raise it to `high` confidence. Before 8.0.30 it is the only one. |
| `--collect.perf_schema.eventsstatementssum` | The temporary table advice loses the statement digest sum from its evidence. The advice itself does not change. |

In either case the report warns about the missing series and names the flag. The checkpoint age values are also disabled in MySQL by default. Enable both in one option, because of a repeated `innodb_monitor_enable` only the last one counts:

```ini
[mysqld]
innodb_monitor_enable = log_lsn_checkpoint_age,log_max_modified_age_async
```

On a running server, use one `SET GLOBAL innodb_monitor_enable = '<name>'` for each.

The exporter's user needs these grants, which differ from those of the tuning user above:

```sql
GRANT PROCESS, REPLICATION CLIENT ON *.* TO 'exporter'@'%';
GRANT SELECT ON performance_schema.events_statements_summary_by_digest TO 'exporter'@'%';
```

`PROCESS` is for the InnoDB metrics and the `SELECT` for the statement sums. `REPLICATION CLIENT` is only for the `slave_status` collector, which is on by default and which tp-tuner does not read: without the grant, leave it out and start the exporter with `--no-collect.slave_status`.

The exporter does not export `Innodb_buffer_pool_pages_total`, so tp-tuner adds up the data, free and misc pages.

A restart is detected from `Uptime`, which every MySQL history needs. Three things can go unseen or look different from a live read:

- A peak of `Max_used_connections` that rises and is cleared by a restart or `FLUSH STATUS` between two grid points of the query is not seen.
- A change of `server_id`, as after a failover behind the selector, is skipped like a restart and reported as one, and so are the intervals across samples without it that lie between two different values. Changing `server_id` on a running server counts too. What stays unseen is a change between two servers that have the same `server_id`, or no `server_id` series, that started within 5 seconds of each other, with no counter lower.
- The start time is the time of the scrape minus `Uptime`, but the exporter reads `Uptime` some time after the scrape starts. By default its collectors share two database connections, so slow ones can delay that read. A delay that changes by more than 5 seconds from one sample to the next is reported as a restart that did not happen, and those intervals are skipped: there is less data, never a wrong delta.

### Source and window

`--source` is `live` (the default), `snapshots` or `prometheus`. `--window` applies to the last two and defaults to `7d`; it takes Go durations and the `d` and `w` suffixes. The report warns when the data covers less than 90% of the window. Confidence is low when the data covers less than 24 hours; data that misses 24 hours by no more than one usual sampling interval (known from three samples or more), and by no more than 15 minutes, passes, and the report still shows the span it covers. Local snapshots also use the last one taken before the window when it is no further from it than one usual sampling interval.

Each counter is covered only by the intervals that have it at both ends. A counter seen for less than 90% of the time of the best covered one is left out with a warning, and the covered span is the shortest among the rest. Rules treat a left-out counter as unknown, not as zero.

In a live read, each PostgreSQL statistics view also has its own age: a recommendation resting on a view reset less than 24 hours ago is `low`, and one resting on a view with an unknown start is at most `medium`, both with a warning. History reads are not judged this way: their evidence is labelled `delta over` the covered span.

### Restarts and resets

An interval between two samples in which the server restarted, or in which any counter went down (for example after `pg_stat_reset`), is skipped entirely and reported. So is an interval across which local snapshots show the server in another role. A skipped interval adds nothing to the deltas and does not count towards the covered window. Long gaps between samples are kept and reported. PostgreSQL snapshots record when the server process started, so any change of it is a restart. MySQL snapshots and other sources compare the start time implied by the uptime, and for MySQL snapshots a change of the identifier counts as a restart too.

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
