package server

import "time"

// 隧道默认值（可通过配置/环境变量覆盖）
const (
	// DefaultTunnelPath 隧道 WebSocket 路径
	DefaultTunnelPath = "/tunnel"
	// DefaultTunnelDialTimeout 连目标库的超时（秒）
	DefaultTunnelDialTimeout int64 = 5
	// DefaultTunnelMaxConnections 单 Agent 并发隧道数上限
	DefaultTunnelMaxConnections int64 = 128
)

// DefaultTunnelAllowedPorts 隧道默认放行的目标端口（常见数据库端口）。
var DefaultTunnelAllowedPorts = []int{3306, 5432, 6379, 27017, 1433, 1521}

// Config is the configuration of caas server
type Config struct {
	Port int64 `config:"port,default=8838"`
	//
	Path string `config:"path"`
	//
	Shell       string            `config:"shell"`
	Environment map[string]string `config:"environment"`
	Timeout     int64             `config:"timeout"`
	// Auth
	ClientID     string `config:"client_id"`
	ClientSecret string `config:"client_secret"`
	AuthService  string `config:"auth_service"`
	//
	MetadataDir string `config:"metadatadir"`
	//
	WorkDir string `config:"workdir"`
	//
	IsCommandCancelOnCloseDisabled bool `config:"is_command_cancel_on_close_disabled"`
	//
	IsCleanWorkDirEnabled bool `config:"is_clean_workdir_enabled"`
	//
	IsCleanMetadataDirEnabled bool `config:"is_clean_metadatadir_enabled"`

	// Terminal
	TerminalPath        string `config:"terminal_path,default=/terminal"`
	TerminalShell       string `config:"terminal_shell"`
	TerminalUser        string `config:"terminal_user"`
	TerminalDriver      string `config:"terminal_driver"`
	TerminalDriverImage string `config:"terminal_driver_image"`
	TerminalInitCommand string `config:"terminal_init_command"`
	//
	TerminalRelay string `config:"terminal_relay"`

	// Tunnel (TCP over WebSocket)
	// 是否禁用隧道端点（默认启用；未配置 client_id/client_secret 时无论开关如何都不会挂载）
	IsTunnelDisabled bool `config:"is_tunnel_disabled"`
	// 隧道 WebSocket 路径
	TunnelPath string `config:"tunnel_path"`
	// 允许访问的目标端口（为空用 DefaultTunnelAllowedPorts）
	TunnelAllowedPorts []int `config:"tunnel_allowed_ports"`
	// 允许访问的目标网段（CIDR，为空表示不额外限制；保留地址/链路本地地址始终拒绝）
	TunnelAllowedCIDRs []string `config:"tunnel_allowed_cidrs"`
	// 连目标库超时（秒）
	TunnelDialTimeout int64 `config:"tunnel_dial_timeout"`
	// 并发隧道数上限
	TunnelMaxConnections int64 `config:"tunnel_max_connections"`

	//
	IsAutoReport bool `config:"is_auto_report"`
	//
	allowReportFunc func(script string, environment map[string]string) bool
}

// SetAllowReportFunc 设置命令上报白名单函数
func (c *Config) SetAllowReportFunc(f func(script string, environment map[string]string) bool) {
	c.allowReportFunc = f
}

// TunnelDialTimeoutDuration 返回连目标库的超时时间
func (c *Config) TunnelDialTimeoutDuration() time.Duration {
	timeout := c.TunnelDialTimeout
	if timeout <= 0 {
		timeout = DefaultTunnelDialTimeout
	}

	return time.Duration(timeout) * time.Second
}

// TunnelMaxConnectionsOrDefault 返回并发隧道数上限
func (c *Config) TunnelMaxConnectionsOrDefault() int64 {
	if c.TunnelMaxConnections <= 0 {
		return DefaultTunnelMaxConnections
	}

	return c.TunnelMaxConnections
}

// IsTunnelPortAllowed 判断目标端口是否放行
func (c *Config) IsTunnelPortAllowed(port int) bool {
	ports := c.TunnelAllowedPorts
	if len(ports) == 0 {
		ports = DefaultTunnelAllowedPorts
	}

	for _, p := range ports {
		if p == port {
			return true
		}
	}

	return false
}
