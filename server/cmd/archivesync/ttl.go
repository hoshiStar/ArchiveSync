package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// durationSetting 是配置里「时长」类字段的 JSON 载体。
//
// 单独抽一个类型是因为 time.Duration 只认 JSON 数字（纳秒），而运维真正会写的
// 是 `"720h"` 或 `"2592000"`（秒）。两种都要认，所以自己实现 UnmarshalJSON。
//
// set 记录「配置文件里到底有没有写这个字段」：没写就用默认值或环境变量，
// 写了空串则视为非法——静默把空串当默认值会让「我以为配了」变成一条查不出来的错。
type durationSetting struct {
	value time.Duration
	set   bool
}

// UnmarshalJSON 接受 `"720h"`、`"2592000"`、`2592000` 三种写法。
func (d *durationSetting) UnmarshalJSON(body []byte) error {
	body = bytes.TrimSpace(body)
	if len(body) == 0 {
		return fmt.Errorf("时长不能为空")
	}

	raw := string(body)
	if body[0] == '"' {
		var s string
		if err := json.Unmarshal(body, &s); err != nil {
			return err
		}
		raw = s
	}

	parsed, err := parseDurationSetting(raw)
	if err != nil {
		return err
	}
	d.value = parsed
	d.set = true
	return nil
}

// Duration 返回已解析的时长。未设置时返回零值。
func (d durationSetting) Duration() time.Duration { return d.value }

// IsSet 报告这个字段是否被显式配置过。
func (d durationSetting) IsSet() bool { return d.set }

// String 便于日志与错误信息直接打印。
func (d durationSetting) String() string {
	if !d.set {
		return ""
	}
	return d.value.String()
}

// parseDurationSetting 解析一个时长配置值。
//
// 规则（三种配置来源共用同一套，避免「环境变量能写 720h、命令行不认」这类差异）：
//   - 带单位（h/m/s/ms/us/ns）：走 time.ParseDuration，例如 `720h`、`30m`。
//   - 纯数字：按**秒**解释，例如 `2592000` 等于 30 天。
//     按秒而不是按纳秒，是因为运维拿到默认值 2592000 秒后最自然的写法就是它本身。
//   - 其它（空串、负数、0、超过 maxTokenTTL）：一律报错，由调用方拒绝启动。
func parseDurationSetting(raw string) (time.Duration, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, fmt.Errorf("时长不能为空")
	}

	var d time.Duration
	if secs, err := strconv.ParseInt(s, 10, 64); err == nil {
		// 纯数字按秒。先判上限再乘，避免秒数过大时 time.Second 乘法溢出成负数。
		if secs <= 0 {
			return 0, fmt.Errorf("时长必须大于 0，当前为 %s 秒", s)
		}
		if secs > int64(maxTokenTTL/time.Second) {
			return 0, fmt.Errorf("时长超出上限 %s，当前为 %s 秒", maxTokenTTL, s)
		}
		d = time.Duration(secs) * time.Second
	} else {
		parsed, perr := time.ParseDuration(s)
		if perr != nil {
			return 0, fmt.Errorf("无法解析时长 %q：请写成 720h 这样的带单位形式，或纯秒数 2592000", s)
		}
		d = parsed
	}

	if d <= 0 {
		return 0, fmt.Errorf("时长必须大于 0，当前为 %s", raw)
	}
	if d > maxTokenTTL {
		return 0, fmt.Errorf("时长超出上限 %s，当前为 %s", maxTokenTTL, d)
	}
	return d, nil
}
