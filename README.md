# tp-tuner

A command-line tool that analyzes a running PostgreSQL or MySQL server and recommends configuration changes, with the evidence, confidence and risk behind each one. Its sessions are read-only, and it changes a server only when you run `apply --yes` or `rollback`.

## Status

tp-tuner is in early development and has no release yet. It analyzes PostgreSQL 13 and later and MySQL 8.0 and later. MariaDB is not supported and is rejected.

| Command | Purpose |
|---|---|
| `tp-tuner inspect <target>` | Check connectivity, version, topology, managed service and privileges |
| `tp-tuner recommend <target>` | Analyze the server and print recommendations |
| `tp-tuner diff <target>` | Show current against recommended values |
| `tp-tuner apply <target>` | Apply recommendations; a dry run unless `--yes` |
| `tp-tuner rollback <change-id>` | Restore the values recorded before an apply |
| `tp-tuner collect <target>` | Save metric snapshots to a local store |
| `tp-tuner snapshots <target>` | List the stored snapshots |
| `tp-tuner knobs list --engine <engine>` | List the settings that tp-tuner knows, for `postgres` or `mysql` |
| `tp-tuner version` | Print the version |

Planned, and not available yet: ClickHouse, MongoDB and Elasticsearch support.

The [v1 spec](docs/SPEC.md) describes the full plan, including these engines.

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

