# LocSync failover and failback

[简体中文](HANDOVER.zh-CN.md) · [Back to README](README.md)

A is the original primary and B is the remote standby. Reverse replication **swaps the roles and starts a new one-way stream**. Operators control the handover. LocSync does not elect a primary, fence a failed host, enable application writes or change DNS.

## Quick switch (v0.3.1, systemd)

After setup, run **one command per host** from `/opt/locsync`. Pause application writes on the old primary and let replication catch up, including files. Then work from left to right.

| Goal | First, make the old primary receive | Then promote the new primary |
| --- | --- | --- |
| Move to B | On A run `./locsync follow config.json` | On B run `./locsync takeover config.json` |
| Return to A | On B run `./locsync follow config.json` | On A run `./locsync takeover config.json` |

With writes paused, `follow` compares GTIDs, subscribed table definitions and checksums, and confirmed file inventories against local files. The standby saves the handover record and the former primary starts listening. `takeover` rechecks that record and the local log position, starts reverse replication and verifies both nodes again. Both commands manage the local service and generation. Preserve the original JSON, certificates, entire node directory and `_locsync.progress`.

**Wait for the second command to succeed and print `verified` before allowing writes on the new primary.** Test the application before routing traffic. Keep writers on the former primary disabled, including scheduled jobs, background workers and maintenance sessions. LocSync leaves application fencing, database global settings and DNS under operator control. Schedule a maintenance window for full scans of managed tables and files.

### Off-site backups during a switch

Configure [scheduled full backups and off-site delivery](README.md#scheduled-full-backups-and-off-site-delivery) at the top level of both `config.json` files. Enable both `backup.enabled` and `backup.push_remote`. Keep these settings outside `reverse`. Allow at least 3 for `max_connections` in both receiver profiles.

- A sends its backups to B while A is primary. After promotion B follows its own local schedule. Once A reconnects and acknowledges the database position, B sends any pending archives still retained locally. Failback restores A → B.
- Each host keeps its own `backup.dir` and [systemd backup mount](deploy/backup.conf). A → B uses that directory directly (default `/home/locsync-backup`). B → A uses its `reverse/` subdirectory on both nodes. Check `BackupDir` after switching. Received archives stay separate from local exports. Each directory is cleaned at the next successful save to that directory.
- Check the receiver's `Mroonga` status before switching. If it was unsupported, rebuild required indexes and verify search before serving traffic. Run index writers only on the active primary.
- `verified` covers the database and managed files. Handover commands do not wait for backup transfers. To confirm the latest delivery before a planned switch, run `./locsync status config.json` and check for `PendingBackups` at 0 with the expected `LastRemoteBackup` filename on both hosts.

### When A is offline

1. Fence A so that it cannot resume writes. Run `./locsync status config.json` on B and review the last acknowledged GTID, file batch and possible loss of recent commits. A disconnected node returns a nonzero status.
2. After fencing A and accepting possible asynchronous data loss, run `./locsync emergency-takeover config.json` on B. It checks the locally recorded progress, binlog and files. Success confirms startup of the emergency sender. A cannot be checked while offline. Only then allow B to accept writes.
3. When A returns, keep its writers disabled and run `./locsync rejoin config.json` there. Wait for B → A to catch up. Unreplicated commits on A block the handover. Pause writes on B before following the second row of the table to switch back.

### Recovering a stalled handover

- If verification fails, `follow` attempts to restart the prior direction. Inspect `./locsync status config.json` and `journalctl -u locsync -n 50`. Resolve backlog, schema changes and file conflicts first.
- To cancel after `follow` succeeds but before the standby takes over, run `./locsync cancel-follow config.json` on the former primary. The peer must still receive in the previous generation and both datasets and inventories must match. If the new primary has accepted writes, maintain one writer and never force an old generation.
- A timeout during `takeover` or `rejoin` may occur after the role changes. Keep writes paused and check both nodes. Fix the error and repeat the same operation. Repeating the same role reuses the generation and checkpoint.
- For `handover stopped`, `LocalDrift`, diverging positions or missing logs, preserve both copies and reconcile differences offline. Never edit positions or discard state. If resumption is impossible, agree on the authoritative copy, merge any required changes offline and initialize a fresh empty instance.

### One-time setup

1. Use the same LocSync release and the supplied systemd unit on both hosts. Install `mariadb` and `mariadb-dump`, use distinct MariaDB server IDs, enable binary logging with `ROW` and `FULL` and confirm nonempty GTIDs. Prepare the application, grants, certificates and index rebuild procedure on both hosts. Keep the original role, `"generation": 0` and pairing on each host. Add a top-level `reverse` field to each `config.json`. Replace A's example address, ports, tool paths and replication client ID as needed. Allow B to reach A.

Add on A

```json
"reverse": {
  "listen_host": "10.0.0.1", "listen_port": 19443,
  "max_connections": 32, "tool": "/usr/local/mariadb/bin/mariadb"
}
```

Add on B

```json
"reverse": {
  "target_host": "10.0.0.1", "target_port": 19443,
  "source_port": 0, "file_source_port": 0,
  "tool": "/usr/local/mariadb/bin/mariadb-dump",
  "server_id": 10087, "retry_seconds": 5, "include": {},
  "exclude_files": [], "exclude_dirs": []
}
```

2. Match B's `reverse.include`, file exclusions and deletion policy to A's scope. Each node uses its own `files.delete_managed`. For directory sync, install [receiver-files.conf](deploy/receiver-files.conf) as `files.conf` on both hosts, adjust the path and run `systemctl daemon-reload`. This grants the sender process write access to the directory as well.
3. Run `systemctl restart locsync` on each host and verify initial catch-up. Preserve the node directory. Use only the commands in the table for subsequent switches. They handle promotion internally. If you have already switched manually to a nonzero generation, continue with the manual workflow below and preserve the state.

## Manual mode without reverse

For foreground runs and existing manually switched nodes, pause application writes and wait for catch-up. Stop the old sender while the receiver stays online. Run `./locsync seal config.json` on the old sender with its current configuration. Stop the receiver after verification succeeds. Planned manual switches also require this handover record.

Increment `generation` on both hosts. Use the new [sender](sender/config.json) and [receiver](receiver/config.json) templates to adjust networking, tools and systemd mounts. Preserve each node's identity, socket, directories and replication scope. Run `./locsync promote config.json` once on the new primary. Start the new receiver, then the sender. When caught up, run `./locsync verify config.json` on the sender and confirm success before allowing writes. Repeat the sequence for failback, incrementing by one each time. The emergency commands require quick switching to be configured in advance.
