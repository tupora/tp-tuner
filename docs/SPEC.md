# tp-tuner v1 spec

## Goal
`tp-tuner` is a single-binary CLI that connects to MySQL, PostgreSQL, Elasticsearch, MongoDB or ClickHouse and reads the engine's own performance schema plus metrics history. It outputs evidence-backed config recommendations and can optionally apply the ones that are safe to change at runtime.

## Non-goals (v1)
- Query rewriting or index advice.
- ML or Bayesian auto-tuning loops.
- OS or kernel changes; reported as advisories only.
- A daemon or web UI.
- Applying changes on managed services (RDS, Aurora, Cloud SQL, Atlas, Elastic Cloud, ClickHouse Cloud); advice only.
- Parsing MongoDB FTDC binary files.

## Commands
| Command | Purpose |
|---|---|
| `tp-tuner inspect <target>` | Check connectivity, version, topology, managed-service detection and privileges |
| `tp-tuner collect <target> [--interval 60s --duration 24h --retention 30d --timeout 30s]` | Save metric snapshots to the local store |
| `tp-tuner snapshots <target> [--window 7d --format table|json]` | List the stored snapshots |
| `tp-tuner recommend <target>` | Analyze and print recommendations |
| `tp-tuner diff <target>` | Show current against recommended values |
| `tp-tuner apply <target>` | Apply dynamic knobs and write config fragments for static ones; dry-run unless `--yes` |
| `tp-tuner rollback <change-id>` | Restore the values recorded before an apply |
| `tp-tuner knobs list --engine <e>` | Show the knob catalog |

`recommend` flags: `--source live|snapshots|prometheus`, `--window 7d`, `--profile auto|oltp|olap|mixed`, `--format table|json|md`, `--ram`, `--cpus`, `--storage ssd|nvme|hdd`. `--source` defaults to `live`; `--window` applies only to history sources and defaults to `7d`. Settings are read live with every source.

Targets live in `~/.config/tp-tuner/config.yaml`. Secrets come from an environment variable or a file, never from flags; a named variable that is unset or empty is an error.

## Evidence sources and knobs
| Engine | Evidence read | Main knobs | Apply method |
|---|---|---|---|
| MySQL 8.0+ | `performance_schema` digests and waits, `sys`, `SHOW GLOBAL STATUS/VARIABLES`, `INNODB_METRICS` | `innodb_buffer_pool_size`, redo log capacity, `innodb_io_capacity`, `max_connections`, `table_open_cache`, `tmp_table_size`, thread cache | `SET PERSIST`; `my.cnf` fragment |
| PostgreSQL 13+ | `pg_stat_statements`, `pg_stat_database`, `pg_stat_bgwriter`/`pg_stat_checkpointer`, `pg_stat_io`, `pg_stat_wal`, `pg_settings` | `shared_buffers`, `effective_cache_size`, `work_mem`, `maintenance_work_mem`, `max_wal_size`, `random_page_cost`, autovacuum, parallel workers | `ALTER SYSTEM` plus reload; restart flag from `pg_settings.context` |
| Elasticsearch 7/8 | `_nodes/stats` (JVM, GC, breakers, thread-pool rejections), `_cluster/settings?include_defaults`, `_cat/shards` | Heap size, circuit breakers, recovery and allocation limits, `refresh_interval`, shard-size advisories | `PUT _cluster/settings`; index settings; `jvm.options` fragment |
| MongoDB 5+ | `serverStatus` (WiredTiger cache, tickets, connections), `getParameter`, `getCmdLineOpts`, `system.profile` | WiredTiger cache size, connection limits, oplog size, `slowms`, journal and sync intervals | `setParameter`; `mongod.conf` fragment |
| ClickHouse 23+ | `system.query_log`, `metric_log`, `asynchronous_metric_log`, `part_log`, `settings`, `server_settings`, `parts`, `merges` | Server and per-query memory limits, `max_threads`, `max_concurrent_queries`, background pools, mark and uncompressed caches, external sort/group-by thresholds, parts thresholds | `config.d`/`users.d` fragment; settings profile |

## Metrics history
Engine counters are cumulative since their last reset, so history comes from three sources behind one interface:
- Local snapshots: `collect` writes to SQLite (`TP_TUNER_STORE`, default `~/.local/share/tp-tuner/snapshots.db`), and analysis uses deltas between snapshots.
- Prometheus: range queries against the standard exporters for each engine, configured in the `prometheus` block of a target (postgres_exporter and mysqld_exporter so far).
- Native logs: ClickHouse `*_log` tables are already time series.

Every source yields samples with a declared kind per metric (counter or gauge). An interval with a server restart or a counter reset is skipped entirely, and so is one across which local snapshots show the server in another role; a role that could not be read (unknown) counts as another one. The span that remains drives the 24-hour rule.

