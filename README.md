# tp-tuner

A command-line tool that tunes MySQL, PostgreSQL, Elasticsearch, MongoDB and ClickHouse configurations.

## Metrics history

Engine counters are cumulative: a live read says what happened since the statistics were last reset, which can be much longer than the period of interest or, for PostgreSQL, unknown. A history source turns them into what happened during a window, and recommendations then rest on those deltas. Settings are always read live, so `recommend` still connects to the server.

### Local snapshots

```sh
tp-tuner collect prod --interval 60s --duration 7d
tp-tuner snapshots prod --window 7d
tp-tuner recommend prod --source snapshots --window 7d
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

A failover behind the same address keeps the history of both servers if they share an identifier, and skips the interval across it. A target that now points at a replica, a clone or another server uses none of the old history. When no snapshot in the window matches, `recommend` fails and says that they belong to another server.

An engine that does not yet declare which metrics are counters cannot use this source: `recommend --source snapshots` fails at once, and `collect` warns.

### Prometheus

Add a `prometheus` block to the target and run `tp-tuner recommend prod --source prometheus`.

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

An interval between two samples in which the server restarted, or in which any counter went down (for example after `pg_stat_reset`), is skipped entirely and reported. It adds nothing to the deltas and does not count towards the covered window. Long gaps between samples are kept and reported. Snapshots record when the server process started, so any change of it is a restart; other sources compare the start time implied by the uptime.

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
