package discover

import (
	"errors"
	"fmt"
	"os"
	"strings"
)

// parseVDF 是 Steam VDF（Valve Data Format）的最小 key-value 解析器，
// 只为本卡扫描 libraryfolders.vdf 服务，不引第三方依赖。
//
// 支持嵌套块、行注释（//）、引号内的 \\\\ 与 \\\" 转义；
// 值统一为字符串，嵌套块为 map[string]any。遇到结构性错误（括号不闭合、
// 引号未闭合）返回 error，由调用方按「未安装 Steam」处理。
func parseVDF(data []byte) (map[string]any, error) {
	p := &vdfParser{data: data}
	root := map[string]any{}
	stack := []map[string]any{root}
	for {
		key, ok := p.nextToken()
		if p.err != nil {
			return nil, fmt.Errorf("VDF 解析失败: %w", p.err)
		}
		if !ok {
			break
		}
		if key == "}" {
			if len(stack) <= 1 {
				return nil, errors.New("VDF 解析失败: 多余的 '}'")
			}
			stack = stack[:len(stack)-1]
			continue
		}
		p.skipWS()
		if p.pos < len(p.data) && p.data[p.pos] == '{' {
			child := map[string]any{}
			stack[len(stack)-1][key] = child
			stack = append(stack, child)
			p.pos++
			continue
		}
		val, ok := p.nextToken()
		if p.err != nil {
			return nil, fmt.Errorf("VDF 解析失败: %w", p.err)
		}
		if !ok {
			return nil, errors.New("VDF 解析失败: 意外结束")
		}
		if val == "{" || val == "}" {
			return nil, fmt.Errorf("VDF 解析失败: 键 %q 的值不能是花括号", key)
		}
		stack[len(stack)-1][key] = val
	}
	if len(stack) != 1 {
		return nil, errors.New("VDF 解析失败: 花括号未闭合")
	}
	return root, nil
}

type vdfParser struct {
	data []byte
	pos  int
	err  error
}

func (p *vdfParser) skipWS() {
	for p.pos < len(p.data) && p.err == nil {
		c := p.data[p.pos]
		switch {
		case c == ' ' || c == '\t' || c == '\r' || c == '\n':
			p.pos++
		case c == '/' && p.pos+1 < len(p.data) && p.data[p.pos+1] == '/':
			for p.pos < len(p.data) && p.data[p.pos] != '\n' {
				p.pos++
			}
		default:
			return
		}
	}
}

// nextToken 返回下一个 token：单个花括号、带引号字符串或裸词。
// 返回 ok=false 时区分 EOF（正常结束）与错误（p.err != nil）。
func (p *vdfParser) nextToken() (string, bool) {
	p.skipWS()
	if p.err != nil {
		return "", false
	}
	if p.pos >= len(p.data) {
		return "", false
	}
	c := p.data[p.pos]
	if c == '{' || c == '}' {
		p.pos++
		return string(c), true
	}
	if c == '"' {
		p.pos++
		var sb strings.Builder
		for p.pos < len(p.data) {
			ch := p.data[p.pos]
			if ch == '\\' && p.pos+1 < len(p.data) {
				next := p.data[p.pos+1]
				switch next {
				case '\\':
					sb.WriteByte('\\')
				case '"':
					sb.WriteByte('"')
				case 'n':
					sb.WriteByte('\n')
				case 't':
					sb.WriteByte('\t')
				default:
					sb.WriteByte(next)
				}
				p.pos += 2
				continue
			}
			if ch == '"' {
				p.pos++
				return sb.String(), true
			}
			sb.WriteByte(ch)
			p.pos++
		}
		p.err = errors.New("引号未闭合")
		return "", false
	}
	// 裸词（VDF 里少见，容忍不带引号的键）。
	start := p.pos
	for p.pos < len(p.data) {
		ch := p.data[p.pos]
		if ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n' || ch == '{' || ch == '}' {
			break
		}
		p.pos++
	}
	return string(p.data[start:p.pos]), true
}

// steamLibraryPaths 从解析结果提取各库的 path，按 vdf 里的数字序（"0","1",…）。
// 没有 path 字段的块跳过；顶层没有 libraryfolders 块返回 nil。
func steamLibraryPaths(top map[string]any) []string {
	lf, ok := top["libraryfolders"].(map[string]any)
	if !ok {
		return nil
	}
	keys := make([]string, 0, len(lf))
	for k := range lf {
		keys = append(keys, k)
	}
	sortNumericKeys(keys)
	var out []string
	for _, k := range keys {
		entry, ok := lf[k].(map[string]any)
		if !ok {
			continue
		}
		if path, ok := entry["path"].(string); ok && path != "" {
			out = append(out, path)
		}
	}
	return out
}

// sortNumericKeys 按「能转数字按数字，否则按字典序」排序，
// 保证 "0" < "1" < "10" 的稳定顺序。
func sortNumericKeys(keys []string) {
	less := func(a, b string) bool {
		na, aok := atoiSafe(a)
		nb, bok := atoiSafe(b)
		if aok && bok {
			return na < nb
		}
		if aok != bok {
			// 数字键排在裸键前面；裸键之间按字典序。
			return aok
		}
		return a < b
	}
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && less(keys[j], keys[j-1]); j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
}

func atoiSafe(s string) (int, bool) {
	if s == "" {
		return 0, false
	}
	n := 0
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
		n = n*10 + int(s[i]-'0')
	}
	return n, true
}

// LoadSteamLibraries 读取 <steamRoot>/steamapps/libraryfolders.vdf 并返回库列表。
//
// vdf 文件不存在返回 (nil, nil)：调用方按「未安装 Steam」处理；
// vdf 存在但损坏返回 error，由调用方记日志后同样按未安装处理。
// 主库（Steam 安装目录本身）始终在列表首位并带 userdata 目录——
// Steam 云端存档只挂在主库的 userdata 下。
func LoadSteamLibraries(platform Platform, steamRoot string) ([]SteamLibrary, error) {
	if steamRoot == "" {
		return nil, nil
	}
	vdfPath := joinRoot(platform, steamRoot, "steamapps/libraryfolders.vdf")
	data, err := os.ReadFile(vdfPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	top, err := parseVDF(data)
	if err != nil {
		return nil, err
	}
	libs := []SteamLibrary{{
		Root:     steamRoot,
		Userdata: joinRoot(platform, steamRoot, "userdata"),
	}}
	for _, path := range steamLibraryPaths(top) {
		if sameSteamRoot(path, steamRoot) {
			continue
		}
		libs = append(libs, SteamLibrary{Root: path})
	}
	return libs, nil
}

// sameSteamRoot 用大小写不敏感、统一分隔符的方式比较两个库根，
// 避免 vdf 把主库再列一遍时出现重复条目。
func sameSteamRoot(a, b string) bool {
	na := strings.ToLower(strings.TrimRight(strings.ReplaceAll(a, "\\", "/"), "/"))
	nb := strings.ToLower(strings.TrimRight(strings.ReplaceAll(b, "\\", "/"), "/"))
	return na == nb && na != ""
}
