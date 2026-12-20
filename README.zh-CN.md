# LocSync

**v0.3.1** 支持两端独立设置[全库备份目录](#定时全库备份与异地推送)，默认使用 `/home/locsync-backup`。接收端支持时自动[同步 Mroonga 表](#mroonga)。[接管与回切](HANDOVER.zh-CN.md) · [更新记录](CHANGELOG.md)

[English](README.md) · 简体中文 · [MIT 许可证](LICENSE)

LocSync 是 **WNMP 生态的配套同步工具**。推荐与 WNMP 搭配使用，在服务器之间同步 MariaDB 数据库和网站文件。

[WNMP 官网（wnmp.org）](https://wnmp.org) · [WNMP GitHub 仓库](https://github.com/lowphpcom/wnmp)

LocSync 用一个 Go 程序在两台机器之间单向同步 MariaDB 数据库和 Linux 目录。主控端主动连接被控端，首次推送全量快照，之后持续推送增量变化。被控端只返回同步进度、文件请求和确认信息，只有当前主控端能推送数据。

```text
主控端                    TLS 1.3                    被控端
MariaDB   ── 全量快照 + GTID 行事件 ───────────────▶ MariaDB
文件目录  ── 目录清单 + 变化的文件 ─────────────────▶ 文件目录
全库备份  ── 定时推送 .sql.gz（可选）──────────────▶ 备份目录
                  共用一个 TCP 端口，独立连接
```

各连接均使用 TLS 双向证书认证，独立运行。同步过程不需要 SSH 权限，也无需将 MariaDB 端口开放到公网。

> **部署前请确认**　首次全量初始化时，被控端应使用空 MariaDB 实例。请先核对两端的同步目录，被控端同路径的文件可能被覆盖。数据库和文件各自同步，无法保证恢复到同一时刻。请保留独立备份。

## 异地容灾与性能

典型部署是 A 提供业务服务，B 在另一机房保持待命。LocSync 在 A 本机通过 Unix 套接字订阅 MariaDB 二进制日志，并监听网站目录。跨机只需让 B 的 LocSync 端口对 A 可达。需要 B 接管业务时，按[接管与回切手册](HANDOVER.zh-CN.md)切换方向，每个阶段只有一个写入端。

| 阶段 | 资源开销与观察重点 |
| --- | --- |
| 首次建副本 | 全量导出、压缩、校验和导入会占用 CPU、磁盘和带宽。建议在低峰期执行，预留快照和日志空间。 |
| 数据库增量 | 在常规异步配置下，应用提交事务无需等待 LocSync 远端确认。主库仍需写入和提供二进制日志。主控端将事务持久化到本地队列并分批推送，被控端按原顺序逐笔提交、累计确认。 |
| 文件增量 | Linux inotify 监听目录变化，LocSync 合并事件、核对文件清单，按需传输新增或修改的文件。 |

建议在业务高峰对比启用前后的提交延迟、CPU、磁盘读写和网络带宽，同时观察主库位点、被控端已提交位点及最近一轮文件完成时间。若误删数据库记录，删除也会同步到副本。需要恢复历史版本时，请使用独立的定期备份。

## 定时全库备份与异地推送

**A 每 6 小时备份一次，本机保留 3 天，B 保留 7 天。** 将下面的 `backup` 对象合并到**两端**的 `config.json` 顶层。先重启 B，再重启 A。模板默认关闭备份和异地推送。仅需本机备份时，在主控端启用 `enabled`，保持 `push_remote` 为 `false`。

```json
{
  "backup": {
    "enabled": true,
    "dir": "/home/locsync-backup",
    "interval_hours": 6,
    "keep_days": 3,
    "push_remote": true,
    "remote_keep_days": 7
  }
}
```

| 角色 | 行为 | 默认存放位置 |
| --- | --- | --- |
| 主控端 A | 执行全库导出，校验压缩文件后主动推送 | `/home/locsync-backup/` |
| 被控端 B | 校验并保存归档，**不会自动导入 MariaDB** | `/home/locsync-backup/` |

两端各自从本机 JSON 读取 `backup.dir`。可让 A 使用 `/data/sql`、B 使用 `/mnt/archive/locsync`。省略或留空时默认使用 `/home/locsync-backup`。目录须为本机独立的绝对路径，归服务用户所有，权限为 `0700`。禁止使用符号链接，禁止与 `node_dir` 或 `files.root` 重叠。使用 systemd 时请先按下文[配置备份目录挂载](#使用-systemd-运行)。

A → B 的归档直接保存在各自的 `backup.dir` 中。B [接管](HANDOVER.zh-CN.md)后，两端改用各自的 `backup.dir/reverse/`，回切后恢复原目录。这样收到的归档不会被当成本机导出回传。接收端的 `remote_keep_days` 从本机保存时间起算。快照、队列、身份和回执仍保存在 `node_dir` 中。

**备份范围**　`mariadb-dump --all-databases` 包含整个实例的业务库、系统权限表和 LocSync 进度。即使 `sync.include` 只订阅一张表，开启推送也会将全库备份交给对端。请确认对端有权保存全部数据。TLS 保护传输，磁盘上的 `.sql.gz` 是压缩明文。请保护目录权限，先在隔离实例验证恢复。非事务表在导出期间仍有写入时，无法保证一致性。

### 调度和留存

- 没有本机历史备份时，间隔模式立即执行首份备份。后续从上次成功完成起算。`interval_hours` 设为 `24` 可每隔一天备份。每天北京时间凌晨 3 点执行时，用 `"daily_at": "03:00+08:00"` 替换 `"interval_hours": 6`，两项只能选一项。首次启动已过当天时间时会立即补做。
- 首次快照与定时备份串行导出。导出失败后 5 分钟重试。`sync.snapshot_timeout_seconds` 控制导出超时和发送端等待归档确认的时长。两端的 `sync.max_snapshot_mb` 限制单个压缩文件大小。
- `backup.max_total_mb` 限制本机导出目录容量，`backup.remote_max_total_mb` 限制本机接收目录容量。默认值 `0` 表示仅按天保留。各目录在成功保存归档后清理，始终保留最近成功的一份。容量单位为 MiB。顶层 `min_free_mb` 默认 256，需为新文件预留足够空间。
- 推送失败按 `sync.retry_seconds` 重试，断线后按字节续传。首次开启和重启后，程序会补传本机仍保留且尚未获得该对端确认的归档。**本机保留策略在对端离线时仍然生效。** 请让保留时间和容量覆盖预计离线时长。清理未确认文件时会记录日志和 `LastUnconfirmedRemoval`。

### 确认异地备份已送达

完成首次数据库位点确认后，主控端通过同一端口的独立 TLS 连接推送归档，无需额外开放端口或配置 SSH。被控端核对 SHA-256 和 gzip 完整性，文件落盘后才确认。同名文件内容不一致时拒绝覆盖。

在两端执行 `./locsync status config.json`。`BackupDir` 是本机当前方向的实际归档目录。主控端的 `RemoteBackup` 为 `idle`、`PendingBackups` 为 `0`，且两端 `LastRemoteBackup` 显示相同的非空文件名时，表示这份备份已确认。`LastBackup` 仅表示本机导出成功。

### 升级到 v0.3.1 或更换目录

1. 先停发送端，再停接收端。保留各自的 JSON、证书、整个 `node_dir` 和数据库进度。程序不会自动移动旧归档。新目录为空时，间隔模式会立即执行首次备份。
2. 在每台机器上将原方向的归档复制到新目录。v0.2.0 和 v0.3.0 的原主机 A 使用 `node_dir/backups/`，原备机 B 使用 `node_dir/remote-backups/`。若曾换向，把 A 收到的归档和 B 本机导出的归档分别复制到各自新目录的 `reverse/`。已使用新目录布局时保留整个目录结构。使用 `cp -a` 保留修改时间、权限和未完成的接收文件。遇到同名冲突先核对内容。
3. 核对数量与 SHA-256，保留原件直至验证完成。更新各自的 `backup.dir` 和 systemd 挂载，执行 `systemctl daemon-reload`。检查 [Mroonga 升级步骤](#mroonga)。先启动接收端，再启动发送端。检查 `BackupDir`、下一次备份时间及两端的归档，已确认文件的回执仍保存在原节点目录中。

## 快速开始

### 1. 检查运行条件

从源码编译需要 Go 1.26 或更新版本。Windows 用户可双击[编译脚本](build-release.cmd)，生成 Linux 和 Windows 的 amd64 程序。下面的部署流程在 Linux 或 WSL 上使用 **Linux 版程序**。目录监控依赖 Linux inotify，数据库同步通过各自机器的 Unix 套接字连接本机 MariaDB。

| 主控端 | 被控端 |
| --- | --- |
| MariaDB 已开启二进制日志，有可用的 GTID 位点，并安装了 `mariadb-dump` | 安装兼容版本的 MariaDB 和 `mariadb` 客户端，实例内没有业务表、存储例程或事件 |
| 可列出并导出所选数据库、获取一致性快照位点、订阅二进制日志 | 可检查整个实例、创建和导入对象、执行 `BINLOG` 并更新 `_locsync` |
| 可读取源目录 | 可写入目标目录并设置文件属主和权限 |

在主控端数据库执行以下查询。确认服务器 ID 非零、日志已开启、格式为 `ROW`、行镜像为 `FULL`，且 GTID 位点不为空。为 `sync.server_id` 选择一个在复制拓扑内唯一的客户端 ID。

```sql
SELECT @@server_id, @@log_bin, @@binlog_format,
       @@binlog_row_image, @@gtid_binlog_pos;
```

### 2. 编译并配置两端

```sh
git clone https://github.com/lowphpcom/locsync.git
cd locsync
go build -trimpath -o locsync .
```

首次安装时，在两台机器上分别从仓库目录以 root 身份执行以下命令。被控端将第一行改成 `role=receiver`。重复执行安装命令会覆盖已部署的配置。

```sh
role=sender
install -d -m 0700 /opt/locsync
install -m 0755 locsync /opt/locsync/locsync
install -m 0600 "$role/config.json" /opt/locsync/config.json
cd /opt/locsync
```

编辑安装目录内的 `config.json`。所有运行参数都从 JSON 读取，`node_dir` 和 `peer_cert` 的相对路径以配置文件所在目录为准。

默认配置适配 WNMP 环境，通过本机 Unix 套接字连接 MariaDB。若 MariaDB 已为该账号启用套接字认证，且运行 LocSync 的系统用户有权登录，则无需在 LocSync 中配置数据库密码。

| 配置位置 | 设置方法 |
| --- | --- |
| [主控端](sender/config.json) | 将 `target_host` 和 `target_port` 设为可以访问的被控端地址和端口。`source_port: 0` 表示由系统分配源端口。 |
| [被控端](receiver/config.json) | 设置 `listen_host` 和 `listen_port`，仅允许主控端连接该监听端口。 |
| 两端 | 设置 `sync.socket`、`sync.user`、`sync.password` 和 `sync.tool` 的绝对路径。主控端使用 `mariadb-dump`，被控端使用 `mariadb`。 |
| 文件同步 | 分别创建 `files.root` 指定的本地目录。如果只同步数据库，请在两端移除整个 `files` 对象。 |

模板使用回环地址和端口 `19443`，跨机部署时请更换地址。关闭被控端的事件调度器，避免导入的定时任务重复执行。只与有权向被控端导入 SQL 和写入文件的主控端配对。

### 3. 交换证书

在**两台机器**的 `/opt/locsync` 目录各执行一次，使用尚未创建的 `node_dir`。

```sh
./locsync init config.json
```

通过可信渠道交换公钥证书并核对指纹。私钥 `node/node.key` 始终留在生成它的机器上。

| 复制来源 | 在对端保存为 |
| --- | --- |
| 主控端的 `node/node.crt` | 被控端的 `sender.crt` |
| 被控端的 `node/node.crt` | 主控端的 `receiver.crt` |

#### TLS 证书自动轮换

**已有节点升级**时，替换两端的可执行文件，保留 `config.json`、整个 `node_dir` 目录和对端证书，无需再次执行 `init`。先重启被控端，再重启主控端。旧版配置中没有顶层 `tls` 对象时，程序自动使用以下默认值。

```json
{
  "tls": {
    "validity_days": 90,
    "renew_before_days": 30
  }
}
```

每次启动时，程序在内存中生成新的 Ed25519 通信私钥和 TLS 证书。程序每小时检查一次，并在握手出示证书前再次检查。默认有效期 90 天，剩余 30 天或更少时自动轮换。新连接使用新证书，已建立的连接保持运行。有效期可设为 2 至 365 天，提前轮换天数至少为 1，且必须小于有效期。请确保两端系统时钟准确。

原有的 `node.crt` 和交换的公开证书用于固定节点身份公钥。文件中显示的日期不决定当前通信证书的有效期。LocSync 会核对每次握手证书的有效期、角色和签名，过期的通信证书无法通过认证。

使用 systemd 时，可在两端分别执行以下命令查看最近的签发和续期记录。`expires` 后的时间为 UTC。续期失败时，程序会重试，并且只在旧证书仍有效时继续使用它。

```sh
journalctl -u locsync -o cat --no-pager | grep -E 'TLS (sender|receiver) certificate issued|TLS renewal failed' | tail -n 5
```

自动轮换保留同步流标识和 GTID 进度，不会更换长期身份私钥 `node.key`。如果身份私钥泄露，请停止相关连接，通过可信渠道重新配对。主控端身份变更时需规划重新初始化。

### 4. 启动并验证

先启动被控端，再启动主控端。两端使用同一条命令。

```sh
./locsync run config.json
```

被控端完成首次导入后会记录 `initial import complete`。被控端提交增量事务后，主控端会记录 `replicated`。每轮文件同步结束后，两端都会记录 `files: committed`。

在被控端执行以下查询，将已提交的源库位点与主控端的 `SELECT @@gtid_binlog_pos;` 对照。业务持续写入时，两次查询之间的位点可能继续前进。

```sql
SELECT gtid FROM _locsync.progress WHERE id = 1;
```

## 日常检查与升级

```sh
cd /opt/locsync
./locsync status config.json
# 双方业务停写、追平后，在当前发送端执行
./locsync verify config.json
```

- `status` 输出 JSON。`SourceGTID`、`ReadGTID` 和 `AppliedGTID` 分别是源库、已采集及对端已提交的位点。接收端从心跳获得源位点。`Pending` 与 `QueueBytes` 表示发送端尚未确认的队列。`ObservedCaughtUp` 只反映最近观察到的数据库进度。
- 用 `Files`、`FileCommit`、`Backup`、`LastBackup` 检查最近的文件批次和备份。`Heartbeat`、`Updated` 和 `FileCommit` 使用 Unix 秒。失联、状态过期、`Blocked`、`CaptureError`、`LocalDrift` 或文件与备份故障会返回非零退出码，可接入现有监控。查看日志用 `journalctl -u locsync -n 50`。
- `verify` 比较 GTID、业务表定义及 `CHECKSUM TABLE ... EXTENDED`、受管文件内容与清单。校验会读取全表和文件，需有相应权限。它不检查账号、外部依赖和所有数据库对象。切换请按[接管手册](HANDOVER.zh-CN.md)操作。
- **从 v0.2.0 或 v0.3.0 升级**时，两端需一起更新，数据库协议增加了 Mroonga 能力协商。先按上文迁移已有归档，并检查[现有 Mroonga 表](#mroonga)。先启动被控端再启动主控端。两端执行 `./locsync version` 确认均为 `v0.3.1`。
- **从 v0.1.0 升级**时保留两端配置、配对、节点目录及数据库进度。协议已更新，两端必须同时升级。先停发送端、再停接收端，替换程序后按相反顺序启动。先在当前方向完成一次同步和核验。已手动切换的部署保留已有轮次，使用手动流程。
- 节点目录不能与同步目录重叠，配置文件和配对证书也不能放在同步目录里。首次数据库初始化成功、位点确认后才允许文件发布。

## 数据库范围与恢复

[主控端默认配置](sender/config.json)中的 `sync.include` 为 `{}`。首次启动时，LocSync 全量同步所有业务数据库，随后持续同步增量变化。无需额外的配置文件。

如需限定同步范围，请在首次启动前修改 `sync.include`。某个库对应空数组时，表示同步整库。下例只同步 `shop` 的两张表，同时同步整个 `catalog` 库。

```json
{
  "include": {
    "shop": ["orders", "order_items"],
    "catalog": []
  }
}
```

- 默认排除 `mysql`、`information_schema`、`performance_schema`、`sys` 和 `_locsync`。请单独配置账号与授权。
- 业务表使用 InnoDB。遇到其他不受支持的存储引擎时导出会停止。整库导出包含视图、触发器、存储例程和事件。任意库指定了非空表清单时，整个导出跳过存储例程和事件。请选全依赖表，并检查插件与对象的 DEFINER 账号。
- 主控端使用 `--single-transaction` 和 `--master-data=2` 导出，从备份文件读取 GTID。快照期间可能短暂获取全局读锁，请避免同时执行 DDL。被控端导入前会校验 gzip 和 SHA-256。传输中断后可按字节偏移继续。
- 被控端在同一事务内回放 InnoDB 行事件并更新 `_locsync.progress`。业务写入只在主控端进行。主库的二进制日志保留时间应覆盖导出、传输、导入和离线时段。
- 结构变更按下文处理。未知事件、日志缺失或位点不兼容会暂停复制。设置 `max_allowed_packet` 时为数据库回放的 Base64 编码预留空间。
- 如果 SQL 导入中途失败，空 GTID 标记会阻止直接重试。先检查已部分导入的数据，再准备新的空目标实例。不要清空进度表来跳过检查。
- 主控端最初的配对证书、源套接字路径和库表筛选共同标识同步流。变更前请规划重新初始化。节点目录还存放临时快照和运行状态，请限制访问权限。

### Mroonga

每次建立数据库同步连接时，被控端查询 `information_schema.ENGINES`。支持状态为 `YES` 或 `DEFAULT` 时，订阅范围内的 Mroonga 表自动参与首次快照、行增量和校验。连接后可在 `status` 中查看 `Mroonga`。仅当被控端不支持该引擎时才跳过这些表，其他订阅行与 GTID 继续同步。检测出错会中止本次连接。定时全库备份仍包含整个实例。

**已有副本**若曾跳过 Mroonga，请先暂停相关索引表写入，等旧版本追平，再按已应用的 GTID 在备用机上单独恢复或重建缺失的索引表。核对表结构、分词器与数据。缺少初始表时程序会暂停，保留 `_locsync.progress`。请确保双方插件兼容，备用机上的应用索引更新进程保持停用。

首次快照在导出期间对选中的 Mroonga 表持有读锁，请授予 `LOCK TABLES` 权限并预留索引写入等待时间。Mroonga 不支持事务。若出现 `interrupted Mroonga write`，请保留待处理标记和日志，停止复制，按最后确认的 GTID 核对并修复受影响的记录后再重试。DDL 仍须在本地审核。

### 断线与追平

首次建立同步位点后，发送端使用 `node_dir/outbox.db` 继续采集，重启按持久化进度恢复。接收端只确认已提交的连续事务。默认 `sync.queue_mb` 为 2048，限制排队的有效负载，磁盘文件会有额外开销且可能保留已分配空间。队列满或磁盘余量不足时暂停采集，保留位点并重试。检查 `OldestBinlog` 和日志保留期，仍需保证源库保留足够的 binlog。

`sync.window_transactions` 和 `sync.window_mb` 默认分别为 64 和 8。单笔较大事务独立成批，在 `max_transaction_mb` 范围内分块传输。`sync.io_timeout_seconds` 默认 300，用于本机数据库读写、累计确认和文件批次处理等待。接收端按原事务提交，断线后以实际已提交位置继续。缓存快照重用前会探测可续读性。若已有副本缺失必需日志或进度，保留现场，从确认的权威副本向新的空实例和新节点目录重新初始化。

### 处理表结构变更

收到 DDL 时，接收端在未确认的 GTID 前暂停，日志显示库名、GTID 和摘要。后续事件可继续排队。先核对源端变更、订阅范围和依赖，再由管理员在接收端的 `sync.ddl` 中为该 GTID 填入已审核的本地 SQL 并重启接收端。例如把以下字段合并到 `sync`。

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

仅支持与事件库名和原始语句摘要完全匹配的本地 `CREATE TABLE` 或 `ALTER TABLE`。连接只传递结构变更摘要。其他变更、已手动执行的迁移或中途失败的 DDL，必须先独立核实目标结构与数据。确认该事件已处理或确实不涉及订阅范围后，可将该项的 `sql` 换为 `applied_sha256` 并填写日志中对应摘要，再重启接收端。此选项会确认该事件，请勿用于绕过未完成的迁移。追平后停写执行 `verify`，移除已使用的配置项。

## 目录同步

首次发送包含空目录的分块清单。之后通过 inotify 合并变化路径，扫描相关文件或子树并发送清单差异，被控端按需请求文件。传输期间发生的变化会排队补发。inotify 队列溢出或达到定时扫描周期时，主控端会重新扫描。每个文件经 SHA-256 校验后原子替换，整棵目录树可能短暂包含不同批次的文件。

以下是**主控端**的配置片段。随程序提供的两个排除列表均为空。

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

- 通配符默认区分大小写。`*.log` 匹配任意层级的文件名。含 `/` 的模式从同步根目录开始匹配。在单个路径段内可使用 `*`、`?` 和字符组。独立路径段 `**` 匹配零层或多层目录。
- 正则表达式以 `regex:` 开头，使用 Go 正则语法，在相对根目录的完整路径上查找匹配项。用 `^` 和 `$` 限制首尾，用 `(?i)` 忽略大小写。JSON 字符串里的反斜杠需要转义。无效规则会阻止启动。
- 排除目录会跳过整棵子树，并保留远端之前已收到的文件。修改规则后重启主控端。移除排除规则后，同路径的远端文件可能被覆盖。
- **普通删除默认关闭。** 双方都开启 `delete_managed` 后，仅清理上次清单中消失且内容、权限、属主仍一致的文件。目录仅在为空时删除。被控端独有的路径会保留。
- 即使关闭普通删除，识别到改名后也会在新路径就绪时清理未被修改的旧路径。识别依据为设备号、inode 和创建时间。缺少创建时间、多硬链接等情况下无法确定文件身份，按普通删除规则处理。
- 两端都应存在对应的用户和组。传输文件时设置普通权限位和修改时间。符号链接及特殊文件会使扫描停止。不复制 ACL、扩展属性和硬链接关系。`node_dir` 应放在同步目录之外。网站服务应禁止访问保留目录 `.locsync-partial`。

### 删除保护和冲突

- 双方在 `node_dir/inventory.json` 保存已确认的清单和换向信息。接管时核对共同清单，未改变的历史遗留文件不会自动当成新增文件传回原主机。文件与目录同名冲突时可以先发布无关文件，冲突解决前不确认这一批次。
- 根目录身份改变会暂停文件同步。先检查是否掉盘或挂载错误。确实要更换根目录时，在报警节点的 `files.approve_root` 填入日志给出的标识并重启。
- 目标端在本轮有删除且清单为空、删除超过 `files.max_delete_count`（默认 1000），或原清单至少有 10 项且删除比例超过 `files.max_delete_percent`（默认 50）时暂停批次。确认清单和删除范围后，在接收端 `files.approve_deletions` 填入日志中的确认值并重启。确认值绑定轮次和清单。确认完成后移除临时字段。
- 保留状态目录，避免将旧清单或同步进度与新副本混用。服务启动、定时核对、监听丢失或队列溢出时重新核对整棵目录。

## 使用 systemd 运行

先停止前台运行的程序，再在两台机器的仓库目录安装 [systemd 服务](deploy/locsync.service)。被控端将首行改成 `role=receiver`。没有目录同步时跳过 `files.conf`，未启用备份时跳过备份的两条命令。如果更改了默认同步目录，请同步修改[主控端](deploy/sender-files.conf)和[被控端](deploy/receiver-files.conf)的挂载路径。

服务默认限制访问 `/home` 和写入其他路径。启用备份时，先创建私有目录并安装[备份挂载配置](deploy/backup.conf)。自定义目录时，把下面的创建路径以及本机 `backup.conf` 中的 `BindPaths` 和 `ReadWritePaths` 都改成该机的 `backup.dir`。两端都要配置，其他目录的访问限制保持不变。

```sh
role=sender
install -m 0644 deploy/locsync.service /etc/systemd/system/locsync.service
install -d /etc/systemd/system/locsync.service.d
install -m 0644 "deploy/$role-files.conf" /etc/systemd/system/locsync.service.d/files.conf
# 启用备份时执行以下两条命令
install -d -m 0700 /home/locsync-backup
install -m 0644 deploy/backup.conf /etc/systemd/system/locsync.service.d/backup.conf
systemctl daemon-reload
systemctl enable --now locsync
journalctl -u locsync -f
```

顶层 `service` 默认是 `locsync.service`。快捷切换通过 `/usr/bin/systemctl` 管理该服务，单元的启动命令应使用本机程序和配置文件的绝对路径。配置双向角色前按[手册](HANDOVER.zh-CN.md)准备好两端的目录挂载。

文件同步、在线核验或异地备份需要将 `max_connections` 设为至少 2。异地备份与 `files` 或 `reverse` 一起启用时至少为 3，模板值为 32。`backup.source_port` 为主控端备份连接的源端口，默认 `0` 由系统分配。固定时应与 `source_port` 和 `files.source_port` 各不相同。根据实际负载在两端配置 `max_snapshot_mb`、`max_transaction_mb` 和 `snapshot_timeout_seconds`。状态中的 `SecondsSinceAck` 表示距上次数据库确认的秒数，-1 表示还未收到确认。升级时请同时更新两端程序。

## 许可证

[MIT](LICENSE) © 2026 lowphpcom
