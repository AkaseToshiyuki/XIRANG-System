# 从新机器到滚动升级

[English](LIFECYCLE.md) | [简体中文](LIFECYCLE.zh-CN.md) · [操作手册](FIELD_GUIDE.zh-CN.md) · [安装参数](DEPLOYMENT.zh-CN.md) · [运维参考](OPERATIONS.zh-CN.md)

## 先确定角色

| 角色 | 最低准备 | 接入后的检查 |
|---|---|---|
| 主控 | 持久数据目录、可恢复备份、稳定的服务地址、同步时钟 | HTTPS、管理员登录、主控自身 Agent |
| 计算 | Linux AMD64 或 ARM64、原生执行所需的 cgroup v2 和资源控制器 | 可用架构、CPU 和设备清单、共享卷、队列 |
| 交互计算 | systemd 254 及以上、委派、SSH 策略及托管身份 | 用普通账户登录，结束后核实回收 |
| 构建 | 专用账户、工具链、共享构建区及 Landlock ABI 3 以上 | 就绪构建节点和目标架构 |
| 存储 | 本机源路径、NFS 服务端和导出工具、客户端挂载支持 | 源端导出、客户端及个人子挂载 |

先执行 `uname -m`、`systemctl --version`、`cat /sys/fs/cgroup/cgroup.controllers`、`df -h /var/lib /var/tmp` 和 `date -u`。使用 OpenRC 时按服务管理器调整命令。旧系统可按能力提供普通服务。缺少 `DelegateSubgroup` 时不要强开交互登录。仅负责存储的旧源节点可在已注册 Agent 上用 `sudo xirang-agent sync-compute-accounts --state-dir=/var/lib/xirang-agent --storage-only` 同步目录，不会开通计算登录。

仅在受信网络放通管理面。控制器 HTTPS 使用 TCP 8899，Agent 通信用 TCP 8444，待批准节点临时用 TCP 8844。另核对站点 SSH、NFS 和 MPI 节点间双向通信策略。预留升级包、解压、状态库备份和回退副本的空间。

## 获取与验证

公开发行版由站点管理员通过独立可信渠道取得发布验签公钥。仅接收 Ed25519 的 PEM 公钥。安装器和更新组件固定校验其文件的 SHA-256。保留原始换行符，包括最后一行。每台主机在安装和滚动更新前执行以下步骤。将环境变量指向已核实的文件。

```sh
test -f "$VERIFIER_FILE" &&
  sudo install -D -o root -g root -m 0644 "$VERIFIER_FILE" /etc/xirang/release-signing.pub
sudo sha256sum /etc/xirang/release-signing.pub
./install.sh --help
```

验签文件须为普通文件。配置目录权限为 `0750` 时，系统安装流程会通过已有的 sudo 授权读取验签文件。使用 `--destdir` 暂存时，签名校验要求当前用户能直接读取该文件。

没有验签材料时，可对单个本地包使用独立渠道确认的摘要。仅从同一下载地址取得校验和不足以建立信任。签名更新仍需在各节点部署验签文件。

```sh
./install.sh --archive "$ARCHIVE" --sha256 "${TRUSTED_SHA256:?}"
```

## 首次安装

1. 在新主控上用本版本脚本运行 `./install.sh --version 1.7.0`。选择控制器，核对监听地址和存储目的地。妥善保管向导输出的初始凭据和 CA。`--non-interactive` 仅安装文件，跳过角色配置。
2. 通过受信证书访问控制台。完成首次登录，检查控制器和本地 Agent，确认主共享卷和 Build 位置。创建用户组并核对时长、并发和默认队列。
3. 在每台新机器运行同一版脚本，选择受控节点。可用一次性注册令牌，或在控制台输入目标节点地址，用该机显示的一次性代码批准。比对节点身份和证书，设备注和角色，按最小必要范围授权卷。
4. 观察两次递增的心跳。核对软件库可用节点、共享卷、个人目录、Journal 和普通用户作业。跨机能力另按[并行计算](PARALLEL.zh-CN.md)验证。仅有绿色状态不足以证明 MPI 工作正常。

## 升级决策

- 只换兼容的网页资源时，按运维参考将签名控制台包放进配置好的暂存目录，检查目标主控提交和预览后激活。保留上一个版本用于切回。
- 替换服务程序时，单主控、systemd、Python 3.8 以上和标准目录可用滚动升级。双主控按运维参考单独处理。先核对所有成员、前后版本、未完成任务、已排空节点和备份可读性。等批任务和构建完成，记录现有终端。
- 在 1.6.3 或更早的受控节点上先运行 `sudo sh install.sh --archive "$ARCHIVE" --prepare-updater`。使用对应架构，核查 `xirang-native-update.timer`。无需为此删除节点或重新注册。
- 将本次用到的所有架构原始压缩包和配套的 `SHA256SUMS`、`SHA256SUMS.sig` 放在同一个目录。在主控指定本机架构包运行 `sudo sh install.sh --archive "$ARCHIVE"`。核对版本提示后明确同意。自动化流程需明确传 `--upgrade`。回车默认为放弃。
- 升级先备份并核验主控状态，再依次切换和核对受控节点。期间网页连接可能短暂中断。不要并行启动第二次升级。重新连接后核实每台的版本、提交、连续心跳、挂载和事件到达时间。核对原有终端进程及原有排空状态。

## 中断时

查看 `systemctl status xirang-agent`、`journalctl -u xirang-native-update -n 80` 和控制器 `journalctl -u xirangd -n 80`。先确定是否仍在进行备份或切换，查明计划过期、依赖、存储、证书或签名问题。确认无活动升级后，使用同一签名包重试，仅补齐落后节点。健康检查失败时保留隔离，检查 `/var/backups/xirang-switch-*`。恢复程序文件和恢复数据库是两种操作，数据库恢复前先停写并确认恢复点。详见[离线恢复](OPERATIONS.zh-CN.md)。
