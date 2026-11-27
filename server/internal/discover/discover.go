// Package discover 实现游戏存档目录扫描器：在 Windows/macOS 上按模板库
// 自动找出常见游戏的存档目录，给首次向导（P0-1.3）提供候选目标。
//
// 硬性边界（设计文档 v1.4、P0 任务卡 §3）：
//   - 只读扫描：只 stat 与枚举目录项，不读任何存档文件内容；
//   - 扫描根有界：只在模板声明的根下展开，不遍历整盘；
//   - 全程 0 网络请求，扫描结果不上传（远端目录创建属 P0-1.3）；
//   - 默认 3 秒超时，超时返回已扫到的部分结果；
//   - 符号链接环不进入探测；候选路径统一 EvalSymlinks 解析。
package discover

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// DefaultScanTimeout 是扫描默认超时；超时返回部分结果而不是报错。
const DefaultScanTimeout = 3 * time.Second

// Confidence 是候选目标的置信度：
//   - high：路径存在且目录内有 ≥1 个非临时文件（单文件目标：该文件非临时）；
//   - medium：仅路径存在（空目录 / 只有临时文件）。
//   - 不存在的候选不返回。
type Confidence string

const (
	ConfidenceHigh   Confidence = "high"
	ConfidenceMedium Confidence = "medium"
)

// Candidate 是一个命中的候选存档目录，字段与 internal/agent 的 Target
// 对齐（mode/conflict_policy/ignore_globs/pause_when_running），
// 向导可直接把它转成 target，不需要二次映射。
type Candidate struct {
	TemplateID       string     `json:"template_id"`
	Name             string     `json:"name"`
	Kind             string     `json:"kind"`
	LocalPath        string     `json:"local_path"`
	Mode             string     `json:"mode"`
	ConflictPolicy   string     `json:"conflict_policy"`
	IgnoreGlobs      []string   `json:"ignore_globs"`
	PauseWhenRunning []string   `json:"pause_when_running"`
	Retention        string     `json:"retention"`
	Confidence       Confidence `json:"confidence"`
}

// Options 控制一次扫描。Roots 必须由调用方给出（真实使用用 DefaultRoots，
// 测试注入 fixture 根）；Templates 为 nil 时用内嵌模板库。
type Options struct {
	Roots     Roots
	Platform  Platform
	Timeout   time.Duration
	Templates []Template
	// Logger 非 nil 时记录扫描过程（超时返回部分结果等）。
	// 只写本地日志，扫描结果本身由调用方处置，本包不上传。
	Logger Logger
}

// defaultTempSuffixes 与 internal/agent/scan.go 保持一致：存档写盘几乎都
// 先写临时文件再改名，这类文件不算「已有存档」。
var defaultTempSuffixes = []string{
	".tmp", ".temp", ".part", ".partial", ".archivesync-part",
	".crdownload", ".download", ".swp", ".lock", "~",
}

func isTempName(name string) bool {
	lower := strings.ToLower(name)
	for _, suf := range defaultTempSuffixes {
		if strings.HasSuffix(lower, suf) {
			return true
		}
	}
	return false
}

// Scan 跑一遍模板匹配，返回去重后的候选。
// 返回值按 (template_id, local_path) 排序，同一输入的输出稳定。
func Scan(opts Options) ([]Candidate, error) {
	templates := opts.Templates
	if templates == nil {
		var err error
		templates, err = LoadTemplates()
		if err != nil {
			return nil, err
		}
	}
	platform := opts.Platform.normalized()
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultScanTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	var cands []Candidate
	timedOut := false
	for i := range templates {
		if ctx.Err() != nil {
			timedOut = true
			break
		}
		t := &templates[i]
		for _, path := range resolveTemplatePaths(t, &opts.Roots, platform, listAccounts) {
			if ctx.Err() != nil {
				timedOut = true
				break
			}
			exists, high, resolved := probePath(path)
			if !exists {
				continue // 不存在的模板不返回
			}
			conf := ConfidenceMedium
			if high {
				conf = ConfidenceHigh
			}
			cands = append(cands, Candidate{
				TemplateID:       t.ID,
				Name:             t.Name,
				Kind:             t.Kind,
				LocalPath:        resolved,
				Mode:             t.Mode,
				ConflictPolicy:   t.ConflictPolicy,
				IgnoreGlobs:      t.IgnoreGlobs,
				PauseWhenRunning: t.PauseWhenRunning,
				Retention:        t.Retention,
				Confidence:       conf,
			})
		}
	}
	if timedOut && opts.Logger != nil {
		opts.Logger.Printf("[discover] 存档扫描超时（%v），返回部分结果：%d 个候选", timeout, len(cands))
	}
	return dedupeCandidates(cands, platform), nil
}

