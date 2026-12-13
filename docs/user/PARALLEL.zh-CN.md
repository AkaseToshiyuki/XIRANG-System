# 从软件库提交作业和跨机 MPI

[English](PARALLEL.md) | [简体中文](PARALLEL.zh-CN.md) · [操作手册](FIELD_GUIDE.zh-CN.md) · [脚本完整参考](USAGE.zh-CN.md)

## 先决定如何提供程序

- 已经编译好时，管理员把版本化的 Linux 64 位 ELF 程序放入 Build。在源端执行 `sha256sum`，记录摘要。通过“从 Build 注册”填写相对路径、名称、版本、架构和运行要求，选择已挂载 Build 的就绪计算节点。按实际依赖核对动态加载器和 MPI ABI。
- 需要从源构建时，在高级构建中选就绪的构建节点、工具链、目标架构、源码与输出。跨架构时先配置交叉工具链。每行按命令及独立参数填写。管道和重定向不会自动变成 shell 操作。查看构建输出、发布摘要和运行范围后再提交。
- 在软件库选定版本并创建作业。以下示例将 `solver` 替换成已发布的选择器。只填名称时，各节点可能选取最近映射的兼容版本。复现运行应保存准确版本、归档摘要和输入清单。

## 单任务、数组和文件清单

```text
application = solver
cpu = 2
memory = 1G
timeout = 10m
arg = input.dat
```

`arg` 每行传一个参数。示例要求程序能找到 `input.dat`，生产任务请改用程序可读的实际输入。提交前预览资源和节点，确认最长时长、工作目录和输出不会覆盖已有结果。

运行四个独立参数时，在单节点脚本追加 `array = 0-3` 和 `batch_concurrency = 2`。按输入文件拆分时改用下列脚本，替换共享卷 ID 和相对路径。一个输入一行。程序要求参数名时增加 `batch_arg`，如 `batch_arg = -i`。

```text
application = solver
cpu = 2
memory = 1G
batch_space = YOUR_SPACE_ID
batch_file = YOUR_USERNAME/inputs.txt
batch_nodes = 2
batch_concurrency = 2
```

文件清单和数组互斥。清单生成独立的单节点子作业，`batch_nodes` 为 1–128，`batch_concurrency` 为 1–1000，实际还要满足组、队列和容量限制。每项使用不同输出名。在请求结果不确定时，先查作业记录。通过接口重试应保留同一请求 ID 和完全相同的脚本。改动内容须使用新 ID。

## 两节点四进程

```text
application = solver
cpu = 4
memory = 2G
nodes = 2
tasks_per_node = 2
launcher = openmpi
env.OMP_NUM_THREADS = 2
timeout = 15m
```

上例每台 4 核、2 GiB，每台两个 rank，合计 8 核、4 GiB 和四个 rank。每个进程的两条 OpenMP 线程需由程序支持。`native` 适合读取 rank 等环境变量的独立进程。需要 MPI 通信时提交应用本身，避免再套一层 `mpirun`。多个节点全部准备好后才开始执行。任一节点失败时检查所有成员的退出码及两路日志。

1. 两端运行 `mpirun.openmpi --version` 并检查 `/usr/bin/orted`。默认适配器需要 Open MPI 4 和 ORTE。在 apt 系统有合适候选且尚未安装时，安装器只补 `openmpi-bin`，保留已有运行时。`--skip-dependencies` 或 `/etc/xirang/skip-mpi-packages` 可跳过，编译头文件另装在构建机。
2. 核对两端的启动器能力、运行库、节点间双向 IPv4 及临时 TCP 通信。已安装 MPICH 时还需 PMIx 和 CH4/UCX。站点可在 Agent 层配置 `XIRANG_MPI_OPENMPI_BACKEND` 或 `XIRANG_MPI_MPICH_BACKEND` 绝对路径，并通过能力探测。
3. 用小输入先跑单节点，再跑两节点。确认 rank 0–3 都有结果，两台各两个进程。若程序对 `rank + 1` 求和，四个进程都应得到 10。核对每个进程实际掩码，CPU 时间配额不保证可见核数相同。非 SMT 虚拟机尤其需要确认。跨机还应核对实际连接和传输字节。
4. 如果长时间排队，依次检查同一版本可运行的节点数、启动器、每台资源、网络、组和排空状态。若刚启动就失败，检查加载错误、共享输入、权限和对端错误。取消后等待每个成员回报终态，确认资源回收，再决定是否重新提交。
