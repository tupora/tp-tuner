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

Every source yields samples with a declared kind per metric (counter or gauge). An interval with a server restart or a counter reset is skipped entirely, and the span that remains drives the 24-hour rule.

- Server identity: snapshots record the server identifier, the host and port, the role and the process start, and only those of the connected server are used. The identifier alone is not enough, because physical replicas and clones share it: the role must match, and either the host and port or the process start. Without an identifier on both sides the host and port and the role must match. After a failover behind the same address, history is kept if the identifier is shared and the interval across the change is skipped. MySQL servers never share an identifier, see Failover below. Prometheus history is not checked; the selector must match one server.
- Coverage: a counter seen for less than 90% of the time of the best covered one is left out and is unknown to the rules, not zero. The covered span is the shortest among the counters kept. When two snapshots name the same server process and both know its uptime, coverage counts the shorter of the clock and uptime differences and rates divide by the longer, with a warning when they disagree by more than 5 seconds plus 0.1% of the interval.
- 24-hour boundary: `collect` measures `--duration` from its first stored snapshot and takes a last one at the end. Local snapshots may use the last sample before the window, and the Prometheus query grid spans at least the window. A span that misses 24 hours by at most one usual sampling interval (known from three samples or more), capped at 15 minutes, passes the guardrail; reports show the true span.
- Timeouts: `--timeout` bounds each connect and collect. A collection still running when the duration ends is abandoned, and the last one is bounded by `--timeout`, so `collect` ends no later than the duration plus `--timeout` after its first snapshot, apart from the bounded waits to close a connection (2s) and for a locked store (5s per write). An interrupt takes no last snapshot and is not an error.
- Redirects: with a Prometheus token or basic authentication configured, a redirect to another scheme, host or port is refused.
- Duplicate series: only labels the metric mapping declares (`datid` and `datname` for `pg_stat_database`, `state` for the sum of the MySQL buffer pool pages) are aggregated away. Series that differ in any other label are an error that names it.
- MySQL restarts from Prometheus: the server start time is the time of the scrape minus `Uptime`, and it is required, because MySQL zeroes its counters on restart. A sample of `Uptime` taken against the grid time would move by up to a scrape interval. A change of `server_id`, read from the `global_variables` collector, is skipped and reported like a restart, also across samples that lack it. Two servers with the same `server_id`, or none in Prometheus, that started within 5 seconds of each other and leave no counter lower are not told apart.

## MySQL
MySQL 8.0 and later is read live, from `collect` snapshots or from Prometheus. The documented grants are `PROCESS`, `REPLICATION CLIENT`, and `SELECT` on `performance_schema` and `sys`.

- Snapshots: only the metrics listed with a kind in the MySQL adapter are kept. High-water marks, levels and sums over `performance_schema` summary tables are gauges, so a `TRUNCATE` of those tables does not drop an interval. From history, counters are deltas over the covered span and gauges are the last value, except that a `max_connections` reduction goes by the highest sampled peak and needs a known, zero count of refused connections. Settings, the redo log capacity in use and the times settings were changed are always read live. Snapshots also record the four settings judged by ratios, to tell how long the current value was in effect.
- Identity: the server ID is `server_uuid`, the endpoint is the dialled address without credentials, and the role is primary, replica or unknown. A role that cannot be read is unknown, never primary, and only matches unknown. A group replication member that its group gives no role, as in state `OFFLINE` or `ERROR`, has an unknown role, unless a replication channel of its own makes it a replica. MySQL reports uptime in whole seconds, so no process start is recorded: a restart is detected from uptime with a tolerance, and history is matched by server ID, role and endpoint.
- Failover: a failover to another server changes `server_uuid`. The snapshots of the earlier primary are kept when both were primaries at the same address, `gtid_executed` of the connected server holds transactions of the earlier one, and the snapshots show one handover: an unbroken run of the earlier server's, followed by the first of the connected one's. The interval across the change is skipped, and the report says how many snapshots are of the earlier primary. A setting counts as in effect before the handover only if those snapshots show the same value, and `Max_used_connections` is judged by the time since. After a failback the connected server goes on with its own snapshots only. The snapshots left out still show when it last took the address back, and `Max_used_connections` is judged by the time since then. The counters do not tell the time in between apart: unless the server was restarted, the interval across it is kept and counts as covered time. History starts afresh without GTIDs, and in group replication, which writes under the ID of the group. Two cases cannot be told from a failover: a writable copy of a running server at the same address, once it has snapshots of its own, and a `collect` that keeps its connection to the old server after the address moved.
- Flush: `FLUSH STATUS` restarts `Max_used_connections` but not the counters the rules read. That peak is judged by the time since the flush or the server start, whichever is shorter, both live and from history.
- Changed settings: a ratio rule counts only the part of the counters' period after `tmp_table_size`, `max_heap_table_size`, `table_open_cache` or `thread_cache_size` was set, and holds advice back when that is too little. A default, a value from an option file, or one persisted before the server start (`SET PERSIST_ONLY` takes effect only there) is dated from that start. From history, the recorded values correct that date: a value the snapshots show earlier counts from then, and one they show changing counts from the change. When snapshots agree but the setting was set between them, that time stands if the interval is more than a tenth of the period, or if the setting has no session value; other changes made and undone between two snapshots go unseen.
- Default temporary table limits: `SET SESSION` moves the time MySQL keeps for a setting, so a limit at its 16 MB default counts as changed only if it was persisted, a statement digest shows a `SET GLOBAL` or `SET PERSIST` of it, or snapshots show another value before. When the persisted settings or the statement digests cannot be read, it also counts as changed if its time moved since the server start. A `SET GLOBAL` leaves no such digest when it runs as a prepared statement or in a stored procedure, when `performance_schema` or the `statements_digest` consumer is off, or when the digest table is full or was truncated since; it then goes unnoticed in a live read.

