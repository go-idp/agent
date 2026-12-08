# TCP 隧道（TCP over WebSocket）

Agent 的 TCP 隧道让平台可以**不依赖 SSH**，通过 Agent 已建立的 WebSocket 通道，把远端主机可访问的
TCP 目标（典型是数据库端口）转发到平台侧，供「数据库 → Agent 隧道」连接方式使用。

> 一句话：`平台本地监听 127.0.0.1:random` ⇄ `Agent /tunnel` ⇄ `目标 host:port`。

## 端点与协议

- 路径：`/tunnel`（默认，可用 `tunnel_path` / `CAAS_TUNNEL_PATH` 修改）
- 认证：HTTP `Authorization: Basic base64(client_id:client_secret)`，在 WebSocket upgrade 前校验；
  未配置 `client_id/client_secret` 时 Agent **不会挂载** /tunnel（fail closed）。
- 目标：`X-Agent-Tunnel-Target: host:port`（放 header，避免内网地址进查询日志）
- 子协议：`Sec-WebSocket-Protocol: idp-tunnel.v1`（可选）

### 帧序列

```
client                                agent
  │  GET /tunnel (Basic, X-Agent-Tunnel-Target)  │
  │─────────────────────────────────────────────▶│
  │  101 Switching Protocols                     │
  │◀─────────────────────────────────────────────│
  │  text {"type":"ready"}                      │   ← 目标已连接
  │◀─────────────────────────────────────────────│
  │  binary <bytes>                             │
  │◀────────────────────────────────────────────▶│   双向透传原始字节
  │  text {"type":"fin"}                        │   ← 半关闭（close write）
  │  text {"type":"close","reason":"..."}       │   ← 关闭
  │─────────────────────────────────────────────▶│
```

失败时 Agent 在 upgrade 后回控制帧再关闭：

```json
{"type":"error","kind":"target_not_allowed","message":"target port 22 is not allowed"}
```

`kind` 取值（平台侧映射为 `egress_*` 错误）：

| kind | 含义 |
| --- | --- |
| `not_enabled` | Agent 未开启隧道（未配置凭据或显式禁用） |
| `unauthorized` | 认证失败（HTTP 401） |
| `target_not_allowed` | 目标端口/地址不在白名单 |
| `target_unreachable` | 连不上目标 |
| `too_many_connections` | 并发隧道超限 |
| `internal` | 其它错误 |

## Agent 配置

| 配置项 | 环境变量 | 默认 | 说明 |
| --- | --- | --- | --- |
| `is_tunnel_disabled` | `CAAS_DISABLE_TUNNEL` | `false` | 禁用隧道端点 |
| `tunnel_path` | `CAAS_TUNNEL_PATH` | `/tunnel` | WebSocket 路径 |
| `tunnel_allowed_ports` | `CAAS_TUNNEL_ALLOWED_PORTS` | `3306,5432,6379,27017,1433,1521` | 目标端口白名单（逗号分隔） |
| `tunnel_allowed_cidrs` | `CAAS_TUNNEL_ALLOWED_CIDRS` | 空（不限制，仅拦截保留地址） | 目标网段白名单（逗号分隔） |
| `tunnel_dial_timeout` | `CAAS_TUNNEL_DIAL_TIMEOUT` | `5` | 连目标超时（秒） |
| `tunnel_max_connections` | `CAAS_TUNNEL_MAX_CONNECTIONS` | `128` | 并发隧道上限 |

`GET /` 的返回新增 `capabilities`（含 `tunnel`）与 `state.tunnel` 计数：

```json
{
  "version": "1.16.0",
  "capabilities": ["exec", "files", "terminal", "tunnel"],
  "state": {
    "tunnel": {"total": 1, "active": 0, "rejected": 0, "bytes_in": 42, "bytes_out": 42}
  }
}
```

## 安全约束

- 默认**只放行数据库常用端口**；端口/网段白名单可在 Agent 侧收窄。
- 始终拒绝：未指定地址、链路本地（169.254.0.0/16）、组播/广播、云元数据地址 `169.254.169.254`。
- 先按字面量 IP 校验，拨通后再用**实际对端 IP** 校验一次，防止 DNS 解析绕过白名单。
- 每连接读上限 8MB、单连接写队列 128 条，队列满即断开（背压）。
- ⚠️ Agent 当前仅支持明文 `ws://`，隧道里是原始数据库协议（含口令）。生产环境请将 Agent 置于
  可信内网，或在 Agent 前加 TLS 网关后走 `wss://`。相对 SSH 隧道这是安全面收窄，请按需评估。

## 客户端（本仓库 client 包）

```go
conn, err := client.DialTunnel(ctx, &client.Config{
    Server:       "ws://10.0.0.10:8838",
    ClientID:     "...",
    ClientSecret: "...",
}, "10.0.0.20:3306")
if err != nil { /* *client.TunnelError 带 Kind */ }
defer conn.Close()

// conn 是 net.Conn：可直接套到 MySQL/Postgres 客户端，或给本地监听做端口转发。
```
