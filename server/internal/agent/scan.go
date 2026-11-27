package agent

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// 默认忽略的临时后缀。存档类游戏在写盘时几乎都会先写临时文件再改名
// （Windows 上用 .tmp，Java/Unity 用 .part，有些用 ~ 结尾），这类文件既不该同步，
// 也可能在下一毫秒就消失——放进来只会造成无意义的对象。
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

// ignored 判断文件是否该跳过：临时后缀优先，其次用户配置的 ignore_globs。
// P0-4.1：resolve --keep both 生成的 <原名>.local-backup-<时间> 是本地留证据的
// 副本，不进同步（否则下轮会被当新文件再传一份到云端）。
func ignored(t Target, name string) bool {
	if isTempName(name) {
		return true
	}
	if strings.Contains(name, localBackupMarker) {
		return true
	}
	for _, g := range t.IgnoreGlobs {
		if ok, err := filepath.Match(g, name); err == nil && ok {
			return true
		}
	}
	return false
}

// candidate 是一个「可能已经写完」的本地文件快照。
//
// 三道闸在这里合流：
//  1. 临时后缀/ignore_globs 在枚举阶段就过滤（第一闸）；
//  2. changedAt 记录最后一次观测到变化的时间，静默期满 debounce 才放行（第二闸）；
//  3. Seen 次数 ≥2 且 (size, mtime) 两次完全一致，才算稳定（第三闸的轮询版）。
//
// Windows 的「独占打开检测」在真正上传前由 openForRead 兜底：文件被游戏独占时
// 打开会失败，这一轮就不传，等下一轮。
type candidate struct {
	Path      string
	Rel       string
	Size      int64
	MTimeMS   int64
	ChangedAt time.Time
	Seen      int
}

// Scanner 负责枚举与稳定判定，不碰网络。
type Scanner struct {
	target   Target
	debounce time.Duration
	state    map[string]*candidate
}

// NewScanner 创建扫描器。
func NewScanner(t Target, debounce time.Duration) *Scanner {
	return &Scanner{target: t, debounce: debounce, state: map[string]*candidate{}}
}

// listFiles 枚举目标下的候选文件（已过滤临时文件与 ignore_globs）。
func listFiles(t Target) ([]string, error) {
	mode := t.NormalizedMode()
	if mode == ModeSingleFile {
		st, err := os.Stat(t.LocalPath)
		if err != nil {
			if os.IsNotExist(err) {
				return nil, nil // 存档还没生成，不是错误
			}
			return nil, err
		}
		if st.IsDir() {
			return nil, fmt.Errorf("目标 %s 是 single_file 但 local_path 是目录", t.ID)
		}
		if ignored(t, filepath.Base(t.LocalPath)) {
			return nil, nil
		}
		return []string{t.LocalPath}, nil
	}

	var out []string
	err := filepath.WalkDir(t.LocalPath, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			// 单个子目录没权限不该让整个目标失败，跳过即可。
			if os.IsPermission(err) {
				return nil
			}
			return err
		}
		if d.IsDir() {
			// 系统目录不进镜像（Windows 上 $RECYCLE.BIN、.git 之类）。
			name := d.Name()
			if path != t.LocalPath && (name == ".git" || strings.HasPrefix(name, "$")) {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		if ignored(t, d.Name()) {
			return nil
		}
		out = append(out, path)
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(out)
	return out, nil
}

// Ready 返回本轮「已稳定」的文件（按路径排序）。
//
// 同一个文件会连续多轮出现在返回值里，这是故意的：调用方用本地状态里的
// (hash,size,mtime) 做幂等跳过，成本是一次 stat，不需要哈希；如果这里只返回一次，
// 上一轮上传失败后就没有第二次机会了。
func (s *Scanner) Ready(now time.Time) ([]*candidate, []string, error) {
	files, err := listFiles(s.target)
	if err != nil {
		return nil, nil, err
	}
	present := map[string]bool{}
	var ready []*candidate
	for _, path := range files {
		info, err := os.Stat(path)
		if err != nil {
			continue // 枚举与 stat 之间被删掉了，正常竞态
		}
		present[path] = true
		size, mtime := info.Size(), NowMillis(info.ModTime())
		rel, relErr := filepath.Rel(s.target.LocalPath, path)
		if relErr != nil {
			rel = filepath.Base(path)
		}
		rel = filepath.ToSlash(rel)
		if s.target.NormalizedMode() == ModeSingleFile {
			// 单文件目标的「相对路径」就是文件名：filepath.Rel(file,file) 会得到 "."，
			// 既不好读也不适合做状态键。
			rel = filepath.Base(path)
		}

		cur, ok := s.state[path]
		if !ok || cur.Size != size || cur.MTimeMS != mtime {
			cur = &candidate{Path: path, Rel: rel, Size: size, MTimeMS: mtime, ChangedAt: now, Seen: 1}
			s.state[path] = cur
		} else {
			cur.Seen++
		}
		if cur.Seen >= 2 && now.Sub(cur.ChangedAt) >= s.debounce {
			ready = append(ready, cur)
		}
	}

	// 清理已消失的候选，避免目录长期运行后 map 只增不减。
	var gone []string
	for path := range s.state {
		if !present[path] {
			delete(s.state, path)
			gone = append(gone, path)
		}
	}
	sort.Slice(ready, func(i, j int) bool { return ready[i].Path < ready[j].Path })
	sort.Strings(gone)
	return ready, gone, nil
}

// RemoteLogicalPathFor 计算文件在服务端的 logical_path。
//
// 单文件目标的 logical_path 可以直接是目标配置的路径；
// 目录镜像则拼接相对路径（始终用 /，服务端契约按 POSIX 路径处理）。
func RemoteLogicalPathFor(t Target, rel string) string {
	base := strings.TrimSuffix(t.RemoteLogicalPath, "/")
	if t.NormalizedMode() == ModeSingleFile {
		return base
	}
	if rel == "" || rel == "." {
		return base
	}
	return base + "/" + filepath.ToSlash(rel)
}
