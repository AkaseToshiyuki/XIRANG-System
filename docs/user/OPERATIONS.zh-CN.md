# 运维 XIRANG

[English](OPERATIONS.md) | [简体中文](OPERATIONS.zh-CN.md)

[按角色使用](FIELD_GUIDE.zh-CN.md) · [首次安装与升级](LIFECYCLE.zh-CN.md) · [软件、批量作业与 MPI](PARALLEL.zh-CN.md)

适用于 XIRANG **1.7.0**。

本手册包含备份、恢复、升级和回滚。可能中断服务的操作应安排在维护窗口，并将
恢复点复制到独立于控制节点的存储中。

## 排空集群

在「集群设置 → 维护模式」选择「进入维护模式」，依次确认两个弹窗。集群立刻停止接收新任务，并取消 XIRANG 作业、计算终端和原生构建。待页面显示「维护中 · 节点已排空」后，可在同页的「节点硬件管理」中发起关机或重启。离线节点将持续显示为等待确认，直至 Agent 连接并确认排空。

维护结束后选择「退出维护模式」。维护前已经停调或排空的节点会恢复到原状态。已取消的任务可按需重新提交。

## 管理网页热更新

独立主控的管理员可在「集群设置 → 网页热更新」启用或回滚签名网页。新打开或
刷新的页面使用当前版本，已打开页面继续运行已加载的 JavaScript，并仍可请求
旧版本的按需加载资源。切换在同一个主控进程内完成，期间调度、Agent 流、终端
连接和共享挂载持续运行。

在安装或升级主控时，把 `-web-console-update-source=/etc/xirang/web-updates`
加入 `XIRANGD_ARGS`。暂存目录由主机管理员管理，`xirangd` 需要读取权限。
启用后，将审批通过的完整文件在同一文件系统内重命名为目录中的
`candidate.zip`。主控校验发布签名、各文件摘要及签名清单中指定的主控提交。
在网页热更新面板刷新状态，核对候选版本后确认启用。回滚可恢复上一个版本，
首次切换后可回到原安装网页。

已验证的包和当前选择存放在主控数据目录，按主控构建提交分隔。每个主控构建最多
保留四个签名网页版本。达到上限后，第五个不同的版本会被拒绝，以保留已打开页面
仍可能请求的资源。主控日志记录每次切换的操作账号、版本 ID 和修订号；过期确认
会因修订号不符被拒绝，暂存候选被替换后也需要重新核对确认。

此操作仅更新网页静态文件。更换主控或 Agent 二进制、修改 systemd 单元或迁移
状态仍需执行软件升级流程。备用主控和 PostgreSQL 主备部署禁用此功能。

## 备份与校验

在线创建、列出和校验恢复点：

```bash
xirangctl backup-create
xirangctl backups
xirangctl backup-verify BACKUP_ID
```

恢复点包含控制状态、遥测、拓扑、流量和告警数据库的一致性快照，以及 SHA-256
清单。创建完成后应将整个目录复制到其他设备，并配置保留策略。

## 离线恢复

恢复前停止所有可能访问同一状态的控制节点：

```bash
sudo systemctl stop xirangd xirangd-standby
sudo xirang-maint verify /var/lib/xirang/backups/BACKUP_ID
sudo xirang-maint restore /var/lib/xirang/backups/BACKUP_ID /var/lib/xirang
sudo systemctl start xirangd
```

维护工具会校验哈希与 bbolt 结构，拒绝覆盖仍被占用的数据库，并把被替换文件保存
到回滚目录。恢复后检查 `/readyz`、`/api/v1/version`、Agent 重连、队列预约和只读
网页会话。

## PostgreSQL 主备部署

两个控制节点使用相同的 TLS PostgreSQL DSN 和命名空间，明确指定一主一备。
两端安装完整控制器/网页程序，在节点页面分配管理职责，并记录节点 ID。分别
把下列参数加入受保护的控制器环境文件，保留已有监听、TLS 与执行配置：

```bash
# 主管理节点的 XIRANGD_ARGS：
-controller-role=primary -controller-node-id=PRIMARY_NODE_ID \
-external-state-dsn=POSTGRESQL_URL -external-state-namespace=CLUSTER_NAMESPACE
# 备用管理节点：
-controller-role=backup -controller-node-id=BACKUP_NODE_ID \
-external-state-dsn=POSTGRESQL_URL -external-state-namespace=CLUSTER_NAMESPACE
```

