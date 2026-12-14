# 部署 XIRANG

[English](DEPLOYMENT.md) | [简体中文](DEPLOYMENT.zh-CN.md)

[按角色使用](FIELD_GUIDE.zh-CN.md) · [首次安装与升级](LIFECYCLE.zh-CN.md) · [软件、批量作业与 MPI](PARALLEL.zh-CN.md)

适用于 XIRANG **1.7.0**。

本指南使用预构建原生包部署控制节点或被控节点，不需要容器运行时。

控制器 systemd 单元允许 `AF_NETLINK`，供 SSH、文件访问与共用网络路径策略
查询路由。使用自定义单元的既有安装升级时也须保留此协议族；这不会授予
`CAP_NET_ADMIN`，也不会修改宿主路由。

## 支持范围

- CPU 架构：Linux AMD64、ARM64
- 服务管理：systemd、OpenRC
- 软件源：apt、dnf、yum、zypper、pacman、apk、xbps、Portage
- 默认网页与管理 API：TCP `8899`
- 控制节点的 Agent 通信：TCP `8444`
- 等待网页扫描接入的临时端口：TCP `8844`

AMD64 与 ARM64 发行包使用基线指令集及 `CGO_ENABLED=0` 构建，运行时无需安装
Go 或动态 libc 加载器。已在无 AVX 的 AMD64 CPU、Debian 11 Linux 5.10 上
验证主控 TLS、鉴权 API 及本机 Agent 入群。原生构建仍要求启用 Landlock ABI 3
或更高版本（Linux 6.2+），其他功能也各自依赖相应的内核与服务能力。

请先按实际网络范围配置防火墙。不要将 `8444` 或 `8844` 暴露到不受信任的
网络。

## 一键安装

```bash
git clone https://github.com/AkaseToshiyuki/XIRANG-System.git
cd XIRANG-System
./install.sh
```

安装器会：

1. 检查 Linux 架构和服务管理器。
2. 仅在缺少系统工具时调用软件包管理器安装依赖。
3. 通过标准 `sudo` 提示请求系统安装权限。
4. 从 GitHub Release 下载与本机架构匹配的包。
5. 先校验 Release 的 `SHA256SUMS` 签名，再用它校验安装包。
6. 启用已有 NTP 客户端，或安装 Chrony，并确认时间已经同步。
7. 安装服务并进入控制节点或被控节点初始化向导。

脚本不会读取、保存或上传 sudo 密码。密码只由本机 `sudo` 程序处理。
重新安装时会保留现有 Agent 身份。只安装文件时可使用 `--non-interactive`。

软件包管理器只安装提供缺失必需工具的软件包。本地安装包无需 `curl` 或 JSON
工具。在线下载使用 `curl`，JSON 用 `jq` 或已有 Python 3 的标准库解析。已有
有效的 HTTPS 信任库会继续使用。完全离线时可将本地包与 `--skip-dependencies`
一起使用以避免访问软件源。使用 `--destdir` 时，只检查当前下载、验签及暂存
方式所需的工具。

运行节点需要 SSH、NFS 客户端，以及用于源地址路径探测的 `ping` 和支持 JSON
路由输出的 `ip`。存储节点还需要 NFS 服务端工具。仅作为 NFS 客户端的节点可
设置 `XIRANG_NFS_CLIENT_ONLY=1`。控制节点向导使用 `flock` 安全创建 SSH 密钥，
使用 `findmnt` 识别共享卷的文件系统。在 Ubuntu 和 Debian 上这两个命令均由
util-linux 提供。选择控制节点角色会初始化默认共享卷和随包作业文件，选择计算
节点角色会为主控导出的 NFS 卷留出挂载点。`lspci` 用于补充 PCI 设备名称，
温度采集无需安装 `sensors` 命令。

mTLS 证书有效期、OIDC 会话、遥测排序和用量核算要求主机具有可靠的系统时间。
普通 NTP 已经足够，不强制要求 PTP。在有意离线的暂存环境中，可使用
`--allow-unsynchronized-clock` 带警告继续，但必须在节点接入前完成时间同步。
`--skip-dependencies` 不会静默绕过时间检查。

