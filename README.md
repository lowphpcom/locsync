# LocSync

English · [简体中文](README.zh-CN.md) · [MIT License](LICENSE)

**[v0.1.0](https://github.com/lowphpcom/locsync/releases/tag/v0.1.0)** adds manual failover and failback. Run `./locsync version` on both hosts before switching. [Release notes](CHANGELOG.md) · [Handover guide](HANDOVER.md)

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
| Database changes | With standard asynchronous replication, application commits do not wait for a remote LocSync acknowledgement. MariaDB still writes and serves the binlog. LocSync waits for each transaction's acknowledgement, so network round trips and receiver write speed affect catch-up. |
| File changes | A persistent inotify watch triggers inventory scans after events are batched. Only requested files are transferred. Periodic rescans still run when idle, every 30 minutes in the templates. Cost depends on file count, change rate and file sizes. |

Compare peak commit latency, CPU, disk I/O and bandwidth before and after deployment. Track both GTID positions and the last completed file batch. An accidental database deletion also reaches the replica. Retain independent historical backups for point-in-time recovery.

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
- **DDL is not automatically replayed.** DDL, unsupported events and incompatible positions can pause replication, including events outside a table filter. Inspect receiver logs for conflicts and size `max_allowed_packet` for Base64 expansion.
- If an import fails after SQL execution starts, an empty GTID blocks a blind retry. Inspect the partial import and prepare a fresh empty target. Do not clear the progress table to bypass this check.
- The stream identity includes the original sender pairing certificate, socket path and database selection. Plan reinitialization before changing them. Protect the node directory, which also holds temporary snapshots and state.

## Directory sync

The sender watches one tree and sends a complete inventory, including empty directories. The receiver requests missing or changed files. LocSync queues changes during transfer and rescans periodically or after inotify overflow. Each file is verified with SHA-256 and replaced atomically. The directory tree can briefly contain files from different batches.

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

Keep `max_connections` at least 2 for both streams. If using fixed ports, give `files.source_port` a different value from the database source port. Align `max_snapshot_mb`, `max_transaction_mb` and `snapshot_timeout_seconds` with the workload on both hosts. Upgrade both nodes together.

## License

[MIT](LICENSE) © 2026 lowphpcom
