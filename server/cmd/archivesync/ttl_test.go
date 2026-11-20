package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestParseDurationSettingAcceptsSeconds 是纯数字写法的锚点测试。
//
// 运维拿到默认值后最自然的做法是照抄 2592000（30 天的秒数）。若哪天有人把
// 「纯数字按秒」改成「按纳秒」（time.Duration 的 JSON 惯例），这条立刻红。
func TestParseDurationSettingAcceptsSeconds(t *testing.T) {
	got, err := parseDurationSetting("2592000")
	if err != nil {
		t.Fatalf("纯秒数 2592000 解析失败: %v", err)
	}
	if got != 30*24*time.Hour {
		t.Fatalf("2592000 = %s，期望 720h0m0s（30 天）", got)
	}
}

// TestParseDurationSettingAcceptsUnitForm 验证带单位写法（720h / 30m / 90s）。
func TestParseDurationSettingAcceptsUnitForm(t *testing.T) {
	cases := []struct {
		in   string
		want time.Duration
	}{
		{"720h", 720 * time.Hour},
		{"30m", 30 * time.Minute},
		{"90s", 90 * time.Second},
		{"  1h30m ", 90 * time.Minute}, // 首尾空白应被忽略
	}
	for _, c := range cases {
		got, err := parseDurationSetting(c.in)
		if err != nil {
			t.Fatalf("parseDurationSetting(%q) 失败: %v", c.in, err)
		}
		if got != c.want {
			t.Errorf("parseDurationSetting(%q) = %s，期望 %s", c.in, got, c.want)
		}
	}
}

// TestParseDurationSettingRejectsBadValues 验证非法值一律报错：
// 空串、非数字、负数、0、超过 100 年上限。这些值由 loadConfig 拒绝启动。
func TestParseDurationSettingRejectsBadValues(t *testing.T) {
	cases := []string{
		"",
		"   ",
		"abc",
		"720 h", // 单位和数字之间有空格，ParseDuration 不认
		"-100h", // 负数
		"-60",   // 负秒数
		"0",     // 零
		"0s",    // 零（带单位）
	}
	for _, c := range cases {
		if _, err := parseDurationSetting(c); err == nil {
			t.Errorf("parseDurationSetting(%q) 竟然通过了，应报错", c)
		}
	}

	// 超上限：100 年 + 1 秒（纯秒数走乘法前的上限检查）。
	overMax := int64(maxTokenTTL/time.Second) + 1
	if _, err := parseDurationSetting(strings.TrimSpace(itoa(overMax))); err == nil {
		t.Errorf("超过上限 %s 的秒数竟然通过了", maxTokenTTL)
	}
	// 带单位写法超上限。上限是 100 年 = 876000h，超 1 小时就该报错。
	if _, err := parseDurationSetting("876001h"); err == nil {
		t.Errorf("876001h 超过上限 %s 竟然通过了", maxTokenTTL)
	}
	// 边界内恰好 100 年应被接受。
	if _, err := parseDurationSetting("876000h"); err != nil {
		t.Errorf("876000h（恰好 100 年）不应报错，实际: %v", err)
	}
}

// itoa 是测试里的最小整数转字符串（避免为一条断言引入 strconv 别名冲突）。
func itoa(n int64) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

// TestDurationSettingUnmarshalJSON 验证配置文件里三种写法都被接受，
// 且未出现的字段保持零值（IsSet=false），空串被拒绝。
func TestDurationSettingUnmarshalJSON(t *testing.T) {
	// 字符串带单位。
	var d durationSetting
	if err := json.Unmarshal([]byte(`"720h"`), &d); err != nil {
		t.Fatalf(`"720h" 反序列化失败: %v`, err)
	}
	if !d.IsSet() || d.Duration() != 720*time.Hour {
		t.Fatalf(`"720h" 解析结果 set=%v value=%s，期望 true/720h0m0s`, d.IsSet(), d.Duration())
	}

	// 字符串纯数字按秒。
	d = durationSetting{}
	if err := json.Unmarshal([]byte(`"2592000"`), &d); err != nil {
		t.Fatalf(`"2592000" 反序列化失败: %v`, err)
	}
	if d.Duration() != 30*24*time.Hour {
		t.Fatalf(`"2592000" = %s，期望 720h0m0s`, d.Duration())
	}

	// 裸数字。
	d = durationSetting{}
	if err := json.Unmarshal([]byte(`2592000`), &d); err != nil {
		t.Fatalf("裸数字反序列化失败: %v", err)
	}
	if d.Duration() != 30*24*time.Hour {
		t.Fatalf("裸数字 2592000 = %s，期望 720h0m0s", d.Duration())
	}

	// 空串必须报错：静默当默认值会让「我以为配了」查不出来。
	d = durationSetting{}
	if err := json.Unmarshal([]byte(`""`), &d); err == nil {
		t.Fatal("空串竟然被接受了，应报错")
	}

	// JSON null 实测行为：UnmarshalJSON 会收到字面量 "null"（encoding/json
	// 不为 null 跳过自定义 UnmarshalJSON），parseDurationSetting("null") 报错。
	// 这与「写了空串视为非法」的政策一致：写了 key 没写值就该失败，
	// 不能静默当默认值——否则「我以为配了」变成一条查不出的错。
	d = durationSetting{}
	if err := json.Unmarshal([]byte(`null`), &d); err == nil {
		t.Fatal(`token_ttl 写成 null 竟然被接受了，应报错拒绝`)
	}
}

