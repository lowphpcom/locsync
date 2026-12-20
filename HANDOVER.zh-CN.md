# LocSync 接管与回切手册

[English](HANDOVER.md) · [返回中文首页](README.zh-CN.md)

以下示例中，A 是原主服务器，B 是异地备用服务器。反向同步指**交换两台机器的职责后，从新主控端单向推送**。切换由运维人员发起。LocSync 不负责仲裁、隔离故障服务器、开放业务写入或自动更改 DNS。

## 快捷切换（v0.3.1，systemd）

一次配置后，**每台机器各执行一条命令**。下表命令在各自的 `/opt/locsync` 目录执行。先停旧主业务写入，保持同步运行直至数据库和文件追平，再按从左到右的顺序执行。

| 目标 | 第一步，旧主改为接收 | 第二步，新主接管 |
| --- | --- | --- |
| B 接管 | A 上执行 `./locsync follow config.json` | B 上执行 `./locsync takeover config.json` |
| 切回 A | B 上执行 `./locsync follow config.json` | A 上执行 `./locsync takeover config.json` |

`follow` 在停写后核对双方位点、订阅表结构和数据校验值、已确认的文件清单与本机文件。核对通过后，备用机保存交接记录，旧主以接收端身份监听。`takeover` 复查交接记录及本机位点，启动反向发送并再次核验两端。命令自动管理本机服务和轮次。保留原始 JSON、证书、整个节点目录和 `_locsync.progress`。

**等第二条命令返回成功并看到 `verified` 再开放新主业务写入，确认应用可用后切换流量。** 旧主继续停写，包括定时任务、后台消费者和运维连接。LocSync 不会关停网站、修改数据库全局变量或更改 DNS。大库核验需要扫描受管表和文件，请预留维护窗口。

### 切换时的异地备份

在两端的 `config.json` 顶层配置[定时全库备份与异地推送](README.zh-CN.md#定时全库备份与异地推送)，将 `backup.enabled` 和 `backup.push_remote` 都设为 `true`。无需在 `reverse` 中重复填写。两种方向的接收配置均应设置 `max_connections` 至少为 3。

- A 主控时由 A 备份并推送到 B。B 接管后按 B 的本机计划备份，A 重新连接并确认数据库位点后，B 向 A 补传仍在本机保留的待发备份。切回 A 后恢复 A → B。
- 各主机保留自己的 `backup.dir` 和 [systemd 备份挂载](deploy/backup.conf)。A → B 直接使用该目录，默认为 `/home/locsync-backup`。B → A 时两端使用各自的 `reverse/` 子目录。切换后核对 `BackupDir`。接收的归档与本机导出分开保存，各目录在下一次成功写入归档时执行清理。
- 切换前检查被控端的 `Mroonga` 状态。如果此前不支持该引擎，在开放业务前重建所需索引并验证检索功能。索引写入进程只在当前主机运行。
- `verified` 核对数据库与受管文件。若希望最近一份备份也送达，请在计划切换前执行 `./locsync status config.json`，核对 `PendingBackups` 为 0，且两端 `LastRemoteBackup` 都是预期的文件名。交接命令不会等待异地备份完成。

### A 突然离线

1. 隔离 A，防止它恢复后自行接收写入。检查 B 的 `./locsync status config.json`，评估最后确认的 GTID、文件批次及可能缺失的提交。失联时状态命令会返回非零。
2. 仅在确认隔离且接受异步复制可能丢失末尾提交后，在 B 执行 `./locsync emergency-takeover config.json`。命令核对本机已保存的接收位点、日志和文件。成功表示应急发送端已启动，无法核验离线的 A。此时才可让 B 接管业务。
3. A 恢复后保持业务停写，在 A 执行 `./locsync rejoin config.json`。等待 B → A 追平。若旧主有未送达的提交，交接会被拒绝。回切时暂停 B 写入，再按上表第二行执行。

### 切换遇到异常

- `follow` 核验失败时会尝试重新启动原方向。查看 `./locsync status config.json` 与 `journalctl -u locsync -n 50`。先处理积压、结构变更或文件冲突。
- `follow` 已成功、备用机还没有接管时，若要取消，在旧主执行 `./locsync cancel-follow config.json`。对端必须仍是上一轮的接收端，且双方数据和清单通过核验。若备用机已接受写入，请保持单一写入端，禁止强制退回旧轮次。
- `takeover` 或 `rejoin` 超时可能发生在本机角色已变更之后。保持停写，核对两端状态。解决报错后重试同一命令，同一角色沿用已有轮次和接管点。不要交替试用其他命令。
- 出现 `handover stopped`、`LocalDrift`、位点分叉或缺失日志时，保全双方数据及日志，离线核对差异。禁止修改位点或删除状态文件。无法续传时先确定权威副本，离线合并需要保留的变更，再向全新的空实例初始化。

### 一次性准备

1. 两端升级到相同版本，分别安装 `mariadb` 和 `mariadb-dump`。使用不同的 MariaDB 服务器 ID，均开启 binlog、`ROW` 和 `FULL`，并有非空 GTID。为接管预先准备好应用、授权、证书和索引重建流程。使用仓库的 systemd 服务和原始第 0 轮配置。两端各自的 `config.json` 保持初始角色、`"generation": 0` 和原配对信息。在顶层增加 `reverse`。示例中 A 的可达地址为 `10.0.0.1`，请按实际网络、端口、工具路径和复制客户端 ID 调整，允许 B 连接 A。

A 的新增字段

```json
"reverse": {
  "listen_host": "10.0.0.1", "listen_port": 19443,
  "max_connections": 32, "tool": "/usr/local/mariadb/bin/mariadb"
}
```

B 的新增字段

```json
"reverse": {
  "target_host": "10.0.0.1", "target_port": 19443,
  "source_port": 0, "file_source_port": 0,
  "tool": "/usr/local/mariadb/bin/mariadb-dump",
  "server_id": 10087, "retry_seconds": 5, "include": {},
  "exclude_files": [], "exclude_dirs": []
}
```

2. B 的 `reverse.include`、文件排除规则和删除策略须与 A 的同步范围一致。删除策略沿用各自的 `files.delete_managed`。启用目录同步时，两端都要能写同步目录。安装时两端都使用 [receiver-files.conf](deploy/receiver-files.conf) 作为 `files.conf`，按实际目录调整路径并执行 `systemctl daemon-reload`。这样发送端进程也会获得该目录的写权限。
3. 两端执行 `systemctl restart locsync`，完成首次同步并核实位点。保留 `node` 目录。后续只使用上表命令，无需另行执行 `promote`。若已采用手动模式切换到非零轮次，请继续使用下文手动流程，不要重置状态。

## 手动模式（未配置 reverse）

适用于前台运行或已按旧版手动切换到非零轮次的节点。停写业务并追平后，停止旧主 LocSync，保持接收端运行。在旧主用当前配置执行 `./locsync seal config.json`，确认核验成功后再停止接收端。手动模式的计划切换也需要交接记录。

两端均将 `generation` 加 1，按新角色的 [sender](sender/config.json) 和 [receiver](receiver/config.json) 模板调整网络、工具和 systemd 挂载，保留各自身份、套接字、目录和原同步范围。在新主执行一次 `./locsync promote config.json`。先启动新接收端，再启动发送端。追平后在新主执行 `./locsync verify config.json`，确认成功再开放写入。回切时重复上述步骤，每次只增加一轮。应急接管命令需要提前配置快捷切换。
