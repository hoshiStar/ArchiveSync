package tailscale

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

func trimSpace(s string) string { return strings.TrimSpace(s) }

// ExecError 是 CLI 非零退出 / 被信号终止时返回的错误，附带 stderr 文本。
type ExecError struct {
	Err    error
	Stderr string
}

func (e *ExecError) Error() string {
	return fmt.Sprintf("tailscale 执行失败: %v: %s", e.Err, e.Stderr)
}

func (e *ExecError) Unwrap() error { return e.Err }

// selfJSON 是 status --json 里 Self 节点中本包关心的字段子集。
type selfJSON struct {
	DNSName      string   `json:"DNSName"`
	HostName     string   `json:"HostName"`
	Online       *bool    `json:"Online"`
	TailscaleIPs []string `json:"TailscaleIPs"`
}

// statusJSON 是 `tailscale status --json` 中本包关心的字段的子集
// （字段名与 Tailscale 1.34+ 的 ipnstate.Status 对齐）。其余字段忽略；
// 任何字段缺失都按降级处理，不报错。
type statusJSON struct {
	BackendState   string    `json:"BackendState"`
	Self           *selfJSON `json:"Self"`
	Version        string    `json:"Version"`
	MagicDNSSuffix string    `json:"MagicDNSSuffix"`
}

// ParsedStatus 是解析后的最小结果。
type ParsedStatus struct {
	BackendState string
	MagicDNS     string
}

// ParseStatus 解析 status --json 输出。非 JSON 对象 / 顶层类型不对返回错误；
// 字段缺失不报错，由 mapBackendState 降级。
func ParseStatus(out []byte) (ParsedStatus, error) {
	out = bytes.TrimSpace(out)
	if len(out) == 0 {
		return ParsedStatus{}, errors.New("tailscale status 输出为空")
	}
	var st statusJSON
	if err := json.Unmarshal(out, &st); err != nil {
		return ParsedStatus{}, fmt.Errorf("tailscale status 输出不是合法 JSON: %w", err)
	}
	return ParsedStatus{
		BackendState: strings.TrimSpace(st.BackendState),
		MagicDNS:     magicDNSName(st.Self),
	}, nil
}

// magicDNSName 把 Self.DNSName 规范成 MagicDNS 名：去全部尾点、去空白、转小写。
// DNS 名大小写不敏感，Tailscale 实际返回小写；统一小写便于向导展示与比较。
// Self 缺失（未登录时 Tailscale 可能不给 Self）→ 空串。
func magicDNSName(self *selfJSON) string {
	if self == nil {
		return ""
	}
	name := strings.ToLower(strings.TrimSpace(self.DNSName))
	name = strings.TrimRight(name, ".")
	return name
}

// mapBackendState 把 BackendState + MagicDNS 名映射到五态枚举。
//
// BackendState 取值来自 Tailscale ipnstate（Running / NeedsLogin / Stopped / Starting /
// NoState 等）。Running 但拿不到 DNSName → DNSPending；其余非 Running 状态
// 一律按「节点离线」降级（Tailscale 未给出更细的公开语义）。
func mapBackendState(backendState, magicDNS string) Status {
	switch strings.TrimSpace(backendState) {
	case "Running":
		if magicDNS == "" {
			return StatusDNSPending
		}
		return StatusReady
	case "NeedsLogin", "NeedsMachineAuth":
		return StatusNotLoggedIn
	case "":
		return StatusNodeOffline
	default: // Stopped / Starting / NoState / 未知新值：降级为离线
		return StatusNodeOffline
	}
}
