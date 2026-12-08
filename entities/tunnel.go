package entities

// Tunnel 是「TCP over WebSocket」的隧道协议常量。
//
// 设计要点：
//   - 一条 TCP 连接对应一条 WebSocket 连接（V1 不做多路复用）；
//   - 目标地址通过握手 header 传递（X-Agent-Tunnel-Target: host:port），不进 URL/日志；
//   - 握手完成后，服务端先回一条 text 控制帧（ready / error），之后数据一律用 binary 帧；
//   - 关闭用 text 控制帧（fin / close）表达，WebSocket 自身 close 也视为关闭。
const (
	// TunnelTargetHeader 握手时携带目标地址（host:port）的 header
	TunnelTargetHeader = "X-Agent-Tunnel-Target"
	// TunnelProtocol 可选的子协议名（V1 不强制校验，仅用于标识）
	TunnelProtocol = "idp-tunnel.v1"
)

// Tunnel 控制帧的 type 取值
const (
	// TunnelMessageReady 服务端已连上目标，客户端可以开始发数据
	TunnelMessageReady = "ready"
	// TunnelMessageError 握手失败（附带 kind/message）
	TunnelMessageError = "error"
	// TunnelMessageFin 一端已结束发送（半关闭）
	TunnelMessageFin = "fin"
	// TunnelMessageClose 主动关闭（附带 reason）
	TunnelMessageClose = "close"
)

// Tunnel 错误分类（客户端/平台据此区分「升级 Agent」「改白名单」「查目标库」）
const (
	// TunnelErrorNotEnabled 该 Agent 未启用隧道能力
	TunnelErrorNotEnabled = "not_enabled"
	// TunnelErrorUnauthorized 认证失败
	TunnelErrorUnauthorized = "unauthorized"
	// TunnelErrorTargetNotAllowed 目标地址不在白名单内（含端口/网段/保留地址）
	TunnelErrorTargetNotAllowed = "target_not_allowed"
	// TunnelErrorTargetUnreachable Agent 到目标不可达
	TunnelErrorTargetUnreachable = "target_unreachable"
	// TunnelErrorTooManyConnections 并发隧道数超过上限
	TunnelErrorTooManyConnections = "too_many_connections"
	// TunnelErrorInternal Agent 内部错误
	TunnelErrorInternal = "internal"
)

// TunnelMessage 是隧道握手/控制阶段的 JSON 文本帧
type TunnelMessage struct {
	Type    string `json:"type"`
	Kind    string `json:"kind,omitempty"`
	Message string `json:"message,omitempty"`
	Reason  string `json:"reason,omitempty"`
}
