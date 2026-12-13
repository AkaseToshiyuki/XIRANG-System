# XIRANG 接口

[English](README.md) | [简体中文](README.zh-CN.md)

[HTTP API](openapi/xirang-v1.yaml) 描述控制台和命令行接口。[Agent RPC](proto/xirang/v1/agent.proto) 描述节点注册后的控制流。源代码包含 `gen/xirang/v1` 下的 Go 绑定。修改协议后用 `make generate` 重新生成，再用 `make contract-check` 编译描述文件。

1. 通过集群 CA 验证 HTTPS 连接。使用支持的认证请求头，不要把凭据放在 URL、请求 ID 或任务脚本中。
2. 查询当前账户可见的软件，选定版本，按[并行作业手册](../docs/user/PARALLEL.zh-CN.md)准备脚本。通过 `POST /api/v1/jobs/script` 提交并保持请求 ID 稳定。保存回执和子作业标识。
3. 使用提交账户查看作业状态。网络中断后重连事件流并读取最新快照。收到请求回执后还要等待终态。联合计算应逐个检查成员与输出。
4. Agent 在本机生成密钥，提交证书签名请求。地址变化时保留节点身份。启用可选遥测、实时日志或指定启动器前先核对协商能力。