- Server identity: snapshots record the server identifier, the host and port, the role and the process start, and only those of the connected server are used. The identifier alone is not enough, because physical replicas and clones share it: the role must match, and either the host and port or the process start. Without an identifier on both sides the host and port and the role must match. After a failover behind the same address, history is kept if the identifier is shared and the interval across the change is skipped. MySQL servers never share an identifier, see Failover below. Prometheus history is not checked; the selector must match one server.
- Coverage: a counter seen for less than 90% of the time of the best covered one is left out and is unknown to the rules, not zero. The covered span is the shortest among the counters kept. When two snapshots name the same server process and both know its uptime, coverage counts the shorter of the clock and uptime differences and rates divide by the longer, with a warning when they disagree by more than 5 seconds plus 0.1% of the interval.
- 24-hour boundary: `collect` measures `--duration` from its first stored snapshot and takes a last one at the end. Local snapshots may use the last sample before the window, and the Prometheus query grid spans at least the window. A span that misses 24 hours by at most one usual sampling interval (known from three samples or more), capped at 15 minutes, passes the guardrail; reports show the true span.
- Timeouts: `--timeout` bounds each connect and collect. A collection still running when the duration ends is abandoned, and the last one is bounded by `--timeout`, so `collect` ends no later than the duration plus `--timeout` after its first snapshot, apart from the bounded waits to close a connection (2s) and for a locked store (5s per write). An interrupt takes no last snapshot and is not an error.
- Redirects: with a Prometheus token or basic authentication configured, a redirect to another scheme, host or port is refused.
- Duplicate series: only labels the metric mapping declares (`datid` and `datname` for `pg_stat_database`, `state` for the sum of the MySQL buffer pool pages) are aggregated away. Series that differ in any other label are an error that names it.
- MySQL restarts from Prometheus: the server start time is the time of the scrape minus `Uptime`, and it is required, because MySQL zeroes its counters on restart. A sample of `Uptime` taken against the grid time would move by up to a scrape interval. A change of `server_id`, read from the `global_variables` collector, is skipped and reported like a restart, also across samples that lack it. Two servers with the same `server_id`, or none in Prometheus, that started within 5 seconds of each other and leave no counter lower are not told apart.

## MySQL
MySQL 8.0 and later is read live, from `collect` snapshots or from Prometheus. The documented grants are `PROCESS`, `REPLICATION CLIENT`, and `SELECT` on `performance_schema` and `sys`.

- Snapshots: only the metrics listed with a kind in the MySQL adapter are kept. High-water marks, levels and sums over `performance_schema` summary tables are gauges, so a `TRUNCATE` of those tables does not drop an interval. From history, counters are deltas over the covered span and gauges are the last value, except that a `max_connections` reduction goes by the highest sampled peak and needs a known, zero count of refused connections. Settings, the redo log capacity in use, the times settings were changed and the server's uptime are always read live, so the age of `Max_used_connections` is given as of the report, and the report warns when the server restarted after the last sample. Snapshots also record the four settings judged by ratios, to tell how long the current value was in effect.
- Thread cache: the threads that filled the server up to its peak are not counted as churn. A live read takes `Max_used_connections` off `Threads_created`. A history takes off how far the sampled `Threads_connected` rose within each unbroken run of its data, not its highest value: connections already open at the first sample are not in the counters either. After `FLUSH STATUS` the live peak can only be guessed from `max_connections`, so there nothing is taken off: up to that number all created threads count as the filling, and beyond it all count as churn. Only a flush does this: a failover or failback narrows the time the peak is judged by for `max_connections`, but the threads of the filling still count from the server start. Snapshots taken before `Threads_connected` was collected, and a Prometheus history without `mysql_global_status_threads_connected`, have no such values: nothing is taken off for that time, and held connections can lead to a raise. Right after an upgrade such a raise can appear although newer snapshots exist, and that can last until the old snapshots have left the window. Samples far apart, as with the minutes-long steps of a long Prometheus window, can miss how high `Threads_connected` really rose, so less is taken off. With Prometheus, a restart after the last sample is told by two clocks, that of Prometheus and that of the machine running tp-tuner. A difference of up to half the uptime at that sample, at least 5 seconds and at most a minute, is not taken for a restart. A larger one can be, and a difference the other way can hide a restart that came shortly after the sample.
- Identity: the server ID is `server_uuid`, the endpoint is the dialled address without credentials, and the role is primary, replica or unknown. A role that cannot be read is unknown, never primary, and only matches unknown. A group replication member that its group gives no role, as in state `OFFLINE` or `ERROR`, has an unknown role, unless a replication channel of its own makes it a replica. MySQL reports uptime in whole seconds, so no process start is recorded: a restart is detected from uptime with a tolerance, and history is matched by server ID, role and endpoint.
- Failover: a failover to another server changes `server_uuid`. The snapshots of the earlier primary are kept when both were primaries at the same address, `gtid_executed` of the connected server holds transactions of the earlier one, and the snapshots show one handover: an unbroken run of the earlier server's, followed by the first of the connected one's. The interval across the change is skipped, and the report says how many snapshots are of the earlier primary. A setting counts as in effect before the handover only if those snapshots show the same value, and `Max_used_connections` is judged by the time since for `max_connections`. After a failback the connected server goes on with its own snapshots only. Snapshots of another primary at the address, though left out, show when the connected server last took the address back, and `Max_used_connections` is judged by the time since then for `max_connections`. Where snapshots were taken while the connected server had another role in between, the interval across that time is skipped; without any such snapshot the counters do not tell the time in between apart: unless the server was restarted, the interval across it is kept and counts as covered time. History starts afresh without GTIDs, and in group replication, which writes under the ID of the group. Two cases cannot be told from a failover: a writable copy of a running server at the same address, once it has snapshots of its own, and a `collect` that keeps its connection to the old server after the address moved.
- Flush: `FLUSH STATUS` restarts `Max_used_connections` but not the counters the rules read. That peak is judged by the time since the flush or the server start, whichever is shorter, both live and from history.
- Changed settings: a ratio rule counts only the part of the counters' period after `tmp_table_size`, `max_heap_table_size`, `table_open_cache` or `thread_cache_size` was set, and holds advice back when that is too little. A default, a value from an option file, or one persisted before the server start (`SET PERSIST_ONLY` takes effect only there) is dated from that start. From history, the recorded values correct that date: a value the snapshots show earlier counts from then, and one they show changing counts from the change. When snapshots agree but the setting was set between them, that time stands if the interval is more than a tenth of the period, or if the setting has no session value; other changes made and undone between two snapshots go unseen.
- Default temporary table limits: `SET SESSION` moves the time MySQL keeps for a setting, so a limit at its 16 MB default counts as changed only if it was persisted, a statement digest shows a `SET GLOBAL` or `SET PERSIST` of it, or snapshots show another value before. When the persisted settings or the statement digests cannot be read, it also counts as changed if its time moved since the server start. A `SET GLOBAL` leaves no such digest when it runs as a prepared statement or in a stored procedure, when `performance_schema` or the `statements_digest` consumer is off, or when the digest table is full or was truncated since; it then goes unnoticed in a live read.

