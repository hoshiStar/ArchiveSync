package web

import (
	"crypto/rand"
	"fmt"
	"regexp"
)

// uuidPattern 是标准 UUID 形状（8-4-4-4-12）。
var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// NewUUIDv4 生成 RFC 4122 v4 UUID（crypto/rand，无第三方依赖）。
// 远端目录 ID 与向导 target ID 都用它：agent 侧生成，服务端按同 ID 幂等。
func NewUUIDv4() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand 失败属系统级故障（熵源不可用），继续运行只会产生
		// 可预测的 ID，直接 panic 比静默降级安全。
		panic(fmt.Errorf("读取随机数失败，无法生成 UUID: %w", err))
	}
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // variant 10xx
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// validateUUIDv4 校验 UUID 形状与版本号（测试用，也可用于防御性检查）。
func validateUUIDv4(s string) error {
	if !uuidPattern.MatchString(s) {
		return fmt.Errorf("不是合法 UUID: %s", s)
	}
	if s[14] != '4' {
		return fmt.Errorf("不是 v4 UUID（version 位 = %c）: %s", s[14], s)
	}
	switch s[19] {
	case '8', '9', 'a', 'b':
	default:
		return fmt.Errorf("不是 v4 UUID（variant 位 = %c）: %s", s[19], s)
	}
	return nil
}