## Recommendation record
Knob, current value, recommended value, unit, reason, evidence (metric, value, window), confidence (high, medium, low), risk (safe, caution, dangerous), whether a restart is required, apply method.

## Safety rules
- Read-only by default, with least-privilege roles documented per engine.
- Memory budget check: summed memory knobs must fit within the RAM ratio.
- A change is capped at 2x per run.
- Uptime or window under 24 hours lowers confidence to low and prints a warning. For history sources the covered span takes their place.
- In a live read, a recommendation resting on a statistics view younger than 24 hours is low, and one resting on a view with an unknown start is at most medium, each with a warning. History reads carry no per-view ages, except that of MySQL's `Max_used_connections`.
- Durability knobs (`innodb_flush_log_at_trx_commit`, `fsync`, `synchronous_commit`, translog durability) are never changed without `--allow-durability-tradeoffs`.
- Every apply writes a rollback file first.
- MySQL and PostgreSQL do not expose host RAM or CPU over SQL, so `--ram` and `--cpus` are required for remote targets.

## Apply and rollback
PostgreSQL and MySQL only. The README lists the files, the grants and the limits.

- `apply` without `--yes` reads only: no statement that changes the server, and no local file.
- Online changes use `ALTER SYSTEM` with `pg_reload_conf()`, or `SET PERSIST`. Each is verified by reading the running and the persisted value back. Restart settings go into a fragment that is not installed.
- Refused: managed services; `innodb_redo_log_capacity`, because free disk space cannot be verified over SQL; durability knobs without the flag; increases of memory knobs without `--ram`; settings whose running and persisted state could not both be restored; the MySQL buffer pool while `large_pages` is `ON` or cannot be read, as a resized pool then reads a step more than it was set to (`rollback` does not refuse for this).
- The memory budget is checked again for the changes applied now, without the reductions that wait for a restart.
- All states are read, and compared with those the advice rests on, before the first change; each is read again before its own change. The first failure stops the run, without an automatic rollback.
- The rollback file is written before the first change, and each change is marked in it before it is made. `rollback` restores the running and the persisted value, and leaves alone a setting that has since changed to a third value.
- PostgreSQL: `apply` changes nothing while a configuration file has an error or an edit that was not loaded. Because the reload after a restore would activate such an edit, `rollback` refuses too, before it changes anything, and also when it cannot check. Only `postgresql.auto.conf` may be newer than the last reload, as an apply whose reload failed leaves it that way, and only while no change waits in it that is not the rollback's own: an entry or a removal not provably in effect, for a setting outside the change or with a value the change neither applied nor found. Settings that need a restart are ignored. The refusal names settings, never values. A refused rollback changes nothing; after a review and a reload it can be run again at once.
- MySQL: what stops `apply` only warns in `rollback`, as a restore activates nothing else.
- `apply` skips advice whose confidence after the guardrails is low, unless `--allow-low-confidence`, before the memory budget and the ordering and from the fragment too. The flag lifts no other gate, and a reason it cannot lift is the one shown. `diff` shows the confidence; `recommend` is unchanged. Dry run and `--yes` use the same plan, and the dry run prints the command with the same flags.
- Without `--ram`, `apply` refuses every increase of a memory knob and every change whose evidence holds `host.ram_mb`; without `--cpus`, every change resting on `host.cpus`.
- A server whose role is not primary is refused, fragment included, unless `--allow-replica`.
- A setting that was set before is not raised when a counter behind the advice (evidence whose window is not `current`) began before the server may last have set the value, or either time is unknown: a persisted PostgreSQL entry, by the age of `postgresql.auto.conf`; a MySQL value persisted or set at runtime, by `SET_TIME`, which `SET SESSION` may move too, and every one where `variables_info` or the uptime cannot be read. On a source other than `DYNAMIC`, a value that is not persisted is unchanged when its `SET_TIME` is NULL or no later than a minute after the start. A persisted value with such a `SET_TIME` has been in place since the start: live counters, which cannot be older, pass; stored samples are compared with `SET_TIME` itself. PostgreSQL has no time per setting otherwise, only that of the last reload: a raise of a value from another configuration file is warned of when that reload is later than the start of the counting, and `apply` does not refuse it. The same warning covers a MySQL value of an option file or the command line when the counting began before the server started. The MySQL rules of `table_open_cache`, `thread_cache_size`, `tmp_table_size` and `max_heap_table_size` judge this themselves; `apply` refuses their raise of a set value only when its time cannot be read. For counters summed over PostgreSQL databases the counting began with the oldest `stats_reset` among the databases with activity, unknown when one is NULL (the normal state from PostgreSQL 15 until `pg_stat_reset()`); the confidence guard keeps the newest. Limit: resetting the statistics of one table or function moves the database's `stats_reset` while its other counters go on, so a raise can repeat on older counters. A file edit that keeps an old modification time is not detected.
- With history sources, `apply` shows the age of the newest sample and refuses when it exceeds the larger of 1 h and twice the usual interval, at most 24 h. Prometheus also needs `--confirm-selector` equal to the configured selector; a MySQL `server_id` in any analyzed sample, the lead-in included, that differs from the live one refuses even then. On MySQL, samples without one beside samples that name the live one refuse too. When none has one, and on PostgreSQL, the server is reported as unverified.
- Preflight runs before each change. The advice, what is skipped, all warnings and the rollback command are printed before the first. A buffer pool that ends short is reported with the size it has. One change is locked against a second apply or rollback, as long as the lock file can be opened. `rollback` refuses a file or directory others may write or that another user owns (root has no exception; no check on Windows), goes on without the lock, with a warning, when the lock file cannot be opened, goes on restoring when the file cannot be saved, reports what it left alone even when it stops, and on another PostgreSQL server process restores but leaves the record open.
- A buffer pool that ends short by whole chunks, at most 0.5%, is at the requested size. While the applied value is persisted, a running size between the earlier and the applied one, both included, makes the pool the rollback's. A failed resize, or a refused pool size, is final: `apply` fails at once on a failure status newer than its own `SET`, and after 30 s on one that reads as before when no resize was seen and the size is not reached. Before the first statement that restores the pool, the rollback file records that the restore has begun; with that and the earlier persisted value in place, a size between the two is the rollback's. A MySQL pool is at a size only when `INNODB_BUFFER_POOL_STATS` shows it holds it (the variable can read a size a failed resize never reached), and after a failed resize the size held is set before the target, so that the server resizes; the pool and the persisted value are read again before and after that step, and a change by someone else stops the run. A MySQL restore that would cap or move the other I/O capacity setting is skipped and reported, and the rest goes on. A PostgreSQL standby promoted without a restart is accepted as the recorded server. An ignored `SIGHUP` stays ignored.
- PostgreSQL settings a standby must not hold lower than its primary carry the order in the fragment, and `diff` and `apply` warn when there are standbys.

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