systemd 的控制器和 Agent 单元还会等待 `time-sync.target`。
当 `systemd-timesyncd` 正在运行时，原生安装器会为后续开机启用
`systemd-time-wait-sync.service`。使用 Chrony 或其他 NTP 服务时，应将其对应的
校时等待服务配置在 `time-sync.target` 之前；仅设置 target 启动顺序并不能确认
时间有效。无法访问时间源时，主机可能会等待校时后才启动 XIRANG。
若运行中的控制器发生时间回拨，早于缓存服务证书的有效期，控制器会在下一次
TLS 握手时使用原集群 CA 重新签发该服务证书。

## 选择版本或本地包

安装指定 Release：

```bash
./install.sh --version RELEASE_TAG
```

安装器默认使用公开仓库。下载私有 Release 时，将有访问权限的令牌设为环境变量
`GH_TOKEN` 或 `GITHUB_TOKEN`，并以 `--repo OWNER/REPO` 指定仓库。

```bash
./install.sh --repo OWNER/REPO --version 1.7.0
```

固定同一版本的修订构建时，使用完整的发布标签。上例安装的产品版本为 1.7.0。

安装已下载的包时，安装器会读取同目录下的 `SHA256SUMS` 和 `SHA256SUMS.sig`：

```bash
./install.sh --archive ~/Downloads/xirang-1.7.0-linux-amd64.tar.gz
```

如果没有校验文件，必须显式提供可信的 SHA-256：

```bash
./install.sh \
  --archive ~/Downloads/xirang-1.7.0-linux-amd64.tar.gz \
  --sha256 EXPECTED_SHA256
```

## Release 的信任来源

每个 Release 都会发布 `SHA256SUMS.sig`，即校验清单的 Ed25519 签名。安装器在读取
任何一条校验和之前，先按[安装流程](LIFECYCLE.zh-CN.md)使用受信的发布公钥验证该签名；签名缺失或不匹配
时安装会中止。

仅有校验和不足以建立信任：安装包和校验清单来自同一个 GitHub Release、经由同一条
通道下发，能替换其中一个的攻击者同样能替换另一个。签名才让被替换的 Release 可被
发现，因为伪造签名需要私钥，而私钥不会离开发布流水线。

可用时，安装器通过 `openssl pkeyutl -rawin` 验签。较老的系统可复用已有的
Python 3 标准库及支持 Ed25519 的系统 `libcrypto`，包括 OpenSSL 1.1.1。两种
方式都直接验证签名对应的原始清单，并在执行包内任何代码前完成校验。

使用 `--sha256` 等同于在带外建立信任——由你自己断言一个已知摘要——因此会取代签名
校验。离线验签时，请一并携带同一发行版本的安装包、`SHA256SUMS` 和
`SHA256SUMS.sig`。

## 初始化控制节点

在向导中选择 `controller`，输入其他节点可访问的控制节点 IP。安装器会启动
控制服务、注册本机 Agent，并显示网页地址。

打开 `https://控制节点IP:8899`，输入主控数据目录的 `setup.token` 安装凭据创建首位管理员。初始管理员
Token 位于控制节点 `/var/lib/xirang/admin.token`，文件权限仅允许服务账户读取；
后续使用网页账户和受限 API Token。

## 初始化被控节点

在向导中选择 `node`，然后选择一种方式：

- `direct`：输入控制节点 IP 和管理员生成的入群 Token，立即接入。
- `wait`：Agent 在 `8844` 端口等待；管理员在网页的节点发现界面输入该节点
  IP，核对身份并输入安装程序打印的一次性配对码后批准接入。如果安装终端已经
  关闭，可在该节点的 `xirang-agent` 服务日志中查看配对码。

接入后 Agent 会汇报硬件与网卡信息，并探测与已知节点之间的可用链路。

### 接入后核对

1. 在控制台确认节点为“就绪”，核对角色，设置管理地址和 SSH 用户。向导在
   systemd 上检查 Agent 的开机自启、运行状态，以及账户同步和热更新定时器。
   本机启动成功后，还需验证主控能连接节点。