// probePath 判断候选路径是否存在并给出置信度。
// 返回 (存在, 是否 high, 解析后的真实路径)。
// 符号链接用 EvalSymlinks 解析成真实路径；解析失败（含链接环）按不存在处理。
func probePath(path string) (bool, bool, string) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false, false, ""
	}
	st, err := os.Stat(resolved)
	if err != nil {
		return false, false, ""
	}
	if st.IsDir() {
		return true, hasNonTempFile(resolved, 1), resolved
	}
	if st.Mode().IsRegular() {
		return true, !isTempName(filepath.Base(resolved)), resolved
	}
	return false, false, "" // 设备、socket 等特殊文件不作为候选
}

// probeMaxDepth 限制置信度探测的目录深度：1 层即目录直属文件，
// 2 层覆盖「游戏根/存档子目录/存档文件」的常见布局，再多不值得开目录。
const probeMaxDepth = 2

// hasNonTempFile 判断目录内（最多向下 probeMaxDepth 层）是否有非临时普通文件。
// 只枚举目录项，不读文件内容；符号链接一律跳过（防环）。
func hasNonTempFile(dir string, depth int) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		typ := e.Type() // 基于 lstat：符号链接不会误入递归
		if typ&os.ModeSymlink != 0 {
			continue
		}
		if typ.IsRegular() {
			if !isTempName(e.Name()) {
				return true
			}
			continue
		}
		if typ.IsDir() && depth < probeMaxDepth {
			if hasNonTempFile(filepath.Join(dir, e.Name()), depth+1) {
				return true
			}
		}
	}
	return false
}

// dedupeCandidates 按「真实路径（EvalSymlinks + 大小写规范化）」去重：
// 同一路径只留置信度最高的候选；并列时保留先出现的（模板库顺序）。
func dedupeCandidates(cands []Candidate, platform Platform) []Candidate {
	type entry struct {
		cand Candidate
		rank int
	}
	byKey := map[string]entry{}
	var order []string
	for _, c := range cands {
		key := normalizeKey(c.LocalPath, platform)
		rank := confidenceRank(c.Confidence)
		prev, ok := byKey[key]
		if !ok {
			byKey[key] = entry{cand: c, rank: rank}
			order = append(order, key)
			continue
		}
		if rank > prev.rank {
			prev.cand = c
			prev.rank = rank
			byKey[key] = prev
		}
	}
	out := make([]Candidate, 0, len(order))
	for _, key := range order {
		out = append(out, byKey[key].cand)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].TemplateID != out[j].TemplateID {
			return out[i].TemplateID < out[j].TemplateID
		}
		return out[i].LocalPath < out[j].LocalPath
	})
	return out
}

// normalizeKey 生成去重键：符号链接解析成真实路径，统一分隔符；
// Windows 大小写不敏感，统一转小写。
func normalizeKey(path string, platform Platform) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	}
	key := strings.ReplaceAll(path, "\\", "/")
	if platform == PlatformWindows {
		key = strings.ToLower(key)
	}
	return key
}

func confidenceRank(c Confidence) int {
	if c == ConfidenceHigh {
		return 2
	}
	return 1
}
