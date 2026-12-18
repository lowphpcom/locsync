# LocSync 接管与回切手册

[English](HANDOVER.md) · [返回中文首页](README.zh-CN.md)

以下示例中，A 是原主服务器，B 是异地备用服务器。反向同步指**交换两台机器的职责后，从新主控端单向推送**。切换由运维人员发起。LocSync 不负责仲裁、隔离故障服务器、开放业务写入或自动更改 DNS。

| 顶层 `generation` | A | B | 执行一次 `promote` 的节点 |
| --- | --- | --- | --- |
| 0（默认） | sender | receiver | 无，首次配对和全量初始化 |
| 1 | receiver | sender | B，在接管写入前 |
| 2 | sender | receiver | A，在恢复写入前 |

每次换向两端的编号都加 1，同一方向的重启沿用原编号。不要退回 0。程序在 `node_dir/direction.db` 保存本地角色、编号和交接位点，并独占该文件。请保留整个节点目录、对端证书和 `_locsync.progress`，不要重跑 `init`。

## 事先准备

- 两端升级同一版本，先完成第 0 轮同步。旧配置未写 `generation` 时按 0 处理。确认两端 MariaDB 使用不同的服务器 ID，均有可用的 GTID、二进制日志和 `ROW`、`FULL`，两端都安装 `mariadb` 与 `mariadb-dump`。日志保留时间应覆盖预计故障和追平时长。
- **备用端接管前禁止本地业务写入。** 预先部署应用、证书、数据库授权、定时任务和外部依赖，保持会写入的进程停用。仅同步选定表时，先确认应用具备接管所需的全部数据。Mroonga 索引由应用重建。
- 在生成实际配置时，以新角色的 [sender](sender/config.json) 或 [receiver](receiver/config.json) 模板为基础。保留本机 `node_dir`、`peer_cert`、套接字、凭据和目录路径。不要交换私钥。建议提前在各机保存审核过的下一轮 JSON 配置。

## B 接管，A 恢复后接收增量

1. **停止 A 的业务写入并隔离旧主。** 计划切换时先让 LocSync 继续运行，在 A 查询 `SELECT @@gtid_binlog_pos;`，在 B 查询 `SELECT gtid FROM _locsync.progress WHERE id=1;`。等待位点一致，核对最新文件批次和关键文件。随后停止两端 LocSync。突发故障时，先阻止 A 恢复后自行写入或启动旧服务，确认 B 最后成功同步的位置和可能损失的数据。异步传输可能有未送达的提交。
2. **调整配置。** 在 B 使用主控端配置，设置 `"generation": 1`、`"role": "sender"`、指向 A 的目标地址和端口、`mariadb-dump` 路径和唯一的复制客户端 ID。沿用原主控端的 `sync.include`（包括数组顺序）及文件排除规则。A 使用被控端配置，设置 `"generation": 1`、`"role": "receiver"`、监听地址和端口及 `mariadb` 路径。按默认配对文件名，A 仍信任 `receiver.crt`，B 仍信任 `sender.crt`。A 离线时可待其恢复后再配置，期间必须保持隔离。
3. **在 B 允许任何新写入之前**，停用 B 上的 LocSync 服务，按新配置执行一次以下命令。

```sh
cd /opt/locsync
./locsync promote config.json
```

命令会记录 B 已应用的 A 位点和 B 自己的日志起点。确认日志显示 `prepared generation 1`，保存这两个值。此命令只记录交接点，不会启动服务。若 B 已提前接受写入，请停止操作并核对数据，事后记录起点会遗漏此前的变更。

4. **启动新方向。** 使用 systemd 时，将各机的 `files.conf` 换成新角色对应的 [sender](deploy/sender-files.conf) 或 [receiver](deploy/receiver-files.conf) 配置，确认主控端能读、被控端能写。执行 `systemctl daemon-reload` 后用 `systemctl start locsync` 启动，或在前台执行 `./locsync run config.json`。A 可用时先启动 A 再启动 B。若 A 仍离线，B 会重试连接。验证 B 的应用和数据后，再将写入及流量切至 B。DNS 缓存可能使部分请求仍抵达 A，请持续隔离 A 的写入口。
5. **核实反向追平。** B 主动连接 A。首次交接会核对上一轮同步流标识和 A 当前的 GTID，匹配后从步骤 3 保存的 B 位点开始增量同步，不覆盖式全量导入。A 上应出现 `accepted generation 1`。比较 B 的 `@@gtid_binlog_pos` 与 A 的 `_locsync.progress.gtid`。文件在数据库交接握手成功后开始核对，每轮方向使用独立清单，首次核对会保留目标端独有的路径。检查两端 `files: committed` 和关键文件内容。

## 切回 A

暂停 B 的业务写入，让 B → A 追平并核对文件。停止两端 LocSync，恢复原来的角色、网络和 systemd 挂载配置，**双方均设为第 2 轮**。在 A 运行一次 `./locsync promote config.json`。启动 B 接收，再启动 A 推送。验证 A → B 的位点和文件后，将业务切回 A，保持 B 不接受业务写入。

## 交接被拒绝时

如日志显示 `handover stopped`，先保持单一写入端，保全两边数据、日志和备份。GTID 不一致、旧主出现额外提交、日志被清理、范围变动或未及时记录接管点，都需要人工核对。GTID 一致也无法发现绕过日志的写入。请勿篡改位点、删除状态文件或强行双写。无法安全续传时，先离线合并需要保留的变更，再从确认的权威副本向新的空实例重新初始化。