两端服务持续运行，但被动端不开面板和 Agent 端口。数据库使闲置领导会话在
8 秒后过期；运行进程每秒及每次 HTTP/Agent 消息前检查会话。主控失效后备用
取得同一独占状态锁，恢复已提交状态再监听。主控返回后发出交还请求；持续可用
默认 15 秒（`-controller-failback-delay` 可调）后，备用关闭服务、释放锁并重新
等待。不能只依据节点心跳判定另一控制器可以成为主控。

HTTPS `8899` 和 Agent gRPC `8444` 均须提供稳定 TLS 入口，只路由到当前就绪
控制器；Agent 注册时使用此入口。故障主机的固定地址不会自动变成备用地址。
任一管理主机故障时数据库仍须可访问。程序不会自动安装 PostgreSQL、VIP、负载
均衡或复制本地目录；两个独立 bbolt 文件不能实现跨主机接管。

命名空间持久保存两个节点席位及信任摘要，拒绝重复角色、第三节点、不同信任材料
和未指定角色的控制器。替换已退役控制身份时，先停止两端并备份 PostgreSQL，
由数据库管理员仅移除 `xirang_controller_members` 中该命名空间的退役成员行，
再使用新节点 ID 重启；两端运行期间禁止修改。迁移前停止旧控制器，保留原 CA，
按需用 `xirang-maint import-postgresql` 导入已验证控制状态。

两端停止时，先导入已有已验证离线备份：

```bash
xirang-maint import-postgresql /path/to/verified-backup /etc/xirang/postgresql.dsn CLUSTER_NAMESPACE
```

DSN 文件须仅所有者可读。导入校验完整备份，拒绝覆盖已有命名空间。本地观测库
恢复和 PKI 配置单独完成。

切换前须为控制器预置相同且受保护的 `pki/` CA/密钥，服务端证书应覆盖稳定的
客户端访问地址。单独备份这套信任材料；PostgreSQL 不复制 CA 密钥和主机凭据，
新生成的独立 CA 会破坏 Agent 注册时建立的信任。管理员认证及已配置的签名/
Webhook 秘密也需明确、安全地预置一致。确认连接时必须使用原 CA，不能关闭 TLS 校验。

XIRANG 恢复点保护应用层数据库镜像；还应执行 PostgreSQL 原生备份，单独保存
校验和，并先在独立数据库中确认备份可恢复。覆盖已有命名空间前必须停止两个控制节点。

管理角色不再开启转发面板，只有当选 `xirangd` 提供面板服务，被动节点报告安装
状态。本地观测库、SSH 密钥、产物路径和站点服务仍需一致配置。

## 使用 Prometheus 留存数值历史

认证接口 `/api/v1/metrics` 导出节点调度容量、资源用量、网络计数和可用的 CPU/GPU
读数。1.4.1 起，新建 API 令牌只允许一次认证。重复抓取应使用受管理的 **viewer**
角色 OIDC 凭据，或把未用 viewer token 以 JSON `{"token":"..."}` 提交到
`POST /api/v1/auth/token`，将返回的独立会话密钥写入凭据文件。会话最多十二小时，
且不超过原 token 到期时间，必须安排到期前替换。不要直接把一次性 token 用于
周期抓取。凭据文件仅供监控服务身份读取；配置控制器 CA 与证书包含的主机名。修改[抓取示例](../../examples/prometheus/xirang.yml)，
再执行 `promtool check config /etc/prometheus/prometheus.yml` 验证。

