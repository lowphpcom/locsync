# LocSync

**[v0.1.0](https://github.com/lowphpcom/locsync/releases/tag/v0.1.0)** 支持手动接管和回切。切换前请在两端执行 `./locsync version` 核对版本。[更新记录](CHANGELOG.md) · [接管与回切手册](HANDOVER.zh-CN.md)

[English](README.md) · 简体中文 · [MIT 许可证](LICENSE)

LocSync 是 **WNMP 生态的配套同步工具**。推荐与 WNMP 搭配使用，在服务器之间同步 MariaDB 数据库和网站文件。

[WNMP 官网（wnmp.org）](https://wnmp.org) · [WNMP GitHub 仓库](https://github.com/lowphpcom/wnmp)

LocSync 用一个 Go 程序在两台机器之间单向同步 MariaDB 数据库和 Linux 目录。主控端主动连接被控端，首次推送全量快照，之后持续推送增量变化。被控端只返回同步进度、文件请求和确认信息，只有当前主控端能推送数据。

```text
主控端                    TLS 1.3                    被控端
MariaDB   ── 全量快照 + GTID 行事件 ───────────────▶ MariaDB
文件目录  ── 目录清单 + 变化的文件 ─────────────────▶ 文件目录
                  共用一个 TCP 端口，独立连接
```

两条连接均使用 TLS 双向证书认证，独立运行。同步过程不需要 SSH 权限，也无需将 MariaDB 端口开放到公网。

> **部署前请确认**　首次全量初始化时，被控端应使用空 MariaDB 实例。请先核对两端的同步目录，被控端同路径的文件可能被覆盖。数据库和文件各自同步，无法保证恢复到同一时刻。请保留独立备份。

## 异地容灾与性能

典型部署是 A 提供业务服务，B 在另一机房保持待命。LocSync 在 A 本机通过 Unix 套接字订阅 MariaDB 二进制日志，并监听网站目录。跨机只需让 B 的 LocSync 端口对 A 可达。需要 B 接管业务时，按[接管与回切手册](HANDOVER.zh-CN.md)切换方向，每个阶段只有一个写入端。

| 阶段 | 资源开销与观察重点 |
| --- | --- |
| 首次建副本 | 全量导出、压缩、校验和导入会占用 CPU、磁盘和带宽。建议在低峰期执行，预留快照和日志空间。 |
| 数据库增量 | 在常规异步配置下，应用提交事务无需等待 LocSync 远端确认。主库仍需写入和提供二进制日志。主控端逐事务等待被控端确认，公网往返延迟和远端写入速度会影响追平速度。 |
| 文件增量 | inotify 常驻监听，合并事件后重新扫描目录并比较清单，按需传输变化文件。空闲时仍有定期扫描，模板默认每 30 分钟一次。文件数量、变化频率和大文件大小都会影响开销。 |

建议在业务高峰对比启用前后的提交延迟、CPU、磁盘读写和网络带宽，同时观察主库位点、被控端已提交位点及最近一轮文件完成时间。若误删数据库记录，删除也会同步到副本。需要恢复历史版本时，请使用独立的定期备份。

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

- 默认排除 `mysql`、`information_schema`、`performance_schema`、`sys`、`_locsync` 和 Mroonga 索引表。请单独配置账号与授权，并通过应用重建派生索引。
- 业务表使用 InnoDB。遇到其他不受支持的存储引擎时导出会停止。整库导出包含视图、触发器、存储例程和事件。任意库指定了非空表清单时，整个导出跳过存储例程和事件。请选全依赖表，并检查插件与对象的 DEFINER 账号。
- 主控端使用 `--single-transaction` 和 `--master-data=2` 导出，从备份文件读取 GTID。快照期间可能短暂获取全局读锁，请避免同时执行 DDL。被控端导入前会校验 gzip 和 SHA-256。传输中断后可按字节偏移继续。
- 被控端在同一事务内回放行事件并更新 `_locsync.progress`。业务写入只在主控端进行。主库的二进制日志保留时间应覆盖导出、传输、导入和离线时段。
- **增量阶段不自动回放 DDL。** DDL、未知事件或位点不兼容可能导致同步暂停，筛选范围之外的事件也可能影响同步。排查冲突时查看被控端日志。设置 `max_allowed_packet` 时为 Base64 编码预留空间。
- 如果 SQL 导入中途失败，空 GTID 标记会阻止直接重试。先检查已部分导入的数据，再准备新的空目标实例。不要清空进度表来跳过检查。
- 主控端最初的配对证书、源套接字路径和库表筛选共同标识同步流。变更前请规划重新初始化。节点目录还存放临时快照和运行状态，请限制访问权限。

## 目录同步

主控端递归监听一棵目录树，发送包含空目录的完整清单，被控端请求缺失或有变化的文件。传输期间发生的变化会排队补发。inotify 队列溢出或达到定时扫描周期时，主控端会重新扫描。每个文件经 SHA-256 校验后原子替换，整棵目录树可能短暂包含不同批次的文件。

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

## 使用 systemd 运行

先停止前台运行的程序，再在两台机器的仓库目录安装 [systemd 服务](deploy/locsync.service)。被控端将首行改成 `role=receiver`。仅同步数据库时，跳过安装扩展配置目录和文件的两条命令。如果更改了默认同步目录，请同步修改[主控端](deploy/sender-files.conf)和[被控端](deploy/receiver-files.conf)的挂载路径。

```sh
role=sender
install -m 0644 deploy/locsync.service /etc/systemd/system/locsync.service
install -d /etc/systemd/system/locsync.service.d
install -m 0644 "deploy/$role-files.conf" /etc/systemd/system/locsync.service.d/files.conf
systemctl daemon-reload
systemctl enable --now locsync
journalctl -u locsync -f
```

同时启用两条连接时，`max_connections` 至少为 2。使用固定端口时，为 `files.source_port` 分配与数据库连接不同的源端口。根据实际负载在两端配置 `max_snapshot_mb`、`max_transaction_mb` 和 `snapshot_timeout_seconds`。升级时请同时更新两端程序。

## 许可证

[MIT](LICENSE) © 2026 lowphpcom