## Recommendation record
Knob, current value, recommended value, unit, reason, evidence (metric, value, window), confidence (high, medium, low), risk (safe, caution, dangerous), whether a restart is required, apply method.

## Safety rules
- Read-only by default, with least-privilege roles documented per engine.
- Memory budget check: summed memory knobs must fit within the RAM ratio. For MySQL the sum is `innodb_buffer_pool_size`, `max_connections` times the session buffers (`sort_buffer_size`, `join_buffer_size`, `read_buffer_size`, `read_rnd_buffer_size`, `thread_stack`), the temporary table memory (`temptable_max_ram` once, or with the MEMORY engine the smaller of `tmp_table_size` and `max_heap_table_size` for each connection) and `key_buffer_size`, which tp-tuner counts but does not change. A temporary table setting or key buffer that cannot be read counts as zero.
- A change is capped at 2x per run.
- A MySQL redo log raise is marked caution and names the disk space the redo log takes after that step and how much more that is than now. That amount is the growth of the redo log alone. Clearly more free space is needed, because data, undo and binary logs can grow meanwhile. Free disk space cannot be read over SQL, so tp-tuner does not check it.
- Uptime or window under 24 hours lowers confidence to low and prints a warning. For history sources the covered span takes their place.
- In a live read, a recommendation resting on a statistics view younger than 24 hours is low, and one resting on a view with an unknown start is at most medium, each with a warning. History reads carry no per-view ages, except that of MySQL's `Max_used_connections`.
- Durability knobs (`innodb_flush_log_at_trx_commit`, `fsync`, `synchronous_commit`, translog durability) are never changed without `--allow-durability-tradeoffs`.
- Every apply writes a rollback file first.
- MySQL and PostgreSQL do not expose host RAM or CPU over SQL, so `--ram` and `--cpus` are required for remote targets.

## Architecture choices
- Go, single static binary, cobra CLI.
- Rules as typed Go code with an embedded YAML knob catalog; no rule DSL in v1.
- Heuristic, explainable rules; no ML.
- Pure-Go SQLite (`modernc.org/sqlite`), no CGO.
- PostgreSQL first, because `pg_settings` exposes context, units and bounds.

## License
FSL-1.1-ALv2, licensor Tupora. Free internal use; no competing product or service; each release converts to Apache-2.0 two years after publication.

## Test commands
- `go test ./...`
- `go test -tags=integration ./test/integration/...` (needs Docker)
- `golangci-lint run`