AMD k10temp 的 `xirang_node_cpu_temperature_celsius` 和 CPU 温度邮件阈值使用 Tdie 等物理温度通道。`xirang_node_cpu_control_temperature_degrees` 单独记录风扇控制值 Tctl。只有控制通道时，控制台标注 Tctl，物理 CPU 温度指标缺测。[Linux k10temp 文档](https://docs.kernel.org/hwmon/k10temp.html)

启动 Prometheus 时明确保留限制，例如
`--storage.tsdb.retention.time=30d --storage.tsdb.retention.size=5GB`，查询接口默认
只监听回环，需对外开放时单独设置认证。时间和容量先到者决定保留期，5GB 先满时
不能保证 30 天。另行安排备份和剩余空间监控；XIRANG 不自动安装或配置该服务。

可查询 `xirang_node_used_cpu_cores`、
`time() - xirang_node_observation_received_timestamp_seconds` 和
`xirang_node_observation_fresh == 0`，并在 Prometheus 选择时间范围查看历史。采样或
接收时间缺失、在未来、或超过 180 秒时不再导出用量与传感器序列；配置容量可能仍
存在。`up{job="xirang"} == 0` 表示抓取失败，包括认证或控制器存储故障，不表示用量为零。

抓取不补写错过的样本，不复制系统日志，也不证明传感器精度；来源时间戳可区分
重复读数和新采样。同机 Prometheus 不构成独立高可用。语法与保留选项见
[配置参考](https://prometheus.io/docs/prometheus/latest/configuration/configuration/)及
[存储说明](https://prometheus.io/docs/prometheus/latest/storage/)。

## 主机事件队列

Agent 状态目录中的 `health-outbox.db` 使用 0600 权限。除 16 MiB 事件内容上限，
还需为 bbolt 页和索引预留空间。节点健康来源会显示队列读写失败、日志游标缺口和
累计淘汰数。状态盘写满或无权限时不能安全前进游标；恢复容量/权限后允许 Agent
重试，不要通过清空数据库隐藏警告。源 journal/SEL 在采集前仍可能丢失，控制器
有界事件列表也不是完整归档。

两端升级后才能协商 `host-event-outbox-v1`；旧控制器不能确认新队列。回滚或备份
时保留数据库，复制文件前先停止 Agent。不得复制给另一节点或在节点 ID 变化后
复用。重新登记前应保留并明确退役旧数据库，自动删除会丢弃证据。

## 升级

### 单主控滚动升级

适用于 Linux systemd、Python 3.8 及以上版本、默认数据路径和正式三段版本号。使用新版本自带的安装脚本。在离线环境，将各架构的原始 tar.gz 包、`SHA256SUMS` 和 `SHA256SUMS.sig` 放在同一目录。直接运行解包后的脚本时，保留与解包目录同名的原始压缩包及签名文件。

从 1.6.3 及更早版本过渡时，在每台旧受控节点先运行一次 `sudo sh install.sh --archive ./xirang-1.7.0-linux-amd64.tar.gz --prepare-updater`，按机器架构选择包。此步骤只安装接收器，保留运行中的 Agent。新装节点随 Agent 启动接收器。

默认备份目录使用本机工具校验清单、文件摘要和数据库完整性。旧主控长时间备份后如丢失响应，安装程序仅接受清单中本次唯一新增的备份，校验通过后才切换。结果有歧义时停止升级。

在主控运行 `sudo sh install.sh --archive ./xirang-1.7.0-linux-amd64.tar.gz`，核对版本后输入 y。回车和无人值守模式默认保留现状。自动化必须显式传入 `--upgrade`。主控校验备份，暂时禁止向正在更新的节点派发新任务，先切换自身，再逐节点下发限时计划。受控节点使用注册证书从主控拉取本机架构的软件包，独立验签后替换程序。主控收到受控节点两次时间递增的目标版本心跳后再继续。受控节点核对独立终端的进程、启动标识和依赖关系，依赖项的显示顺序不影响判断。原先禁止调度的节点保持原状。主控和本机代理已是目标构建时，重试仅补发给落后节点，无需重复备份主库。

升级不重启操作系统，也不进入集群维护模式。单主控服务切换时网页和终端连接可能短暂中断，请重新连接。活跃批作业、构建或节点离线会阻止相关切换。旧主控无法完整枚举任务时停止。不要强制结束任务。检查 `journalctl -u xirang-native-update`、节点版本、挂载和日志采集。失败时保留程序备份 `/var/backups/xirang-switch-*`，检查节点后用相同版本重试。异常退出后先核对是否仍有升级进程或有效计划。失败节点可能保持禁止调度，验收后由管理员恢复。不会自动恢复数据库。

### 主备控制器升级

1. 使用 `SHA256SUMS` 校验安装包并创建恢复点。
2. 先升级被动控制节点。
3. 停止活动控制节点，让新版被动节点接管。
4. 检查就绪状态、版本、Agent 重连、资源预约和网页访问。
5. 升级原活动节点，并将其恢复为被动节点。
6. 分批升级 Agent；节点上有任务时先排空再重启。

不要绕过数据版本错误，也不要让不兼容的控制器访问同一个 PostgreSQL 命名空间。
systemd 主机升级后应检查 `/etc/xirang/shared-write-paths.d`，并重启相关服务，使
精确共享路径权限生效。

构建签名密钥应独立轮换：先把新公钥部署到 Agent，再启用新签名私钥；旧编译
产物不再使用后，才移除旧公钥。

## 共享目录的宿主机访问

旧版导出辅助程序和安装器会将共享根目录改成 `xirang-task:xirang-task`、`0770`。
升级后不会再覆盖这些权限，但无法自动还原原属主、属组和 ACL。应在存储宿主机上
根据已有备份或管理员确定的策略恢复，再使用新版辅助程序补充集群权限：

```bash
sudo /usr/local/bin/xirang-agent mount-helper prepare share_default /srv/xirang/XirangShare
getfacl -p /srv/xirang/XirangShare
```

若站点明确允许所有本地用户列出并进入共享根目录，可先备份该目录的 ACL，再只
授予这两项权限：

```bash
umask 077
sudo getfacl -p /srv/xirang/XirangShare > shared-root.before.acl
sudo setfacl -n -m o::r-x /srv/xirang/XirangShare
```

自定义共享请换成实际源路径。该命令不开放所有用户写入，也不递归修改内部文件。
单独的用户 ACL 仍可能限制对应用户，应通过 `getfacl` 检查；需要写入的宿主机用户组
应按站点策略单独授权。ACL 掩码会共同影响具名用户和用户组，调整时应核对有效权限，
参见 [ACL 工具说明](https://man7.org/linux/man-pages/man1/setfacl.1.html)。不要通过
递归 chown/chmod 修复共享根目录。内部文件及 Web 创建的内容仍遵循各自权限和默认
ACL。已处于 active 状态的共享不会仅因升级而重新导出，恢复本地策略后应执行 `prepare`。

如需撤回这次 ACL 调整，可在其他元数据变更前执行
`sudo setfacl --restore=shared-root.before.acl`，再核对宿主机和集群访问。

## 回滚

停止所有控制节点，恢复由旧版本创建的恢复点，安装匹配的旧版原生包，再启动一个
控制节点。确认集群状态正确后，才能重新启动备用节点或继续升级 Agent。

## 为现有共享卷启用个人目录

在附加共享卷的源节点准备个人目录区域。现有过程支持启用了内核用户配额和项目配额的独立 ext4 文件系统，原共享目录需要有已登记的 XIRANG 项目配额。暂停此卷的写入，保留当前控制器备份。对有文件的卷，先在能读取备份和原共享目录的受信任主机运行以下命令，审阅列出的账户归属、待确认项和文件摘要。

```sh
xirang-maint plan-owner-storage <已验证备份目录> <共享卷ID> <原共享目录的本机路径> > owner-plan.json
```

在源节点用 root 权限运行下列命令。卷标识使用新生成的 32 位小写十六进制值。重试时沿用同一标识。非空卷需要提供已审阅且仅 root 可读写的计划文件。空卷可省略最后一个参数。

```sh
xirang-maint prepare-owner-storage <共享卷ID> <已登记的源目录> <底层文件系统挂载点> <卷标识> [owner-plan.json]
```

看到 `readyToAttach` 后，打开控制台的「共享存储」，在对应卷选择「启用个人目录」并输入该标识。各目标节点确认挂载后，普通用户可在每个卷访问自己的用户名目录，也可从计算终端经主目录中的卷名访问。原文件保留在原路径。如工具提示归属不明或源文件有变化，请核对归属并重新生成计划。

非空卷在同一文件系统和项目配额中保留原件与个人副本，操作前要为副本预留磁盘及项目配额空间。切换后的个人存储按个人目录计量。若必须脱离个人目录模式，先暂停写入并备份切换后的数据。脱离会恢复旧目录视图，期间新增的文件保留在个人目录区域，重新迁移前需要单独核对。

请保留从备份提取的账户 ID 与计算 UID 对应关系。副本保留普通权限和修改时间，原件保留原有 ACL 和扩展属性。稀疏文件的副本可能占用完整逻辑大小。若重试提示暂存副本冲突，先核对暂存数据及回执，再决定如何恢复。

## MPI 运行库

新装和签名升级会检查本机运行库。有 Open MPI 4 候选包的 APT 系统自动安装缺少的 `openmpi-bin`，保留已有版本。仅编译节点需要 `libopenmpi-dev`。其他系统可自行提供 Open MPI 4 与 ORTE 或站点适配器。未通过能力探测的节点仍可运行普通作业。

`--skip-dependencies` 仅作用于当前调用的主机。若节点由其他包管理系统维护，可预先在相应机器创建 `/etc/xirang/skip-mpi-packages`。可选 MPICH 需要另行安装兼容的 PMIx 与 UCX 版本。

同版本修订仅允许签名包明确列出的原提交升级。主控需核对 Agent 报告的目标提交，旧构建的心跳不能作为切换成功的依据。