// TestLoadConfigTokenTTLPriority 端到端验证优先级：命令行 > 环境变量 > 配置文件 > 默认。
//
// 这是墨渊在 thread seq2 里点名要的验收路径：三种来源都要真测，
// 不只测解析函数。配置文件不存在（纯环境变量部署）也覆盖在内。
func TestLoadConfigTokenTTLPriority(t *testing.T) {
	clearConfigEnv(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "archivesync.json")
	writeFile(t, path, []byte(`{"token_ttl":"168h"}`))

	// 1) 只有配置文件。
	withArgs(t, "-config", path)
	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig 失败: %v", err)
	}
	if cfg.TokenTTL.Duration() != 168*time.Hour {
		t.Fatalf("配置文件 token_ttl 未生效: %s，期望 168h0m0s", cfg.TokenTTL.Duration())
	}

	// 2) 环境变量覆盖配置文件（纯秒数写法）。
	os.Setenv(envTokenTTL, "3600")
	cfg, err = loadConfig()
	if err != nil {
		t.Fatalf("loadConfig 失败: %v", err)
	}
	if cfg.TokenTTL.Duration() != time.Hour {
		t.Fatalf("环境变量 %s 未覆盖配置文件: %s，期望 1h0m0s", envTokenTTL, cfg.TokenTTL.Duration())
	}

	// 3) 命令行覆盖环境变量（带单位写法）。
	withArgs(t, "-config", path, "-token-ttl", "24h")
	cfg, err = loadConfig()
	if err != nil {
		t.Fatalf("loadConfig 失败: %v", err)
	}
	if cfg.TokenTTL.Duration() != 24*time.Hour {
		t.Fatalf("命令行 -token-ttl 未覆盖环境变量: %s，期望 24h0m0s", cfg.TokenTTL.Duration())
	}

	// 4) 什么都不配 → 默认 30 天。Chdir 进空目录，避免读到前面的配置文件。
	clearConfigEnv(t)
	withArgs(t)
	t.Chdir(t.TempDir())
	cfg, err = loadConfig()
	if err != nil {
		t.Fatalf("loadConfig 失败: %v", err)
	}
	if cfg.TokenTTL.Duration() != defaultTokenTTL {
		t.Fatalf("默认 TokenTTL = %s，期望 %s（30 天）", cfg.TokenTTL.Duration(), defaultTokenTTL)
	}
}

// TestLoadConfigRejectsBadTokenTTL 验证非法 TTL 拒绝启动，且三种来源的报错都要真实存在。
func TestLoadConfigRejectsBadTokenTTL(t *testing.T) {
	dir := t.TempDir()

	// 环境变量：0、负数、垃圾串。
	for _, v := range []string{"0", "-3600", "garbage"} {
		clearConfigEnv(t)
		os.Setenv(envTokenTTL, v)
		withArgs(t, "-data-dir", filepath.Join(dir, "d"))
		if _, err := loadConfig(); err == nil {
			t.Errorf("环境变量 %s=%q 竟然被接受了，应拒绝启动", envTokenTTL, v)
		}
	}

	// 命令行：0、负数。
	for _, v := range []string{"0", "-1h"} {
		clearConfigEnv(t)
		withArgs(t, "-data-dir", filepath.Join(dir, "d"), "-token-ttl", v)
		if _, err := loadConfig(); err == nil {
			t.Errorf("-token-ttl %q 竟然被接受了，应拒绝启动", v)
		}
	}

	// 配置文件：空串（UnmarshalJSON 直接报错）与负数。
	clearConfigEnv(t)
	path := filepath.Join(dir, "bad.json")
	writeFile(t, path, []byte(`{"token_ttl":""}`))
	withArgs(t, "-config", path)
	if _, err := loadConfig(); err == nil {
		t.Fatal(`配置文件 token_ttl="" 竟然被接受了，应拒绝启动`)
	}

	clearConfigEnv(t)
	writeFile(t, path, []byte(`{"token_ttl":-720h}`))
	withArgs(t, "-config", path)
	if _, err := loadConfig(); err == nil {
		t.Fatal("配置文件 token_ttl=-720h 竟然被接受了，应拒绝启动")
	}
}
