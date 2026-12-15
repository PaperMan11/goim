# GoIM 服务端口总览

> 自动汇总自各服务 `etc/*.yaml` 配置文件，便于本地开发与部署时快速查阅。

## 端口分配一览

### API / 网关层

| 服务 | 配置文件 | HTTP/API 端口 | WebSocket 端口 | Prometheus 端口 |
|------|----------|--------------|----------------|-----------------|
| im-api | `im-api/etc/api.yml` | **18880** | - | 11010 |
| im-msggateway | `im-msggateway/etc/msggateway.yml` | - (RPC: 60001) | **50001** | 11030 |

### RPC 服务层

| 服务 | Etcd Key | gRPC 端口 (ListenOn) | Prometheus 端口 |
|------|----------|---------------------|-----------------|
| auth.rpc | `auth.rpc` | **18010** | 28010 |
| conversation.rpc | `conversation.rpc` | **18020** | 28020 |
| group.rpc | `group.rpc` | **18030** | 28030 |
| msg.rpc | `msg.rpc` | **18040** | 28040 |
| relation.rpc | `relation.rpc` | **18050** | 28050 |
| user.rpc | `user.rpc` | **18060** | 28060 |
| third.rpc | `third.rpc` | **18070** | 28070 |

### 后台任务服务（无对外端口）

| 服务 | 配置文件 | Prometheus 端口 | 说明 |
|------|----------|-----------------|------|
| im-cron | `im-cron/etc/cron.yml` | 11020 | 定时任务（消息/会话留存清理） |
| im-msgtransfer | `im-msgtransfer/etc/msgtransfer.yml` | 11040 | Kafka 消费者（通知消息持久化/推送分发；用户消息已改由 msg.rpc 同步提交） |
| im-push | `im-push/etc/push.yml` | 11050 | Kafka 消费者（在线推送/离线推送） |

## 端口规划规则

| 端口段 | 用途 |
|--------|------|
| 11000-11099 | API/网关层 Prometheus |
| 18000-18099 | RPC 服务 gRPC 端口 |
| 28000-28099 | RPC 服务 Prometheus |
| 50001 | WebSocket 长连接端口 |
| 60001 | msggateway gRPC（ListenOn） |
| 4317 / 16686 | 链路追踪：OTLP/gRPC 接收 / Jaeger UI（仅 `goim-deploy/docker-compose.ops.yml` 叠加时绑 `127.0.0.1`） |

## 链路追踪端点（Jaeger）

go-zero v1.10.2 的 tracing 由配置块 `Telemetry` 声明式开启（`ServiceConf.SetUp()` 内部调 `trace.StartAgent`），**不需要手写 interceptor**。

| 项 | 地址 | 说明 |
|----|------|------|
| OTLP/gRPC 接收 | `jaeger:4317`（容器网络）/ `127.0.0.1:4317`（宿主，仅 ops 叠加） | 各服务 `Telemetry.Endpoint`，由 `OTEL_ENDPOINT` 注入 |
| OTLP/HTTP 接收 | `4318` | 容器内可用，默认不发布 |
| Jaeger UI | `127.0.0.1:16686`（仅 ops 叠加） | 只走 SSH 隧道，未对公网开放 |
| 存储 | 内存（`SPAN_STORAGE_TYPE=memory`，`JAEGER_MEMORY_MAX_TRACES` 默认 5000） | 重启即丢，超限淘汰最旧 |

**已接入 `Telemetry` 的服务与采样率**（12 个进程全部接入，`service.name` 与既有 `Name` 一致，全局唯一）：

| 服务 | 配置文件 | service.name | 生产采样（环境变量） | 本地默认 |
|------|----------|--------------|----------------------|----------|
| im-api | `im-api/etc/api.yml` | im-api | `OTEL_SAMPLER_ENTRY`（0.1） | 1.0 |
| im-msggateway | `im-msggateway/etc/msggateway.yml` | im-msggateway | `OTEL_SAMPLER_GATEWAY`（0.05） | 1.0 |
| msg.rpc | `im-rpc/msg/etc/msg.yaml` | msg.rpc | `OTEL_SAMPLER_RPC`（1.0） | 1.0 |
| auth / conversation / group / relation / user / third RPC | `im-rpc/*/etc/*.yaml` | `<域>.rpc` | `OTEL_SAMPLER_RPC`（1.0） | 1.0 |
| im-msgtransfer / im-push / im-cron | 各自 `etc/*.yml` | 同名 | `OTEL_SAMPLER_RPC`（1.0） | 1.0 |

> 生产环境容器内的 `Telemetry.Endpoint` 与 `Sampler` 由 `goim-deploy` 的 tpl + `OTEL_ENDPOINT` / `OTEL_SAMPLER_*` 注入；本地 etc 固定为 `127.0.0.1:4317` + 1.0，未起 Jaeger 时不阻塞启动，只打印 `[otel]` 导出失败日志。
> WS 网关的消息级 span 另由 `WsServer.MsgTraceSample`（`WS_MSG_TRACE_SAMPLE`，默认 0=关闭）控制，连接级事件（握手/鉴权/上线/断连/心跳超时）始终按 `Telemetry.Sampler` 采样。

## 中间件依赖

| 中间件 | 地址 |
|--------|------|
| Redis | 127.0.0.1:6379 |
| MongoDB | 127.0.0.1:27017 |
| Etcd | 127.0.0.1:2379 |
| Kafka | 127.0.0.1:9092 |
| RustFS (S3 对象存储) | 127.0.0.1:9000（third.rpc 配置项 `RustFS.Endpoint`） |

## Kafka Topic 一览

| Topic | 生产者 | 消费者 |
|-------|--------|--------|
| msg-transfer-topic | msg.rpc（通知消息、typing 等非持久化消息） | im-msgtransfer |
| msg-persist-topic | im-msgtransfer | im-msgtransfer |
| msg-push-topic | msg.rpc（用户消息，落库后携带 seq 投递）、im-msgtransfer（通知消息） | im-push |
| msg-offline-push-topic | im-msgtransfer | im-push |
