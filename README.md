# LocSync

English · [简体中文](README.zh-CN.md) · [MIT License](LICENSE)

**v0.2.0** adds `follow` and `takeover` for systemd deployments. Run one command per host. [Setup and switching order](HANDOVER.md) · [Release notes](CHANGELOG.md)

LocSync is a companion sync tool for the **WNMP ecosystem**. We recommend using LocSync with WNMP to replicate MariaDB databases and website files across servers.

[WNMP website](https://wnmp.org) · [WNMP on GitHub](https://github.com/lowphpcom/wnmp)

LocSync copies MariaDB databases and a Linux directory from one sender to one receiver. Both nodes use the same Go binary. The sender opens the connections and pushes an initial snapshot followed by incremental changes. The receiver returns progress, file requests and acknowledgements. Only the current sender publishes changes.

```text
Sender                      TLS 1.3                     Receiver
MariaDB   ── snapshot + GTID row events ──────────────▶ MariaDB
Directory ── inventory + changed files ───────────────▶ Directory
                   one TCP port, two connections
```

The streams run independently over mutually authenticated TLS. Replication needs neither SSH access nor a public MariaDB port.

> **Before you start** • Use an empty target MariaDB instance for the initial copy. Review both file roots. Files at matching paths on the receiver can be replaced. Keep independent backups. Database transactions and file changes do not share a recovery point.

## Disaster recovery and performance

A typical deployment serves traffic on A and keeps B ready in another location. LocSync subscribes to MariaDB's binlog through a local Unix socket on A and watches the website directory. Only B's LocSync port needs to be reachable from A. Follow the [failover and failback guide](HANDOVER.md) to switch direction with a single writer at each stage.

| Phase | Resource use and operational impact |
| --- | --- |
| Initial copy | Export, compression, checksums and import consume CPU, disk I/O and bandwidth. Schedule the first copy off peak and reserve space for snapshots and logs. |
| Database changes | With standard asynchronous replication, application commits do not wait for a remote LocSync acknowledgement. MariaDB writes and serves the binlog. LocSync persists transactions locally and sends them in windows. The receiver commits each in order and acknowledges the committed prefix. |
| File changes | Linux inotify watches the directory. LocSync batches events, compares inventories and transfers new or modified files as needed. |

Compare peak commit latency, CPU, disk I/O and bandwidth before and after deployment. Track both GTID positions and the last completed file batch. An accidental database deletion also reaches the replica. Retain independent historical backups for point-in-time recovery.

## Scheduled full database backups

Configure the top-level `backup` object in `config.json` and restart LocSync. Backups are off by default. Only the active sender runs them, using its local settings. Enable backups on both hosts if the standby should take over the schedule when promoted.

**Every 6 hours, with 7 days of retention**. The first run starts immediately when no backup exists. Subsequent intervals start at the last successful completion. Use `24` for a 24-hour interval.

```json
{
  "backup": { "enabled": true, "interval_hours": 6, "keep_days": 7 }
}
```

**Daily at 03:00 UTC+08:00**. Replace `interval_hours` with `daily_at`, including the UTC offset. If the first startup is after today's scheduled time, the first backup runs immediately.

```json
{
  "backup": { "enabled": true, "daily_at": "03:00+08:00", "keep_days": 7 }
}
```

LocSync runs local `mariadb-dump --all-databases` independently of `sync.include`. The dump includes privilege tables and LocSync progress. Protect these files and test restores in isolation. Concurrent writes to nontransactional tables can affect consistency.

Archives are local to `node_dir/backups/` (normally `node/backups/`) with UTC timestamps and a `.sql.gz` extension. Keep the node directory outside the synced tree. Backups use `sync.snapshot_timeout_seconds` and `sync.max_snapshot_mb`. LocSync removes expired archives only after verifying gzip integrity and publishing a new backup. Failed backups retry after five minutes. Arrange off-site storage separately.

Set `backup.max_total_mb` to cap completed archives by size. Zero selects age-based retention only. Cleanup always keeps the latest successful archive, even when it exceeds the cap. Initial snapshots and scheduled dumps run one at a time. The top-level `min_free_mb` defaults to 256 and is checked before large writes and queue updates. Sizes use MiB. Reserve additional room for temporary files, imports and filesystem overhead.

## Quick start

### 1. Check prerequisites

Build with Go 1.26 or newer. The [Windows build script](build-release.cmd) produces Linux and Windows amd64 binaries. This guide uses the **Linux binary** on Linux or WSL. Directory monitoring requires Linux inotify. Database replication connects to local MariaDB Unix sockets.

| Sender | Receiver |
| --- | --- |
| MariaDB with binary logging, existing GTIDs and `mariadb-dump` | Compatible MariaDB with the `mariadb` CLI and no application tables, routines or events |
| Access to enumerate and dump the selected databases, obtain snapshot coordinates and subscribe to the binlog | Access to inspect the whole instance, import objects, execute `BINLOG` and update `_locsync` |
| Read access to the source directory | Write access and permission to set file owners and modes |

Run this query on the sender. Expect a nonzero server ID, binary logging enabled, `ROW`, `FULL` and a GTID position. Choose a unique replication client ID for `sync.server_id`.

```sql
SELECT @@server_id, @@log_bin, @@binlog_format,
       @@binlog_row_image, @@gtid_binlog_pos;
```

### 2. Build and configure both nodes

```sh
git clone https://github.com/lowphpcom/locsync.git
cd locsync
go build -trimpath -o locsync .
```

For the first installation, run the following as root from the repository directory on each host. Set `role=receiver` on the receiving host. Repeating the install step replaces the installed configuration.

```sh
role=sender
install -d -m 0700 /opt/locsync
install -m 0755 locsync /opt/locsync/locsync
install -m 0600 "$role/config.json" /opt/locsync/config.json
cd /opt/locsync
```

Edit the installed `config.json`. All runtime settings come from JSON. Paths for `node_dir` and `peer_cert` are relative to the configuration file.

The default configuration is designed for WNMP and connects to MariaDB through a local Unix socket. If MariaDB uses socket authentication for the configured account and accepts the system user running LocSync, you can omit the database password in LocSync.

| Setting | What to set |
| --- | --- |
| [Sender](sender/config.json) | Set `target_host` and `target_port` to the reachable receiver address. `source_port: 0` lets the OS select a port. |
| [Receiver](receiver/config.json) | Set `listen_host` and `listen_port` for the intended interface. Allow incoming connections only from the sender. |
| Both | Set `sync.socket`, `sync.user`, `sync.password` and the absolute `sync.tool` path. Use `mariadb-dump` on the sender and `mariadb` on the receiver. |
| Files | Create each host's `files.root` directory. Remove the entire `files` object on both nodes for database-only replication. |

Both templates use loopback and port `19443`. Change the addresses for two hosts. Disable the receiver's event scheduler to avoid running imported jobs twice. Only trust a sender authorized to import SQL and write files on the receiver.

### 3. Pair the nodes

Run once on **each** machine in `/opt/locsync` with a new `node_dir`.

```sh
./locsync init config.json
```

Exchange the public certificates over a trusted channel and verify their fingerprints. Keep `node/node.key` private on its original host.

| Copy from | Save as |
| --- | --- |
| Sender's `node/node.crt` | Receiver's `sender.crt` |
| Receiver's `node/node.crt` | Sender's `receiver.crt` |

#### Automatic TLS renewal

**Upgrading an existing pair** — Replace the binary on both nodes. Keep `config.json`, the entire `node_dir` and the peer certificate. Skip `init`. Restart the receiver first, then the sender. Existing configurations without a top-level `tls` object use these defaults automatically.

```json
{
  "tls": {
    "validity_days": 90,
    "renew_before_days": 30
  }
}
```

Each process generates a fresh Ed25519 TLS key and certificate in memory at startup. It checks hourly and before presenting a certificate. With the defaults, rotation starts when 30 days or less remain on a 90-day certificate. New handshakes use the new key pair. Existing connections stay open. Choose a validity of 2–365 days and a renewal window of at least one day and shorter than the validity period. Keep both clocks synchronized.

The original `node.crt` and exchanged certificates pin the long-term identity keys. Their printed dates do not determine when the current TLS certificates expire. LocSync verifies each presented certificate's validity, role and signature against the pinned key. An expired TLS certificate cannot authenticate.

On each systemd host, check the latest issuance and renewal messages. The `expires` timestamp is in UTC. If renewal fails, LocSync retries and can continue using the previous certificate only while it remains valid.

```sh
journalctl -u locsync -o cat --no-pager | grep -E 'TLS (sender|receiver) certificate issued|TLS renewal failed' | tail -n 5
```

Renewal preserves the stream ID and GTID position. It does not replace the identity key in `node.key` or revoke a compromised identity. If that key leaks, stop the affected connection, replace the pairing via a trusted channel and plan for a new stream if the sender identity changes.

### 4. Start and verify

Start the receiver first, then the sender. Run the same command on both hosts.

```sh
./locsync run config.json
```

Look for `initial import complete` on the receiver, `replicated` on the sender after a transaction commits, and `files: committed` on both hosts after a file batch.

Check the receiver's committed source position below and compare it with `SELECT @@gtid_binlog_pos;` on the sender. A busy source may advance between checks.

```sql
SELECT gtid FROM _locsync.progress WHERE id = 1;
```

## Monitoring and upgrades

```sh
cd /opt/locsync
./locsync status config.json
# On the sender after pausing writes on both nodes and waiting for catch-up
./locsync verify config.json
```

- `status` prints JSON. `SourceGTID`, `ReadGTID` and `AppliedGTID` identify the source head, captured position and last applied position. The receiver learns the head from heartbeats. `Pending` and `QueueBytes` measure unacknowledged work on the sender. `ObservedCaughtUp` describes the last observed database progress only.
- Inspect `Files`, `FileCommit`, `Backup` and `LastBackup`. `Heartbeat`, `Updated` and `FileCommit` use Unix seconds. The command exits nonzero on disconnect, stale state, `Blocked`, `CaptureError`, `LocalDrift` or file and backup failures. Use that result in monitoring and inspect `journalctl -u locsync -n 50`.
- `verify` compares GTIDs, selected table definitions, `CHECKSUM TABLE ... EXTENDED` results and the managed files against confirmed inventories. Grant appropriate access and plan for full table and file reads. Check accounts, external dependencies and other database objects separately. See the [handover guide](HANDOVER.md) for switching.
- **When upgrading from v0.1.0**, preserve the configurations, pairing, node directories and database progress. Both wire protocols changed. Stop the sender first, then the receiver. Replace both binaries and start in reverse order. Complete and verify replication in the current direction first. Existing manual switches retain their generation and use the manual workflow.
- Keep the node directory separate from the synchronized tree. Store configuration and pairing certificates outside it. Initial file publication waits for database initialization and position acknowledgement.

## Database scope and recovery

The [default sender configuration](sender/config.json) sets `sync.include` to `{}`. LocSync takes a full snapshot of all application databases on the first run and then streams incremental changes. No additional configuration file is needed.

To limit replication, edit `sync.include` before the first run. An empty array selects an entire named database. This example copies two tables from `shop` and all of `catalog`.

```json
{
  "include": {
    "shop": ["orders", "order_items"],
    "catalog": []
  }
}
```

- LocSync skips `mysql`, `information_schema`, `performance_schema`, `sys`, `_locsync` and Mroonga index tables. Provision accounts and grants separately. Rebuild derived indexes through your application.
- Use InnoDB application tables. Unsupported storage engines stop the dump. Whole-database dumps include views, triggers, routines and events. If any table list is nonempty, the entire dump skips routines and events. Include dependent tables and check plugins and definer accounts.
- The sender uses `--single-transaction` and `--master-data=2` and reads the GTID from the dump. Avoid DDL during the snapshot. A short global read lock is possible. The receiver checks gzip and SHA-256 before importing. Interrupted transfers resume by byte offset.
- The receiver replays row events and updates `_locsync.progress` in the same transaction. Write application changes only on the sender. Retain the source binlog throughout the dump, transfer, import and any outage.
- Handle DDL as described below. Unknown events, purged logs and incompatible positions pause replication. Size `max_allowed_packet` for Base64 expansion during MariaDB replay.
- If an import fails after SQL execution starts, an empty GTID blocks a blind retry. Inspect the partial import and prepare a fresh empty target. Do not clear the progress table to bypass this check.
- The stream identity includes the original sender pairing certificate, socket path and database selection. Plan reinitialization before changing them. Protect the node directory, which also holds temporary snapshots and state.

### Disconnects and catch-up

After the initial position is established, the sender continues capture into `node_dir/outbox.db` across disconnects and resumes from durable progress on restart. The receiver acknowledges only consecutive committed transactions. `sync.queue_mb` defaults to 2048 and limits queued payload bytes. File allocation adds overhead and may remain after draining. Capture pauses and retries from its checkpoint if the queue fills or free space runs low. Monitor `OldestBinlog` and retain enough source logs for outages.

`sync.window_transactions` and `sync.window_mb` default to 64 and 8. Larger individual transactions up to `max_transaction_mb` travel alone in chunks. `sync.io_timeout_seconds` defaults to 300 and governs local database I/O, cumulative acknowledgement waits and file batch processing waits. The receiver commits each transaction independently. Reconnects resume at the committed position. LocSync probes cached snapshots for resumability before reuse. When required logs or progress are missing, preserve both copies and rebuild from the agreed authoritative copy using new node directories and an empty target.

### Schema changes

On DDL, the receiver pauses before acknowledging that GTID and logs the database, GTID and digest. Later events can still queue. Check the original change, subscription scope and dependencies. An administrator can add the reviewed local SQL for that GTID under the receiver's `sync.ddl` and restart the receiver. Merge this example into `sync`.

```json
{
  "ddl": {
    "0-141-11": {
      "database": "site",
      "sql": "create table later(id int primary key) engine=InnoDB"
    }
  }
}
```

LocSync only executes locally approved `CREATE TABLE` and `ALTER TABLE` statements matching the database and exact original statement digest. The DDL marker carries the digest. For other operations, manual migrations or interrupted DDL, independently verify the target schema and data first. Once the change has been applied or confirmed irrelevant to the subscription, replace `sql` with `applied_sha256` containing the logged digest and restart the receiver. This acknowledges the event. Never use it to skip an incomplete migration. After catch-up pause writes, run `verify` and remove used entries.

## Directory sync

The first inventory is sent in chunks and includes empty directories. After that, LocSync groups inotify events, scans affected paths or subtrees and sends inventory differences. The receiver requests missing or changed files. Each file is verified with SHA-256 and replaced atomically. The directory tree can briefly contain files from different batches.

Example **sender** configuration fragment. The shipped exclusions are empty.

```json
{
  "files": {
    "root": "/home/wwwroot",
    "debounce_ms": 700,
    "rescan_seconds": 1800,
    "delete_managed": false,
    "exclude_files": ["*.log", "default/**/temp-?.txt", "regex:(?i)(^|/)backup-[0-9]+\\.sql$"],
    "exclude_dirs": [".git", "*/runtime", "regex:^default/(cache|tmp)$"]
  }
}
```

- Globs are case-sensitive. `*.log` matches a basename at any depth. Patterns containing `/` start at the configured root. Use `*`, `?` and character classes within a component, and `**` as a whole component for zero or more directories.
- Prefix Go regular expressions with `regex:`. They search the entire root-relative path for a match. Anchor with `^` and `$` for exact paths. Use `(?i)` to ignore case and escape backslashes in JSON. Invalid rules stop startup.
- Excluding a directory skips its subtree and preserves previously copied files. Restart the sender after editing its rules. Removing an exclusion can cause matching receiver files to be replaced.
- **Deletes are off by default.** Enable `delete_managed` on both nodes to remove previously tracked files that disappeared from the source and still match the last inventory in content, permissions and ownership. Only empty directories are removed. Receiver-only paths stay local.
- A recognized rename cleans up the unchanged old path after the new path is available, even with deletes off. Detection uses device, inode and birth time. Where identity is ambiguous, including hard links or missing birth times, ordinary deletion rules apply.
- Use existing user and group names on both hosts. Ordinary permission bits and modification times are applied to transferred files. Symlinks and special files stop the scan. ACLs, extended attributes and hard-link relationships are not replicated. Keep `node_dir` outside the tree and deny web access to the reserved `.locsync-partial` directory.

### Deletion guards and conflicts

- Both nodes persist confirmed inventories and handover information in `node_dir/inventory.json`. Switching checks the common inventory and suppresses unchanged retained files on the new sender. A file/directory conflict permits unrelated files to publish but blocks acknowledgement until resolved.
- A changed root identity pauses file sync. Inspect the disk and mount first. For an intentional change, set `files.approve_root` on the affected host to the logged identifier and restart.
- The receiver pauses a deletion batch if its new inventory is empty, the count exceeds `files.max_delete_count` (default 1000), or the old inventory had at least 10 entries and the removal rate exceeds `files.max_delete_percent` (default 50). After reviewing the affected paths, set `files.approve_deletions` on the receiver to the logged value and restart. It is tied to the generation and inventories. Remove temporary approval fields after use.
- Keep state with the correct replica. Full reconciliation runs on startup, on the periodic check, after a lost watch and after queue overflow.

## Running as a service

Stop any foreground copies first. From the repository directory, install the [systemd unit](deploy/locsync.service) on each host. Set `role=receiver` on the receiver. For database-only mode omit the two commands that install the drop-in directory and file. Adjust the bind paths in the [sender](deploy/sender-files.conf) and [receiver](deploy/receiver-files.conf) drop-ins if you change the default root.

```sh
role=sender
install -m 0644 deploy/locsync.service /etc/systemd/system/locsync.service
install -d /etc/systemd/system/locsync.service.d
install -m 0644 "deploy/$role-files.conf" /etc/systemd/system/locsync.service.d/files.conf
systemctl daemon-reload
systemctl enable --now locsync
journalctl -u locsync -f
```

The top-level `service` defaults to `locsync.service`. Quick switching manages it with `/usr/bin/systemctl`. Use absolute paths to the binary and JSON in the service command. Follow the [handover guide](HANDOVER.md) to prepare directory mounts on both hosts before enabling role changes.

Keep `max_connections` at least 2 for file sync or live verification. If using fixed ports, give `files.source_port` a different value from the database source port. Align `max_snapshot_mb`, `max_transaction_mb` and `snapshot_timeout_seconds` with the workload on both hosts. In status output, `SecondsSinceAck` counts seconds since the last database acknowledgement. A value of -1 means none has arrived yet. Upgrade both nodes together.

## License

[MIT](LICENSE) © 2026 lowphpcom
