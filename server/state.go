package server

import "github.com/go-zoox/core-utils/safe"

// State 是 Agent 的运行态（GET / 会原样返回，供平台/排障查看）
type State struct {
	Command CommandState `json:"command"`
	Tunnel  TunnelState  `json:"tunnel"`
}

// CommandState 命令执行的计数
type CommandState struct {
	Total     *safe.Int `json:"total"`
	Running   *safe.Int `json:"running"`
	Cancelled *safe.Int `json:"cancelled"`
	Error     *safe.Int `json:"error"`
	Completed *safe.Int `json:"completed"`
}

// TunnelState 隧道的计数（V1 只统计，不做限流以外的调度）
type TunnelState struct {
	Total    *safe.Int   `json:"total"`
	Active   *safe.Int   `json:"active"`
	Rejected *safe.Int   `json:"rejected"`
	BytesIn  *safe.Int64 `json:"bytes_in"`
	BytesOut *safe.Int64 `json:"bytes_out"`
}

var state = &State{
	Command: CommandState{
		Total:     safe.NewInt(),
		Running:   safe.NewInt(),
		Cancelled: safe.NewInt(),
		Error:     safe.NewInt(),
		Completed: safe.NewInt(),
	},
	Tunnel: TunnelState{
		Total:    safe.NewInt(),
		Active:   safe.NewInt(),
		Rejected: safe.NewInt(),
		BytesIn:  safe.NewInt64(),
		BytesOut: safe.NewInt64(),
	},
}