2. 在新机的可信终端用 `ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub -E sha256`
   核对安装向导显示的指纹。将该 **公钥** 复制到主控，命名为 `node-host.pub`。
   在主控执行下列命令。`NODE_IP` 为已登记的管理 IP，
   `HOST_FINGERPRINT` 为从可信终端核对的完整 `SHA256:…` 指纹。

   ```sh
   sudo -u xirang -- /usr/local/bin/xirang-pin-node-host \
     --address "$NODE_IP" --fingerprint "$HOST_FINGERPRINT" < node-host.pub
   ```

   若主控尚未安装此工具，可从包含该工具的已验证安装包中取出
   `deploy/install/pin-node-host.py`，用 `/usr/bin/python3 -I` 以 `xirang` 身份运行。
   此命令适用于默认 SSH 端口和 Ed25519 主机密钥。自定义信任文件时，
   用 `--known-hosts` 指定与主控 `--terminal-known-hosts` 一致的路径。
   同一密钥可重复核验。若已有密钥冲突，先核对设备身份和换钥记录。
3. 在“共享存储”核对挂载范围。动态全节点卷自动纳入新机。若主卷使用指定节点，
   仅在需要授权时将新机追加到名单，保留原节点。Build 跟随主卷。
   等待账户同步后，在计算终端核对个人目录和 Build。

## 账户与服务身份

XIRANG 网页账户是控制平面身份。启用自动计算账户后，节点按主控名单创建
受限的 `XIRANG-` 前缀 Linux 账户，供已授权的计算终端和个人目录使用。
管理员可在“身份管理”中为之后注册的新账户选择默认用户组，
也可以明确不设置默认组。

计算终端使用 XIRANG 账户密码。管理员 SSH 使用目标节点的 SSH 用户名和密码。
两者均需在主控的 `--terminal-known-hosts` 文件预置可信主机密钥。旧版
Agent PTY 身份 `xirang-operator` 不用于网页 SSH 连接。原生任务默认从 `200000-265535` 分配只在任务
活动期间使用的临时数字 UID，不写入 `/etc/passwd`。可使用
`--executor-task-uid-min` 与 `--executor-task-uid-max` 调整范围，但必须避开本机、
LDAP 和 NFS 已使用的身份范围。

Agent 本身仍是特权的结构化代理，因为 cgroup、设备、挂载和硬件遥测需要主机
权限；这些权限不会传递给网页终端或任务可执行文件。

## 共享路径服务权限

导出已有目录时会保留宿主机的原属主、属组及本地用户的有效访问权限。XIRANG
通过 POSIX 访问 ACL 为任务组增加权限，不再接管目录属主或强制改成 `0770`。
原有 ACL 被掩码限制的权限不会被意外放开；默认 ACL 和目录内的文件保持原样。
新建导出根目录允许宿主机用户读取和进入（`0755` 加集群 ACL）。不支持 POSIX
ACL 的文件系统，仅当已有目录的 Unix 权限已经允许任务身份及任务组完整访问时
才接受；权限不足时明确失败，不对宿主机数据执行 chmod 或 chown。XIRANG 新建
的目录即使受到服务 umask 限制，也会保留任务所有权及任务组访问。NFS 仍使用
`all_squash` 映射到任务身份。

