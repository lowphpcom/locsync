# LocSync · 更新记录 / Changelog

## v0.3.1

### 中文

- 两端可独立指定 `backup.dir`，默认 `/home/locsync-backup`。反向同步使用 `reverse/` 子目录，`status` 显示当前 `BackupDir`。新增 systemd 备份挂载配置。
- 接收端支持 Mroonga 时，首次快照、行增量和校验均包含订阅的 Mroonga 表。仅在不支持时跳过。非事务写入中断且进度未确认时暂停回放。
- **两端需一起升级。** 数据库通道升级为 `locsync/db/3`。保留证书、节点状态和数据库进度，迁移旧归档并补齐此前跳过的 Mroonga 表。详见[中文说明](README.zh-CN.md)和[接管手册](HANDOVER.zh-CN.md)。

### English

- Set `backup.dir` independently on each host. The default is `/home/locsync-backup`. Reverse transfers use the `reverse/` subdirectory. Check `BackupDir` in `status` and install the new systemd backup drop-in.
- Snapshots, row replication and verification include subscribed Mroonga tables whenever the receiver supports the engine. Replay pauses on an interrupted nontransactional write with an unconfirmed position.
- **Upgrade both nodes together.** The database channel now uses `locsync/db/3`. Preserve certificates, node state and database progress. Migrate existing archives and seed previously skipped Mroonga tables. See the [README](README.md) and [handover guide](HANDOVER.md).

## v0.3.0

### 中文

**全库备份支持自动推送到异地。** 只在当前主控端执行导出。被控端仅保存 `.sql.gz`，不会自动导入。接管与回切后，推送随当前角色换向。

- 两端在 `config.json` 中启用 `backup.enabled` 和 `backup.push_remote`。示例每 6 小时备份，本机保留 3 天，异地保留 7 天。支持每日定时和两端独立容量限制。
- 沿用现有端口和双向认证 TLS，支持断点续传、失败重试、重启补传、SHA-256 与 gzip 校验。`status` 可查看最近确认的文件名、待推送数量和清理时仍未确认的文件。
- 定时备份包含整个实例和权限表，独立于 `sync.include`。对端离线期间本地留存限制仍然生效。

**升级**　从 v0.2.0 升级时保留配置、证书、节点目录及数据库进度。先升级被控端，再升级主控端。两端核对 `./locsync version` 后按需启用。旧配置不会自动推送全库备份。

[中文配置与验证](README.zh-CN.md#定时全库备份与异地推送) · [接管与回切](HANDOVER.zh-CN.md)

### English

**Automatic off-site delivery for full MariaDB backups.** Only the active sender runs dumps. The receiver stores `.sql.gz` files without importing them. Delivery follows the current roles across failover and failback.

- Enable `backup.enabled` and `backup.push_remote` in both `config.json` files. The example takes a dump every 6 hours and keeps 3 days locally and 7 days off-site. Daily schedules and separate storage limits are supported.
- Transfers use mutual TLS on the existing port, resume by byte offset, retry across restarts and verify SHA-256 and gzip integrity. `status` reports the last acknowledged file, pending count and last file removed without confirmation.
- Scheduled backups include the whole instance and privilege tables regardless of `sync.include`. Local retention remains in effect during outages.

**Upgrade**　Keep configuration, certificates, node directories and database progress when upgrading from v0.2.0. Update the receiver first, then the sender. Check `./locsync version` on both before opting in. Existing configurations leave off-site delivery disabled.

[Setup and verification](README.md#scheduled-full-backups-and-off-site-delivery) · [Failover and failback](HANDOVER.md)

## v0.2.0

### 中文

**两端需一起升级。** 数据库与文件协议已更新。保留原有配置、证书、节点目录及数据库进度。先停发送端再停接收端，替换两端程序后先启接收端。首次换向前先在原方向完成同步和核验。

- systemd 部署配置 `reverse` 后，计划切换依次执行 `follow`、`takeover`。支持取消未完成的交接、应急接管和恢复追平。业务隔离与流量切换仍由运维人员控制。
- 新增 `status` 和 `verify`。核对 GTID、表结构、表校验值及受管文件，检测备用机本地写入迹象。
- 数据库增量进入本地持久化队列。分块发送、按序提交、累计确认。DDL 支持本机审核后处理。
- inotify 按路径收集变化，分块核对清单。跨方向保留文件记录，增加根目录替换、异常删除和路径冲突保护。
- 可选的本机全库备份支持按小时或每天定时执行，按天数和容量保留。新增磁盘余量检查。

[中文部署与升级](README.zh-CN.md) · [接管与回切](HANDOVER.zh-CN.md)

### English

**Upgrade both nodes together.** Both wire protocols changed. Preserve configuration, certificates, node directories and progress. Stop the sender first, replace both binaries and start the receiver first. Verify the original direction before switching.

- Configure `reverse` once for systemd. Planned switches use `follow` and `takeover`. Added cancellation before promotion, emergency takeover and rejoin. Operators control fencing and traffic.
- Added `status` and `verify` for GTIDs, table definitions, checksums and managed files, with detection of signs of local standby writes.
- Durable sender queue, chunked transactions, ordered commits, cumulative acknowledgements and locally reviewed DDL handling.
- Path-based inotify updates, paged inventories and retained file history across handovers. Added root replacement, bulk deletion and path conflict checks.
- Optional full local database backups support interval or daily schedules, retention by age and size, and disk reserve checks.

[Setup and upgrades](README.md) · [Failover and failback](HANDOVER.md)

## v0.1.0

### 中文

首个带版本号的发布。LocSync 为 WNMP 网站提供 MariaDB GTID 同步和 Linux 目录同步。首次全量推送，之后通过本地 binlog 和 inotify 跟踪变化。两端通过双向认证的 TLS 连接通信。

- **接管与回切**　A 故障时可由 B 接管。A 恢复后从 B 接收增量，追平并核验后可切回 A。每次仅一个节点接受业务写入。
- **交接检查**　两端通过 `generation` 标记切换轮次。上一轮 GTID 不一致时停止交接，保留现场供人工核对。新方向首次核对文件时保留目标端独有的路径。
- **升级**　同时升级两端，执行 `./locsync version` 核对版本。旧配置默认使用第 0 轮。保留节点目录、证书和数据库进度，先在原方向完成同步。切换时隔离旧主，在新主接受写入前执行一次 `./locsync promote config.json`。

[中文部署指南](https://github.com/lowphpcom/locsync/blob/v0.1.0/README.zh-CN.md) · [接管与回切步骤](https://github.com/lowphpcom/locsync/blob/v0.1.0/HANDOVER.zh-CN.md)

### English

This first versioned release pairs MariaDB GTID replication with Linux directory sync for WNMP sites. After the initial full copy, LocSync tracks changes through the local binlog and inotify. Both nodes authenticate over mutual TLS.

- **Failover and failback** — B can take over when A fails. Once A recovers, it receives changes from B. Verify catch-up before returning traffic to A. Keep one application writer at a time.
- **Handover checks** — Both nodes track each switch using `generation`. A GTID mismatch stops the handover for manual review. The first file comparison in each direction preserves destination-only paths.
- **Upgrade** — Upgrade both hosts and check `./locsync version`. Existing configurations default to generation 0. Preserve node directories, certificates and database progress. Complete replication in the original direction first. When switching, fence the former primary and run `./locsync promote config.json` once on the new primary before accepting writes.

[Setup guide](https://github.com/lowphpcom/locsync/blob/v0.1.0/README.md) · [Handover instructions](https://github.com/lowphpcom/locsync/blob/v0.1.0/HANDOVER.md)
