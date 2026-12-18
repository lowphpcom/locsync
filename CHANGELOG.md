# LocSync · 更新记录 / Changelog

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
