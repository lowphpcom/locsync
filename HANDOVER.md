# LocSync failover and failback

[简体中文](HANDOVER.zh-CN.md) · [Back to README](README.md)

A is the original primary and B is the remote standby. Reverse replication **swaps the roles and starts a new one-way stream**. Operators control the handover. LocSync does not elect a primary, fence a failed host, enable application writes or change DNS.

| Top-level `generation` | A | B | Run `promote` once on |
| --- | --- | --- | --- |
| 0 (default) | sender | receiver | Neither. Pair the nodes and complete the initial copy. |
| 1 | receiver | sender | B before accepting writes |
| 2 | sender | receiver | A before resuming writes |

Increment the generation by one on both hosts for each switch. Reuse it on restarts. Never reset it to zero. LocSync holds an exclusive lock on `node_dir/direction.db` and stores the local role, generation and handover checkpoint there. Preserve the entire node directory, peer certificate and `_locsync.progress`. Do not repeat `init`.

## Prepare both hosts

- Upgrade both nodes to the same version and complete generation 0. Existing configurations default to zero. Use distinct MariaDB server IDs. Both databases need a nonempty GTID position, binary logging, `ROW` and `FULL`. Install both `mariadb` and `mariadb-dump` on each host. Retain binlogs for the anticipated outage and catch-up period.
- **Prevent local application writes on the standby before promotion.** Prepare the application, certificates, grants, scheduled jobs and external dependencies. Keep writers disabled. If you filter tables, confirm that the standby has all the data needed to serve traffic. Rebuild derived Mroonga indexes through the application.
- Start from the [sender](sender/config.json) or [receiver](receiver/config.json) template for the new role. Preserve each machine's own `node_dir`, `peer_cert`, socket, credentials and directory paths. Never swap private keys. Prepare and review the next JSON configuration on each host in advance.

## Promote B and catch up A when it returns

1. **Stop writes on A and fence the old primary.** For a planned switch, leave LocSync running until `SELECT @@gtid_binlog_pos;` on A matches `SELECT gtid FROM _locsync.progress WHERE id=1;` on B. Verify the last file batch and critical files. Then stop both LocSync services. During an outage, prevent A from restarting writers or its old service on recovery. Review B's last successful position and possible data loss. Asynchronous commits may still be in transit.
2. **Change configurations.** On B use the sender template with `"generation": 1`, `"role": "sender"`, A's destination address and port, the dump tool and a unique replication client ID. Preserve the original sender's `sync.include` including array order, and its file exclusions. On A use the receiver template with `"generation": 1`, `"role": "receiver"`, a reachable listening address and port and the `mariadb` client path. With the original pairing filenames, A still trusts `receiver.crt` and B still trusts `sender.crt`. If A is offline, configure it when it returns while keeping it fenced.
3. **Before B accepts any new writes**, stop its LocSync service and run the following command once on B using the new configuration.

```sh
cd /opt/locsync
./locsync promote config.json
```

The command records the last position applied from A and the starting point in B's own binlog. Look for `prepared generation 1` and retain both values. The command exits after recording the checkpoint. If B has already accepted writes, stop and reconcile data first. Recording the starting point late would skip those changes.

4. **Start the new direction.** For systemd deployments, replace each host's `files.conf` with the appropriate [sender](deploy/sender-files.conf) or [receiver](deploy/receiver-files.conf) drop-in. Verify read access on the sender and write access on the receiver. Run `systemctl daemon-reload` and `systemctl start locsync`, or use `./locsync run config.json` in the foreground. Start A first if it is available. If A is offline, B retries. Verify the application and data on B before directing writes and traffic there. Keep A fenced while cached DNS records may still direct clients to it.
5. **Verify catch-up.** B connects to A. The first handover checks the previous stream identity and A's current GTID. Once accepted, replication starts at B's saved position from step 3 without importing a full dump over A. Look for `accepted generation 1` on A. Compare B's `@@gtid_binlog_pos` with A's `_locsync.progress.gtid`. File reconciliation starts after the database handover handshake. Each generation uses a separate inventory. The first inventory preserves destination-only paths. Check `files: committed` on both hosts and verify critical file contents.

## Return traffic to A

Pause application writes on B, allow B → A to catch up and verify files. Stop both LocSync services. Restore the original roles, network settings and systemd mounts with **generation 2 on both hosts**. Run `./locsync promote config.json` once on A. Start B as receiver, then A as sender. Verify positions and files in the A → B direction before returning traffic to A. Keep application writes disabled on B.

## If handover stops

If you see `handover stopped`, keep a single writer and preserve the data, logs and backups on both hosts. Divergent GTIDs, extra commits on the old primary, purged binlogs, changed filters or a late promotion checkpoint require manual review. Matching GTIDs cannot detect writes made outside the binlog. Do not edit positions, discard state or enable dual writes. If safe continuation is impossible, reconcile required changes offline and initialize a fresh empty instance from the agreed authoritative copy.