安装器也使用同一准备流程处理默认共享目录，并保留已有挂载父目录的权限。
私有父目录需要管理员配置遍历权限。能访问目录不等于能访问所有文件，也不等于
所有本地用户都获得写权限。旧版本已经覆盖原始元数据的目录，见
[共享目录宿主机访问恢复](OPERATIONS.zh-CN.md#共享目录的宿主机访问)。

在 systemd 主机上，XIRANG 只允许服务写入明确登记的共享路径，不再把整个
`/srv`、`/shared` 或 `/mnt` 设为可写。特权挂载辅助程序在
`/etc/xirang/shared-write-paths.d` 保存白名单，并在共享空间挂载或解除时更新服务
drop-in。导出源目录操作始终限制在特权辅助程序内；升级时会自动导入带标记的
`/etc/fstab` 挂载条目。

默认 `/srv/xirang/XirangShare` 会在首次启动前得到授权。增加或解除其他共享
路径后，应在维护窗口重启相关服务，使新的 systemd 挂载命名空间策略生效；
重启 Agent 前应先排空正在运行的任务。

主共享卷和独立 Build 卷受到保护，管理员也无法解除共享。
控制器参数 `-default-shared-space=false` 仅控制内置共享卷的自动创建。
源文件系统支持项目配额时，管理员可在「共享空间」中分别设置两卷的容量上限。

如果迁移后的 Build 与主卷实际使用同一文件系统项目，两个卷共用一个容量上限。管理员可在 Build 卡片点击「设置共用限额」进入主卷编辑器。具有独立项目的 Build 可单独设限。

以 NAS 为共享源时，先将远程文件系统挂载到准确的源路径，再登记共享空间。
配置持久挂载和 systemd 依赖，防止 XIRANG 在未挂载的本地空目录上启动。已挂载
的 NFS 源会配置稳定的显式 `fsid` 及 `mountpoint` 导出保护。NFS 再导出存在
[内核锁与文件句柄限制](https://www.kernel.org/doc/html/latest/filesystems/nfs/reexport.html)；
本地文件操作成功不代表下游工作负载或文件锁已经通过验证。NAS 应保留数字身份，
并用实际任务账户验证权限。NAS 未提供所需的本地配额接口时，文件系统项目配额
仍不可用。

共享挂载/导出控制要求升级两端并显式启用 Agent 的 `-shared-mount-control`
参数，默认关闭且仅支持 root/systemd。它使用 mTLS 通道及固定、限时的宿主机
服务，在 Agent 私有挂载命名空间之外运行；启用时保留已有环境参数。不自动回退
SSH，关闭能力不移除已有挂载。

文件传输和容量查询仍使用控制器 SSH 密钥及管理账户。新交互安装仅在 sudoers
列举 `stats`、`file-list`、`file-read`、`file-write`、`file-mkdir`、
`file-rename`、`file-delete`。旧 `mount-helper *` 规则须显式迁移，使用
`visudo -cf` 验证并预先核对主机密钥。该账户仍是可信特权身份，API 所有权不构成
直接 NFS/SSH 租户边界。迁移与故障语义见[共享存储](USAGE.zh-CN.md#配置共享空间)。
回滚旧 Agent 前必须移除新参数；文件专用 sudo 规则不会恢复旧 SSH 挂载变更。

将已登记的计算节点用作共享卷源时，先核对节点的 SSH 主机密钥与登记 ID，并在控制器运行
`ssh-keygen -lf /var/lib/xirang/ssh/id_ed25519.pub -E sha256` 取得公钥指纹。
升级源节点 Agent 后，在源节点的发布包解压目录运行：

```sh
sudo /usr/bin/python3 -I deploy/install/provision-file-access.py \
  --node-id "$NODE_ID" --ssh-user "$SSH_USER" --fingerprint "$CONTROLLER_FINGERPRINT" \
  < controller.pub
```

`SSH_USER` 为该节点已登记的非 root 管理账户，`controller.pub` 为控制器公钥。
工具核对本机节点 ID，安装仅可执行文件操作的 SSH 强制命令，并配置上列七项 sudo 操作。
其他密钥会保留；同一密钥已有不同权限时会报错。卷导出后，从控制器验证目录列表和容量。

## 服务检查

systemd：

```bash
sudo systemctl status xirangd
sudo systemctl status xirang-agent
sudo journalctl -u xirangd -u xirang-agent --since today
```

OpenRC：

```bash
sudo rc-service xirangd status
sudo rc-service xirang-agent status
```

只有控制节点需要运行 `xirangd`；被控节点只需要运行 `xirang-agent`。

## 常见问题

- **无法下载 Release**：检查到 GitHub Releases 的网络访问后重试。
- **没有匹配的资产**：确认 Release 同时包含
  `xirang-<版本>-linux-<amd64|arm64>.tar.gz` 和 `SHA256SUMS`。
- **网页无法访问**：检查 `xirangd` 状态、防火墙和输入的控制节点 IP。
- **节点无法接入**：检查 `8444`/`8844` 端口、系统时间和证书指纹。
- **时间同步失败**：检查 DNS、到 NTP 时间源的 UDP `123`，然后查看
  `timedatectl status` 或 `chronyc tracking`。绕过选项只用于离线暂存，不能作为
  集群的长期配置。
- **GPU 信息缺失**：先安装厂商驱动与管理工具，例如 NVIDIA 驱动提供的
  `nvidia-smi`；XIRANG 不会安装或替换 GPU 内核驱动。
