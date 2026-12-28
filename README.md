# tp-tuner

A command-line tool that tunes MySQL, PostgreSQL, Elasticsearch, MongoDB and ClickHouse configurations.

## Metrics history

Engine counters are cumulative since the server started. A history source turns them into what happened during a window, and recommendations then rest on those deltas. Settings are always read live, so `recommend` still connects to the server.

### Local snapshots

```sh
tp-tuner collect prod --interval 60s --duration 7d
tp-tuner snapshots prod --window 7d
tp-tuner recommend prod --source snapshots --window 7d
```

`collect` stores one snapshot at once and then one per interval until the duration has passed or it is interrupted. It deletes snapshots of the target older than `--retention` (default `30d`, `0` keeps all). A collection that takes longer than `--timeout` (default `30s`) is abandoned: the first one ends the command, later ones print a warning and reconnect at the next interval. `snapshots` lists what is stored and needs no database connection.

Snapshots go to the SQLite file named by `TP_TUNER_STORE`, else `$XDG_DATA_HOME/tp-tuner/snapshots.db`, else `~/.local/share/tp-tuner/snapshots.db`. The file holds metric values and target names, never connection settings or secrets.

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

The selector must match one server. The URL must not contain a user name or password. Without `step`, the larger of 60s and a 500th of the window is used.

PostgreSQL metrics are read from [postgres_exporter](https://github.com/prometheus-community/postgres_exporter). Start it with `--collector.postmaster` so that restarts can be detected, and on PostgreSQL 17 or later with `--collector.stat_checkpointer` for the checkpoint counters. `pg_stat_wal`, `pg_stat_io` and `pg_stat_statements` are not read from Prometheus.

### Source and window

`--source` is `live` (the default), `snapshots` or `prometheus`. `--window` applies to the last two and defaults to `7d`; it takes Go durations and the `d` and `w` suffixes. The report warns when the data covers less than 90% of the window. Confidence is low when the data covers less than 24 hours.

### Restarts and resets

An interval between two samples in which the server restarted, or in which any counter went down (for example after `pg_stat_reset`), is skipped entirely and reported. It adds nothing to the deltas and does not count towards the covered window. Long gaps between samples are kept and reported.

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
