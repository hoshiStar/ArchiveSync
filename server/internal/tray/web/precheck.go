package web

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// PrecheckErrorKind 是第 1 步失败的分类；向导页面据此给用户具体原因。
// 任务卡 P0-1.3 第 2 条：失败给具体原因（不可达 / 证书未信任 / 401）。
type PrecheckErrorKind string

const (
	// PrecheckUnreachable 连不上，或对端不是 ArchiveSync 服务端。
	PrecheckUnreachable PrecheckErrorKind = "unreachable"
	// PrecheckCert TLS 握手失败（自建 CA 未被系统信任是最常见原因）。
	PrecheckCert PrecheckErrorKind = "cert"
	// PrecheckAuth 配对码错误 / 过期 / 格式不对（HTTP 400/401/429）。
	PrecheckAuth PrecheckErrorKind = "auth"
	// PrecheckServer 服务端内部错误。
	PrecheckServer PrecheckErrorKind = "server"
)

// PrecheckError 携带分类与人话；Message 直接展示给用户。
type PrecheckError struct {
	Kind    PrecheckErrorKind
	Message string
	Err     error
}

func (e *PrecheckError) Error() string {
	if e.Err != nil {
		return e.Message + ": " + e.Err.Error()
	}
	return e.Message
}

func (e *PrecheckError) Unwrap() error { return e.Err }

func precheckErr(kind PrecheckErrorKind, msg string, err error) *PrecheckError {
	return &PrecheckError{Kind: kind, Message: msg, Err: err}
}

// PairResult 是第 1 步成功的产物：会话令牌在内存里由向导保存，
// 第 3 步提交直接复用（配对码是一次性的，不能重复 verify）。
type PairResult struct {
	BaseURL    string
	Token      string
	DeviceID   string
	DeviceName string
}

// precheckTimeout 覆盖 healthz 与 verify 两次请求；局域网自建足够。
const precheckTimeout = 10 * time.Second

// NormalizeBaseURL 规范化用户粘贴的服务器地址：去空白、去尾斜杠；
// 没写协议时按 https 补（自建服务端由 Caddy 终结 HTTPS，见设计文档 §2）。
func NormalizeBaseURL(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", errors.New("服务器地址不能为空")
	}
	if !strings.Contains(s, "://") {
		s = "https://" + s
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", fmt.Errorf("服务器地址不合法: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", errors.New("服务器地址只支持 http/https")
	}
	if u.Host == "" {
		return "", errors.New("服务器地址缺少主机名")
	}
	u.Path = ""
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), nil
}

// Precheck 完成第 1 步：GET /healthz 预检 → POST /api/v1/pairing/verify 换令牌。
// 两步都走传入的 httpClient（生产带 10 秒超时；测试注入替身）。
// 注意：verify 成功即核销一次性配对码，本函数不应被同一配对码重复调用。
func Precheck(ctx context.Context, httpClient *http.Client, baseURL, code, deviceName, platform, fingerprint string) (*PairResult, error) {
	base, err := NormalizeBaseURL(baseURL)
	if err != nil {
		return nil, precheckErr(PrecheckAuth, err.Error(), err)
	}
	if strings.TrimSpace(code) == "" {
		return nil, precheckErr(PrecheckAuth, "配对码不能为空", nil)
	}

	if httpClient == nil {
		httpClient = &http.Client{Timeout: precheckTimeout}
	}

	// 1. healthz 预检：先确认「这台机器上的确是 ArchiveSync 服务端」，
	// 再消耗一次性配对码——否则地址打错时白白烧掉一个码。
	if err := probeHealthz(ctx, httpClient, base); err != nil {
		return nil, err
	}

	// 2. 配对换令牌。
	res, err := verifyPairing(ctx, httpClient, base, code, deviceName, platform, fingerprint)
	if err != nil {
		return nil, err
	}
	res.BaseURL = base
	return res, nil
}

func probeHealthz(ctx context.Context, client *http.Client, base string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/healthz", nil)
	if err != nil {
		return precheckErr(PrecheckUnreachable, "服务端地址不合法", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return classifyTransport(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return precheckErr(PrecheckUnreachable,
			fmt.Sprintf("服务端不可达（/healthz 返回 HTTP %d）", resp.StatusCode), nil)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return precheckErr(PrecheckUnreachable, "读取 /healthz 响应失败", err)
	}
	var hs struct {
		Status string `json:"status"`
	}
	if json.Unmarshal(raw, &hs) != nil || hs.Status != "ok" {
		return precheckErr(PrecheckUnreachable, "该地址不是 ArchiveSync 服务端（/healthz 响应异常）", nil)
	}
	return nil
}

func verifyPairing(ctx context.Context, client *http.Client, base, code, deviceName, platform, fingerprint string) (*PairResult, error) {
	body := map[string]string{
		"code":               code,
		"device_name":        deviceName,
		"platform":           platform,
		"device_fingerprint": fingerprint,
	}
	raw, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/v1/pairing/verify", strings.NewReader(string(raw)))
	if err != nil {
		return nil, precheckErr(PrecheckUnreachable, "构造配对请求失败", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, classifyTransport(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))

	switch {
	case resp.StatusCode == http.StatusOK:
		var out struct {
			Token  string `json:"token"`
			Device struct {
				ID          string `json:"id"`
				DisplayName string `json:"display_name"`
			} `json:"device"`
		}
		if err := json.Unmarshal(data, &out); err != nil || out.Token == "" {
			return nil, precheckErr(PrecheckServer, "服务端响应异常（配对响应解析失败）", err)
		}
		return &PairResult{Token: out.Token, DeviceID: out.Device.ID, DeviceName: out.Device.DisplayName}, nil

	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusBadRequest:
		msg := serverMessage(data, "配对码错误或已过期，请在服务端重新生成后再试")
		return nil, precheckErr(PrecheckAuth, msg, nil)

	case resp.StatusCode == http.StatusTooManyRequests:
		return nil, precheckErr(PrecheckAuth, "配对尝试次数过多，请稍后再试", nil)

	default:
		return nil, precheckErr(PrecheckServer,
			fmt.Sprintf("服务端错误（HTTP %d）", resp.StatusCode), nil)
	}
}

// serverMessage 取契约错误体的 message 字段；取不到用 fallback。
func serverMessage(data []byte, fallback string) string {
	var eb struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(data, &eb) == nil && eb.Message != "" {
		return eb.Message
	}
	return fallback
}

// classifyTransport 把传输层错误分成「证书未信任」与「不可达」两类。
func classifyTransport(err error) *PrecheckError {
	if isCertError(err) {
		return precheckErr(PrecheckCert,
			"证书未信任：请先在系统里信任服务端证书（自建 CA 需手动信任），再重试", err)
	}
	return precheckErr(PrecheckUnreachable, "服务端不可达，请检查地址与网络", err)
}

func isCertError(err error) bool {
	if err == nil {
		return false
	}
	var (
		unknownAuthority x509.UnknownAuthorityError
		hostname         x509.HostnameError
		invalid          x509.CertificateInvalidError
	)
	if errors.As(err, &unknownAuthority) ||
		errors.As(err, &hostname) ||
		errors.As(err, &invalid) {
		return true
	}
	// TLS 层在部分版本会把 x509 错误包进不实现 error 的包装类型，
	// 这里用错误文本兑底：握手失败的信息里几乎必然带 certificate / x509。
	msg := err.Error()
	return strings.Contains(msg, "certificate") || strings.Contains(msg, "x509")
}
