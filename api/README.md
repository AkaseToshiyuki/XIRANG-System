# XIRANG interfaces

[English](README.md) | [简体中文](README.zh-CN.md)

[HTTP API](openapi/xirang-v1.yaml) covers the console and CLI. [Agent RPC](proto/xirang/v1/agent.proto) describes the enrolled control stream. Generated Go bindings in `gen/xirang/v1` ship with the source. Use `make generate` after changing the protocol and `make contract-check` to compile the descriptor.

1. Use HTTPS with the cluster CA. Send credentials in the supported authentication header. Keep them out of URLs, request IDs and scripts.
2. Query software visible to the caller, select the published version and prepare the [job script](../docs/user/PARALLEL.md). Submit to `POST /api/v1/jobs/script` with a stable request ID. Keep the receipt, including child IDs.
3. Read job state under the submitting identity. Reconnect to the event stream after a network interruption and retrieve the current snapshot. A transport acknowledgment alone cannot establish completion. For distributed jobs inspect each member and its output.
4. Agents create keys locally and enroll using a certificate signing request. Preserve node identity when endpoints change. Negotiate capabilities before relying on optional telemetry, streamed logs or a particular launcher.
