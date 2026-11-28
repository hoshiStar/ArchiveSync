package tailscale

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

// probeTimeout 是单次 healthz 探活的超时；MagicDNS 解析 + TLS 握手在内。
const probeTimeout = 5 * time.Second

// NewProbeClient 返回生产用探活客户端：Transport 加固沿用 internal/agent/client.go
// 的做法——强制 HTTP/1.1（TLSNextProto 置空 map）、固定 tcp4、关闭长连接。
// 不做任何证书跳过：证书错误必须如实报给用户（任务卡：证书错误时失败原因带「证书」线索）。
func NewProbeClient() *http.Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}
	tr := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return dialer.DialContext(ctx, "tcp4", addr)
		},
		DisableKeepAlives:     true,
		TLSHandshakeTimeout:   5 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		TLSNextProto:          map[string]func(string, *tls.Conn) http.RoundTripper{},
	}
	return &http.Client{Timeout: probeTimeout, Transport: tr}
}

// Probe 对 https://<magicDNS>:<port>/healthz 发一次 GET。
// 任何结果都封装进 ProbeResult，不返回 error；失败细节看 Err / HTTPCode。
// timeout <=0 时取 probeTimeout。client 为 nil 时用 NewProbeClient()。
func Probe(ctx context.Context, client *http.Client, magicDNS string, port int, timeout time.Duration) ProbeResult {
	url := fmt.Sprintf("https://%s:%d/healthz", magicDNS, port)
	res := ProbeResult{URL: url}
	if ctx == nil {
		ctx = context.Background()
	}
	if timeout <= 0 {
		timeout = probeTimeout
	}
	// 探活不接受无超时的上下文：调用方传了 background 也要能按时返回。
	pctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(pctx, http.MethodGet, url, nil)
	if err != nil {
		res.Err = fmt.Errorf("构造探活请求失败: %w", err)
		return res
	}
	c := client
	if c == nil {
		c = NewProbeClient()
	}
	resp, err := c.Do(req)
	if err != nil {
		res.Err = err
		return res
	}
	defer resp.Body.Close()
	res.HTTPCode = resp.StatusCode
	raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return res
	}
	if rerr != nil {
		res.Err = fmt.Errorf("读取 /healthz 响应失败: %w", rerr)
		return res
	}
	var hs struct {
		Status string `json:"status"`
	}
	if json.Unmarshal(raw, &hs) != nil || hs.Status != "ok" {
		res.Err = errors.New("该地址不是 ArchiveSync 服务端（/healthz 响应异常）")
		return res
	}
	res.OK = true
	return res
}

// isCertError 判断传输层错误是否为证书类（未信任 / 名称不匹配 / 证书无效）。
// 与 internal/tray/web/precheck.go 的 isCertError 同源逻辑；本包不导入 tray/web
// （纯检测包，避免把向导的依赖拖进来）。
func isCertError(err error) bool {
	if err == nil {
		return false
	}
	var (
		unknownAuthority x509.UnknownAuthorityError
		hostname         x509.HostnameError
		certInvalid      x509.CertificateInvalidError
	)
	if errors.As(err, &unknownAuthority) || errors.As(err, &hostname) || errors.As(err, &certInvalid) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "certificate") || strings.Contains(msg, "x509")
}