The session is read-only, which does not prevent `apply` and `rollback` from changing global settings. To analyze only, a least-privilege user needs these grants; see [Privileges](#privileges) for the rest:

```sql
GRANT PROCESS, REPLICATION CLIENT ON *.* TO 'tuner'@'%';
GRANT SELECT ON performance_schema.* TO 'tuner'@'%';
GRANT SELECT ON sys.* TO 'tuner'@'%';
```

When `performance_schema` is OFF, statement digests, wait summaries, redo log files and `sys` views are not read, and tp-tuner says how to turn it on.

## Apply and roll back

```sh
tp-tuner diff prod --ram 16GB --cpus 4 --storage ssd          # current beside recommended
tp-tuner apply prod --ram 16GB --cpus 4 --storage ssd         # dry run
tp-tuner apply prod --ram 16GB --cpus 4 --storage ssd --yes   # change the server
tp-tuner rollback <change-id>                                 # put the earlier values back
```

`diff` and `apply` take the analysis flags of `recommend`, without `--format`. Without `--yes`, `apply` only reads: it prints the statements it would run, the config fragment it would write and what it refuses and why, and changes nothing on the server or on your machine. `rollback` acts at once; it has no `--yes`.

Read the dry run first. It shows the confidence, risk, reason and notes of each recommendation, the server's role, what `--yes` would skip or refuse and why, and the command that does what it showed.

### What is skipped or refused unless a flag says otherwise

- Advice of low confidence, which is all of it on a server that has run for less than 24 hours, unless `--allow-low-confidence` is given. It is left out before the memory budget, and out of the config fragment too. The flag lifts nothing else; where another reason applies as well, that one is shown.
- Without `--ram`: every increase of a memory setting, and every change that rests on the RAM of the host. Without `--cpus`: every change that rests on its CPU count. Detected values are those of the machine tp-tuner runs on, which through a tunnel, a virtual machine or a published port is not the database host. `recommend` and `diff` use them as before.
- Everything, the fragment included, when the server is a replica or its role is unknown, unless `--allow-replica` is given.
- An increase of a setting that was set before, when a counter behind the advice began before that may have been, or either time is unknown: the same activity would raise it twice. Set before means: it has a persisted entry, or, on MySQL, it was set at runtime, `SET GLOBAL` included. MySQL may also move that time at a `SET SESSION`, so a session that sets the variable may hold the advice back. For a value that is not persisted, a time no later than about a minute after the start counts as the start, not as a change. A persisted value with such a time has been in place since the start: the counters of a live read pass, and stored samples are compared with the time itself, so samples from before it hold the advice back. Where `performance_schema.variables_info` cannot be read, no setting is raised on counters. Run `tp-tuner collect` after the change and use `--source snapshots` with a window that starts after it. The time is that of `postgresql.auto.conf` on PostgreSQL, and the variable's `SET_TIME` on MySQL. MySQL's `table_open_cache`, `thread_cache_size`, `tmp_table_size` and `max_heap_table_size` are judged by their own rules instead; a raise of one that was set before is held back only when its time cannot be read. PostgreSQL's database counters are sums over all databases, so for them the counting began with the earliest reset among the databases with activity, and is unknown when one of them was never reset. From PostgreSQL 15 a database has no reset time until `pg_stat_reset()` is run in it, `template1` included, so there a repeat raise of `work_mem` or `autovacuum_vacuum_cost_limit` on a live read is normally held back: use `--source snapshots`. One limit: resetting the statistics of a single table or function (`pg_stat_reset_single_table_counters`, `pg_stat_reset_single_function_counters`) moves the database's `stats_reset` too, while its other counters go on. A raise can then repeat on older counters. A configuration file edited so that it keeps an old modification time is not detected. PostgreSQL also gives no time per setting for values from other configuration files, only when the files were last loaded, which every reload moves, tp-tuner's own included. `apply` does not refuse the raise of such a value: when the files were loaded after the counting began, it warns, and you have to check that the value was not already raised there. A later reload can hide an earlier one. On MySQL a value of an option file or the command line is read at the start only, so the warning comes when the counting, as of stored samples, began before the server last started.
- With `--source snapshots` or `prometheus`: everything, when the newest sample is older than the larger of 1 hour and twice the usual sampling interval, and never more than 24 hours. Its age is shown.
- With `--source prometheus`: everything, unless `--confirm-selector` repeats the configured selector exactly; the dry run prints it. On MySQL, if any sample the analysis rests on, the one just before the window included, names a `server_id` other than the connected server's, nothing is applied, whatever is confirmed; the message suggests a `--window` that starts after the switch. So does a window in which some samples name the connected server's `server_id` and others name none, as a sample without one cannot be told from another server's: use a `--window` that holds only samples that name it, or fix the exporter. If no sample names one, and always on PostgreSQL, the server behind the selector cannot be verified, and `apply` says so.

For `max_connections`, `max_worker_processes`, `max_wal_senders`, `max_prepared_transactions` and `max_locks_per_transaction` on PostgreSQL, raise the value on every standby first and then on the primary, and lower it on the primary first. The fragment says so, and `diff` and `apply` warn when the server has standbys.

### What `apply --yes` does

- A setting that can change online is persisted and put into effect: `ALTER SYSTEM` and `pg_reload_conf()` on PostgreSQL, `SET PERSIST` on MySQL. Settings are changed one at a time, decreases first, and each is read back before the next.
- A setting that needs a restart goes into a fragment (`<change-id>.postgresql.conf` or `<change-id>.my.cnf`). tp-tuner does not install it or restart anything. A value stored by `ALTER SYSTEM` or `SET PERSIST` overrides the file.
- Before the first change, a rollback file is written, and the advice with its confidence and reasons, what is skipped, all warnings and the command that rolls back are printed. If the file cannot be written, nothing is changed.
- Before each change, the checks of the server are made again.
- At the first failure it stops and does not roll back by itself. The error lists what changed, what failed and its state, what was not attempted, and the rollback command. An interrupt (Ctrl-C, `SIGTERM`, or `SIGHUP` unless the command was started to ignore it, as under `nohup`) stops before the next change; a change already begun is finished, checked and recorded. A second interrupt ends the process at once.
- A finished buffer pool resize that ends short of the size asked for by whole chunks, at most 0.5%, counts as applied, and the size it has is shown.

What is changed now stays within the memory budget on its own, so a value may be smaller than `recommend` shows until a restart has applied a reduction.

### What is refused

- Everything on a managed service (RDS, Aurora, Cloud SQL and the like).
- `innodb_redo_log_capacity`, always. tp-tuner cannot verify the free disk space over SQL, and raising it on a volume that is too small has crashed MySQL 8.0 and 8.4. Check the free space and set it by hand. No flag overrides this.
- Durability settings, unless `--allow-durability-tradeoffs` is given.
- An increase of a memory setting without `--ram`, as above.
- A setting whose current state could not be restored: on PostgreSQL, one set on the command line, in the environment, for the database or role, or by the session; on MySQL, one whose persisted value differs from the running one. A persisted or running value that tp-tuner cannot write back safely is refused too.
- On MySQL, `innodb_io_capacity` above the `innodb_io_capacity_max` that will be in effect, because the server would cap it.
- On MySQL, `innodb_buffer_pool_size` while `large_pages` is `ON` or cannot be read, in the dry run too. Each chunk of such a pool holds more than its size, so a resized pool reads a step more than it was set to. `rollback` does not refuse for this.
- All online changes, if a setting changed while it was being analyzed.

PostgreSQL: `pg_reload_conf()` also activates edits that others made to the configuration files and never loaded. So `apply` changes nothing while `pg_file_settings` shows an error, or while a configuration file is newer than the last reload or missing. File times are compared by the second: an edit reloaded within the second in which it was made still counts, and another `SELECT pg_reload_conf()` clears it. Files that `pg_hba.conf` includes are not checked, and `ALTER ROLE ... SET` or `ALTER DATABASE ... SET` values of other roles or databases, which override the new value for them, are not detected.

MySQL: `apply` changes nothing while `persisted_globals_load` is not `ON`, as the server would not load the values at its next start.

`max_wal_size` is a soft limit on disk use: raising it lets the WAL grow to that size, so check the free space.

### Rollback files

They go to the directory named by `TP_TUNER_CHANGES`, else `$XDG_DATA_HOME/tp-tuner/changes`, else `~/.local/share/tp-tuner/changes`. The files have mode `0600`. A directory that tp-tuner creates has mode `0700`; an existing one keeps its mode, and one that others may write is refused. `rollback` also refuses a file, or its directory, that the group or others may write. Both must be owned by the user tp-tuner runs as, root included, so run `apply` and `rollback` as the same user. On Windows neither `apply` nor `rollback` checks who owns or may write them. Each file holds the target name, the server's identity, the knobs, their earlier running and persisted values, the new values and how far each got, never user names or passwords. Keep it: without it `rollback` cannot run, and it lives only on the machine that ran `apply`.

`rollback` connects to the target of that name and refuses another server. MySQL needs the same `server_uuid` and the same host and port; the role may have changed, so a rollback works after a failover. PostgreSQL needs the same system identifier and role, and the same host and port or server process; a standby changed with `--allow-replica` and then promoted without a restart is the same server process, and is accepted.

It restores the running and the persisted value and checks both. A setting that had no persisted entry has none afterwards. A setting that someone else changed since is left alone and reported. So is, on MySQL, `innodb_io_capacity` or `innodb_io_capacity_max` when restoring it would cap it or move the other one, because that other one was changed since; the rest is restored, and the command exits with an error. If it fails part way, run it again, unless the message says what to do by hand instead.

On PostgreSQL the restore ends in `pg_reload_conf()`, which would also activate edits that others made to the configuration files. So `rollback` refuses, before it changes anything, while a file other than `postgresql.auto.conf` is newer than the last reload or missing, while a file has an error, or while it cannot check either. Review the edits and run `SELECT pg_reload_conf()`, or fix the errors, then run the rollback again; the rollback file stays usable. `postgresql.auto.conf` alone may be newer, as an apply whose reload failed leaves it, but only when nothing of anyone else waits in it. Waiting is: an entry, or a removed entry, of a setting outside this change, or an entry of a setting of this change with neither the applied nor the earlier stored value, that is not provably in effect. An entry is in effect when the running value comes from that file and equals it as text, as a number or as a memory size; anything else counts as waiting, and settings that need a restart are ignored. The refusal names the settings, never their values. A missing `postgresql.auto.conf` that supplies no running value is not an edit. When nothing is left to restore on the server, these checks are not made. On MySQL, what would stop `apply` only warns.

In an urgent case: a refused rollback changes nothing, and after a review and a `SELECT pg_reload_conf()` it can be run again at once.

- If the PostgreSQL server process is not the one that was changed (a restart, or a standby promoted behind the same name, which cannot be told apart), `rollback` restores what is ours but leaves the record open and says so. Running it again works; check the server that was changed.
- If the rollback file cannot be updated, the remaining settings are still restored, and the command ends with an error that says what could not be saved.
- `apply` and `rollback` of one change lock it (`<change-id>.lock`), so they cannot run together while the lock file can be opened. The lock goes when the process ends. When the lock file cannot even be opened, `rollback` warns and goes on without the lock, so make sure that nothing else is applying or rolling back that change; `apply` refuses.
- For `innodb_buffer_pool_size`, while the applied value is still persisted, any running size from the earlier one to the applied one, both included, is ours, as a resize can stop on the way; a size outside that range is left alone and reported. While a resize is running, `rollback` says so; run it again once it has finished. A resize that the server reports as failed, or a size it refuses (`Failed to validate requested buffer pool size.`), is over: `apply` stops, and `rollback` can follow. It stops at once unless the status already said the same before, and then after 30 seconds without a resize or the new size. A rollback notes in the rollback file that it has begun to restore the pool. From then on, with the earlier persisted value back in place, a size between the two is ours too, so a restore that ends part way can be run again. On MySQL a pool size counts only when the pool holds it, by `INNODB_BUFFER_POOL_STATS` (which takes `PROCESS`), as the variable can read a size that a failed resize never reached (without `PROCESS`, `rollback` still sends the restore, but ends with an error until the size can be read); before setting such a size again, `apply` and `rollback` set the size held, and where that cannot make the server resize, they report an error: use `SET GLOBAL` to set a size other than that one, or restart the server; for a rollback, take a size between the applied and the earlier one and run the rollback again afterwards. Do not use `SET PERSIST` for this, as `rollback` would then take the pool for a change by someone else.
- Before it sets the size held, and again before it sets the target, tp-tuner reads the pool and the persisted value again and stops if they changed, but SQL cannot close the gap between a read and the `SET` after it, so what someone else does in that gap can be undone. A size that comes back whole steps short is accepted only while the resize status reads as it did after tp-tuner's own `SET`; that status is read again after the other values. Someone else's resize to such a size is not told apart when it ends in the same second, as the status gives the time in whole seconds, or when it ends after tp-tuner's own resize but before tp-tuner has read the status.
- With small buffer pool chunks, a rollback that is run again can report a restore while up to a page per chunk is missing. With chunks of 1M that is up to about 1.6% of the size with 16 KB pages and 6.3% with 64 KB pages, and half as much with chunks of 2M.
- With very many small chunks, after an earlier failed resize, an `apply` cut off between two statements can leave the pool a few chunks larger, and `rollback` then takes that for a change by someone else.

### Privileges

MySQL needs, besides the grants for reading:

```sql
GRANT SYSTEM_VARIABLES_ADMIN ON *.* TO 'tuner'@'%';
-- only to change innodb_buffer_pool_size when it has no persisted entry
GRANT PERSIST_RO_VARIABLES_ADMIN ON *.* TO 'tuner'@'%';
```

MySQL asks for `PERSIST_RO_VARIABLES_ADMIN` to remove a persisted `innodb_buffer_pool_size`, though not to add one. Without it, that setting is refused.

PostgreSQL 15 and later:

```sql
GRANT pg_monitor TO tuner;
GRANT ALTER SYSTEM ON PARAMETER work_mem, random_page_cost TO tuner;   -- each setting to be changed
GRANT EXECUTE ON FUNCTION pg_reload_conf() TO tuner;
GRANT SELECT ON pg_file_settings TO tuner;
GRANT EXECUTE ON FUNCTION pg_show_all_file_settings() TO tuner;
GRANT EXECUTE ON FUNCTION pg_stat_file(text, boolean) TO tuner;
```

The functions are granted per database, so grant them in the database the target connects to. A configuration file outside the data directory also needs `pg_read_server_files`. These grants are powerful: keep the role for tp-tuner only. Before PostgreSQL 15, `ALTER SYSTEM` needs a superuser. Without the grant on `pg_stat_file`, `apply` cannot tell how old `postgresql.auto.conf` is, and does not raise a setting that has an entry in it on the strength of counters.

## Host hardware

Neither PostgreSQL nor MySQL reports the RAM or CPU count of its host over SQL. For a remote target, `recommend` requires `--ram` and `--cpus`. For a local target on Linux or macOS, it detects both on the machine it runs on, so pass them if the database runs in a container, in a virtual machine or behind a tunnel.

The storage type is never detected. Without `--storage`, there are no recommendations for these settings:

- PostgreSQL: `random_page_cost`, `effective_io_concurrency` and `autovacuum_vacuum_cost_limit`
- MySQL: `innodb_io_capacity` and `innodb_io_capacity_max`

Free disk space is not checked either. For a larger MySQL redo log, the recommendation names the growth of the redo log alone. Before you apply it, check that its volume has clearly more free space than that, because data, undo and binary logs can grow meanwhile.

## MySQL buffer pool size

MySQL rounds `innodb_buffer_pool_size`, and may refuse a change to it or take another size at the next start. So tp-tuner recommends a size only when it can tell that the server keeps it, both when set online and after a restart. On a very large pool the server may show up to a few chunks less after the online change, until the next restart, and a note says so.

Otherwise tp-tuner gives a warning instead. The warning says why and, where it can, what to set. More setups are tracked in [issue 70](https://github.com/tupora/tp-tuner/issues/70). A warning changes nothing: what it names you set yourself.

After a resize that failed, `innodb_buffer_pool_size` can read a size the pool does not hold. `recommend`, `apply` and `collect` then warn and use the size held, from `INNODB_BUFFER_POOL_STATS`: the advice (which counts it in whole chunks, with 1M chunks up to 1.6% too high with 16 KB pages and 6.7% with 64 KB pages) and the stored page total are for that pool, and the memory budget counts the larger of the two unless the pool is being lowered. A raise of the pool itself is limited only by what the other settings leave it, as it replaces the size shown. No size to restart with is named for such a pool. If a rollback is still open, finish it first; where it cannot resize the pool, set a size between the applied and the earlier one, other than the one shown, with `SET GLOBAL` and run it again. Otherwise restart the server, or set another size with `SET GLOBAL`, then run again. A size set that way is temporary: do not persist it, as an open rollback would then take the pool for a change by someone else. Without `PROCESS` they carry on with the size shown and say it is unverified. A server with no resize since it started is taken at its word. Not covered: Prometheus, whose exporter lacks the size held, so its page total can be too high after a failed resize; snapshots stored before this, which affect only the shares of free and dirty pages; and, with large pages, a pool short by less than one step (chunk size times instances), which is not noticed.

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

For `recommend` and `diff`, Prometheus history is not checked against the identity of the connected server: the selector alone says which server it is. `apply` asks you to confirm the selector, and compares MySQL's `server_id` where the samples give it.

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
