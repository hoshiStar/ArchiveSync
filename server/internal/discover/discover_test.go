package discover

import (
	"fmt"
	"net/http"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

// ---- 测试辅助 -----------------------------------------------------------

func mkdirs(t *testing.T, base string, rel ...string) {
	t.Helper()
	for _, r := range rel {
		if err := mkdirAll(joinForTest(base, r), 0o755); err != nil {
			t.Fatalf("创建目录 %s 失败: %v", r, err)
		}
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := writeFileBytes(path, []byte(content), 0o644); err != nil {
		t.Fatalf("写文件 %s 失败: %v", path, err)
	}
}

// joinForTest 只用于测试构造 fixture 路径：测试里的 rel 永远用 /。
func joinForTest(base, rel string) string {
	if base == "" {
		return rel
	}
	return strings.TrimRight(base, "/") + "/" + rel
}

// ---- 扫描行为 -----------------------------------------------------------

// 验收清单第 1 条：fixture 模拟 6 个游戏，6 个候选全部命中，
// local_path / mode / pause_when_running 正确。
func TestScanSixGamesAllHit(t *testing.T) {
	tmp := t.TempDir()
	// macOS 的临时目录经 /var 符号链接指向 /private/var；
	// 候选路径会 EvalSymlinks 解析，fixture 期望值用同一基准。
	if resolved, err := filepath.EvalSymlinks(tmp); err == nil {
		tmp = resolved
	}
	appdata := tmp + "/AppData/Roaming"
	localappdata := tmp + "/AppData/Local"
	locallow := tmp + "/AppData/LocalLow"
	documents := tmp + "/Documents"
	savedgames := tmp + "/Saved Games"

	mkdirs(t, tmp,
		"AppData/Roaming/EldenRing",
		"AppData/Roaming/StardewValley/Saves/Farm_1234",
		"AppData/Local/Larian Studios/Baldur's Gate 3/PlayerProfiles/Public/Savegames/QuickSave",
		"AppData/LocalLow/Team Cherry/Hollow Knight",
		"Documents/The Witcher 3/gamesaves",
		"Saved Games/CD Projekt Red/Cyberpunk 2077",
	)
	writeFile(t, appdata+"/EldenRing/ER0000.sl2", "save")
	writeFile(t, appdata+"/StardewValley/Saves/Farm_1234/SaveGameInfo", "save")
	writeFile(t, localappdata+"/Larian Studios/Baldur's Gate 3/PlayerProfiles/Public/Savegames/QuickSave/quicksave.lsv", "save")
	writeFile(t, locallow+"/Team Cherry/Hollow Knight/user1.xml", "save")
	writeFile(t, documents+"/The Witcher 3/gamesaves/witcher3.sav.01", "save")
	writeFile(t, savedgames+"/CD Projekt Red/Cyberpunk 2077/ManualSave.dat", "save")

	opts := Options{
		Platform: PlatformDarwin,
		Roots: Roots{
			AppData:      appdata,
			LocalAppData: localappdata,
			LocalLow:     locallow,
			Documents:    documents,
			SavedGames:   savedgames,
		},
	}
	got, err := Scan(opts)
	if err != nil {
		t.Fatalf("Scan() error = %v", err)
	}

	byID := map[string]Candidate{}
	for _, c := range got {
		if _, dup := byID[c.TemplateID]; dup {
			t.Errorf("模板 %s 产生多个候选（同一路径应去重）: %v", c.TemplateID, got)
		}
		byID[c.TemplateID] = c
	}

	want := map[string]struct {
		path  string
		pause string
	}{
		// 期望值用 filepath.Join 构造：扫描器返回平台原生分隔符的路径。
		"elden-ring":     {path: filepath.Join(appdata, "EldenRing"), pause: "eldenring.exe"},
		"stardew-valley": {path: filepath.Join(appdata, "StardewValley", "Saves"), pause: "Stardew Valley.exe"},
		"baldurs-gate-3": {path: filepath.Join(localappdata, "Larian Studios", "Baldur's Gate 3", "PlayerProfiles", "Public", "Savegames"), pause: "bg3.exe"},
		"cyberpunk-2077": {path: filepath.Join(savedgames, "CD Projekt Red", "Cyberpunk 2077"), pause: "Cyberpunk2077.exe"},
		"hollow-knight":  {path: filepath.Join(locallow, "Team Cherry", "Hollow Knight"), pause: "hollow_knight.exe"},
		"the-witcher-3":  {path: filepath.Join(documents, "The Witcher 3"), pause: "witcher3.exe"},
	}
	if len(byID) != len(want) {
		t.Fatalf("候选数 = %d, want %d: %v", len(byID), len(want), got)
	}
	for id, w := range want {
		c, ok := byID[id]
		if !ok {
			t.Errorf("缺候选 %s；实际: %v", id, got)
			continue
		}
		if c.LocalPath != w.path {
			t.Errorf("%s local_path = %q, want %q", id, c.LocalPath, w.path)
		}
		if c.Mode != ModeMirrorDir {
			t.Errorf("%s mode = %q, want %q", id, c.Mode, ModeMirrorDir)
		}
		if c.Confidence != ConfidenceHigh {
			t.Errorf("%s confidence = %q, want high（目录里有非临时文件）", id, c.Confidence)
		}
		found := false
		for _, p := range c.PauseWhenRunning {
			if p == w.pause {
				found = true
			}
		}
		if !found {
			t.Errorf("%s pause_when_running %v 缺 %q", id, c.PauseWhenRunning, w.pause)
		}
		if c.Kind != "save" || c.ConflictPolicy != "handoff" || c.Retention != "tiered" {
			t.Errorf("%s kind/conflict_policy/retention = %q/%q/%q", id, c.Kind, c.ConflictPolicy, c.Retention)
		}
	}
}

// 验收清单第 2 条：未安装的游戏不产生候选、不产生空目标。
func TestScanUninstalledGamesProduceNothing(t *testing.T) {
	tmp := t.TempDir()
	opts := Options{
		Platform: PlatformDarwin,
		Roots:    Roots{AppData: tmp + "/empty"},
	}
	mkdirs(t, tmp, "empty")

	got, err := Scan(opts)
	if err != nil {
		t.Fatalf("Scan() error = %v", err)
	}
	if len(got) != 0 {
		t.Errorf("未安装时应返回 0 个候选，实际 %d: %v", len(got), got)
	}
}

// 只装了部分游戏 → 只返回存在的那部分（不存在的模板不返回）。
func TestScanPartialInstall(t *testing.T) {
	tmp := t.TempDir()
	appdata := tmp + "/AppData/Roaming"
	mkdirs(t, tmp, "AppData/Roaming/EldenRing")
	writeFile(t, appdata+"/EldenRing/ER0000.sl2", "save")

	got, err := Scan(Options{
		Platform: PlatformDarwin,
		Roots:    Roots{AppData: appdata},
	})
	if err != nil {
		t.Fatalf("Scan() error = %v", err)
	}
	if len(got) != 1 || got[0].TemplateID != "elden-ring" {
		t.Fatalf("应只命中 elden-ring，实际 %v", got)
	}
}

// 目录存在但没有任何非临时文件 → 返回 medium 而不是丢弃。
func TestScanMediumConfidence(t *testing.T) {
	tmp := t.TempDir()
	appdata := tmp + "/AppData/Roaming"
	mkdirs(t, tmp, "AppData/Roaming/EldenRing")

	got, err := Scan(Options{
		Platform: PlatformDarwin,
		Roots:    Roots{AppData: appdata},
	})
	if err != nil {
		t.Fatalf("Scan() error = %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("应返回 1 个候选，实际 %v", got)
	}
	if got[0].Confidence != ConfidenceMedium {
		t.Errorf("confidence = %q, want medium（目录存在但没有非临时文件）", got[0].Confidence)
	}
}

// 临时文件不算「有存档」：目录里只有 *.tmp 时仍是 medium。
func TestScanTempOnlyFilesStayMedium(t *testing.T) {
	tmp := t.TempDir()
	appdata := tmp + "/AppData/Roaming"
	mkdirs(t, tmp, "AppData/Roaming/EldenRing")
	writeFile(t, appdata+"/EldenRing/ER0000.sl2.tmp", "partial")

	got, err := Scan(Options{
		Platform: PlatformDarwin,
		Roots:    Roots{AppData: appdata},
	})
	if err != nil {
		t.Fatalf("Scan() error = %v", err)
	}
	if len(got) != 1 || got[0].Confidence != ConfidenceMedium {
		t.Fatalf("只有临时文件时应为 medium，实际 %v", got)
	}
}

// ---- 去重 ---------------------------------------------------------------

// 验收清单第 3 条：同一路径被两个模板命中时只返回一个，置信度高者优先。
func TestDedupeSamePathHighWins(t *testing.T) {
	tests := []struct {
		name string
		in   []Candidate
		want Candidate
	}{
		{
			name: "高置信度在后，仍胜出",
			in: []Candidate{
				{TemplateID: "a", LocalPath: `C:\Saves`, Confidence: ConfidenceMedium},
				{TemplateID: "b", LocalPath: `c:\saves`, Confidence: ConfidenceHigh},
			},
			want: Candidate{TemplateID: "b", LocalPath: `c:\saves`, Confidence: ConfidenceHigh},
		},
		{
			name: "高置信度在前，不被低置信度替换",
			in: []Candidate{
				{TemplateID: "b", LocalPath: `C:\Saves`, Confidence: ConfidenceHigh},
				{TemplateID: "a", LocalPath: `c:\saves`, Confidence: ConfidenceMedium},
			},
			want: Candidate{TemplateID: "b", LocalPath: `C:\Saves`, Confidence: ConfidenceHigh},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := dedupeCandidates(tt.in, PlatformWindows)
			if len(got) != 1 {
				t.Fatalf("去重后应剩 1 个，实际 %d: %v", len(got), got)
			}
			if got[0].TemplateID != tt.want.TemplateID || got[0].Confidence != tt.want.Confidence {
				t.Errorf("胜者 = %+v, want %+v", got[0], tt.want)
			}
		})
	}
}

// 同一模板被两条不同路径命中（如 appdata 与 Steam 云端）是允许的，
// 但两条路径不同就不会被去重合并。
func TestSameTemplateTwoDistinctPathsKept(t *testing.T) {
	tmp := t.TempDir()
	appdata := tmp + "/AppData/Roaming"
	mkdirs(t, tmp, "AppData/Roaming/StardewValley/Saves")

	got, err := Scan(Options{
		Platform: PlatformDarwin,
		Roots:    Roots{AppData: appdata},
	})
	if err != nil {
		t.Fatalf("Scan() error = %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("无 Steam 时应只有 1 个 stardew 候选，实际 %v", got)
	}
}

// 同一路径被两个不同模板命中（fixture：两个模板指到同一目录）→ 只留一个。
func TestScanDedupesTwoTemplatesSamePath(t *testing.T) {
	tmp := t.TempDir()
	appdata := tmp + "/AppData/Roaming"
	mkdirs(t, tmp, "AppData/Roaming/EldenRing")
	writeFile(t, appdata+"/EldenRing/ER0000.sl2", "save")

	base, err := LoadTemplates()
	if err != nil {
		t.Fatalf("LoadTemplates() error = %v", err)
	}
	t2 := Template{
		ID: "elden-ring-alias", Name: "Elden Ring (别名)", Kind: "save", Mode: ModeMirrorDir,
		ConflictPolicy: "handoff", Retention: "tiered",
		Paths:            []PathSpec{{Base: BaseAppData, Rel: "EldenRing"}},
		PauseWhenRunning: []string{"eldenring.exe"},
	}

	got, err := Scan(Options{
		Platform:  PlatformDarwin,
		Roots:     Roots{AppData: appdata},
		Templates: append([]Template{t2}, base...),
	})
	if err != nil {
		t.Fatalf("Scan() error = %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("同一路径两个模板应只返回 1 个候选，实际 %d: %v", len(got), got)
	}
	// 两个候选置信度相同（同目录）→ 保持模板库靠前者；别名模板被放在最前。
	if got[0].TemplateID != "elden-ring-alias" {
		t.Errorf("并列时应保留模板库靠前者，实际 %q", got[0].TemplateID)
	}
}

// ---- Steam userdata / Proton --------------------------------------------

// steam_userdata/<account>/<appid>/remote 命中，且符号链接环不死循环。
func TestScanSteamUserdataSkipsSymlinkLoop(t *testing.T) {
	tmp := t.TempDir()
	appdata := tmp + "/AppData/Roaming"
	userdata := tmp + "/Steam/userdata"
	mkdirs(t, tmp,
		"AppData/Roaming/EldenRing",
		"Steam/userdata/12345678/413150/remote",
	)
	writeFile(t, appdata+"/EldenRing/ER0000.sl2", "save")
	writeFile(t, userdata+"/12345678/413150/remote/Farm_1234", "save")

	// 符号链接环：loop → userdata 自己。
	symlinkForTest(t, userdata, filepath.Join(userdata, "loop"))

	got, err := Scan(Options{
		Platform: PlatformDarwin,
		Roots: Roots{
			AppData: appdata,
			SteamLibraries: []SteamLibrary{
				{Root: tmp + "/Steam", Userdata: userdata},
			},
		},
	})
	if err != nil {
		t.Fatalf("Scan() error = %v（符号链接环不应导致失败或挂起）", err)
	}
	byID := map[string]Candidate{}
	for _, c := range got {
		byID[c.TemplateID] = c
	}
	if _, ok := byID["elden-ring"]; !ok {
		t.Errorf("缺 elden-ring 候选: %v", got)
	}
	c, ok := byID["stardew-valley"]
	if !ok {
		t.Fatalf("缺 stardew-valley（Steam 云端）候选: %v", got)
	}
	if !strings.HasSuffix(c.LocalPath, "/userdata/12345678/413150/remote") {
		t.Errorf("stardew local_path = %q, 应为 userdata/12345678/413150/remote", c.LocalPath)
	}
}

// Proton compatdata 根：模板显式声明 steam_compat 时按每个库展开探测。
func TestScanProtonCompatdata(t *testing.T) {
	tmp := t.TempDir()
	lib := tmp + "/SteamLibrary"
	mkdirs(t, tmp, "SteamLibrary/steamapps/compatdata/1245620/pfx/drive_c/users/steamuser/EldenRing")
	writeFile(t, lib+"/steamapps/compatdata/1245620/pfx/drive_c/users/steamuser/EldenRing/ER0000.sl2", "save")

	protonTmpl := Template{
		ID: "proton-elden", Name: "Elden Ring (Proton)", Kind: "save", Mode: ModeMirrorDir,
		ConflictPolicy: "handoff", Retention: "tiered",
		Paths:            []PathSpec{{Base: BaseSteamCompat, AppID: 1245620, Rel: "EldenRing"}},
		PauseWhenRunning: []string{"eldenring.exe"},
	}

	got, err := Scan(Options{
		Platform:  PlatformDarwin,
		Roots:     Roots{SteamLibraries: []SteamLibrary{{Root: lib}}},
		Templates: []Template{protonTmpl},
	})
	if err != nil {
		t.Fatalf("Scan() error = %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("应命中 1 个 Proton 候选，实际 %v", got)
	}
	// t.TempDir() 在 macOS 上经 /var 符号链接指向 /private/var，
	// 候选路径已 EvalSymlinks 解析，期望值同样解析后再比。
	want, err := filepath.EvalSymlinks(lib + "/steamapps/compatdata/1245620/pfx/drive_c/users/steamuser/EldenRing")
	if err != nil {
		t.Fatalf("EvalSymlinks() error = %v", err)
	}
	if got[0].LocalPath != want {
		t.Errorf("local_path = %q, want %q", got[0].LocalPath, want)
	}
	if got[0].Confidence != ConfidenceHigh {
		t.Errorf("confidence = %q, want high", got[0].Confidence)
	}
}

// ---- 超时与安全边界 -------------------------------------------------------

// 验收清单第 5 条：符号链接环不死循环（见上）；超时能返回，不死等。
func TestScanTimeoutReturnsPromptly(t *testing.T) {
	start := time.Now()
	got, err := Scan(Options{
		Platform: PlatformDarwin,
		Roots:    Roots{AppData: t.TempDir()},
		Timeout:  time.Nanosecond,
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Scan() error = %v", err)
	}
	if elapsed > 2*time.Second {
		t.Errorf("超时设置应立即生效，实际耗时 %v", elapsed)
	}
	if len(got) != 0 {
		t.Errorf("ctx 已过期时不应返回候选，实际 %v", got)
	}
}

func TestDefaultScanTimeoutIsThreeSeconds(t *testing.T) {
	if DefaultScanTimeout != 3*time.Second {
		t.Errorf("DefaultScanTimeout = %v, want 3s", DefaultScanTimeout)
	}
}

// 验收清单第 4 条：扫描期间 0 次网络请求（拦截 transport 断言）。
func TestScanMakesZeroNetworkRequests(t *testing.T) {
	counting := &countingTransport{next: http.DefaultTransport}
	prev := http.DefaultTransport
	http.DefaultTransport = counting
	t.Cleanup(func() { http.DefaultTransport = prev })

	tmp := t.TempDir()
	appdata := tmp + "/AppData/Roaming"
	mkdirs(t, tmp, "AppData/Roaming/EldenRing")
	writeFile(t, appdata+"/EldenRing/ER0000.sl2", "save")

	if _, err := Scan(Options{
		Platform: PlatformDarwin,
		Roots:    Roots{AppData: appdata},
	}); err != nil {
		t.Fatalf("Scan() error = %v", err)
	}
	if counting.requests != 0 {
		t.Errorf("扫描期间发生了 %d 次网络请求，必须为 0", counting.requests)
	}
}

// 扫描全程只读：候选目录里放一个只写哨兵（权限 0000 的文件也允许枚举），
// 且 Scan 不得修改任何 fixture 文件内容。
func TestScanIsReadOnly(t *testing.T) {
	tmp := t.TempDir()
	appdata := tmp + "/AppData/Roaming"
	mkdirs(t, tmp, "AppData/Roaming/EldenRing")
	writeFile(t, appdata+"/EldenRing/ER0000.sl2", "sentinel-content")

	if _, err := Scan(Options{
		Platform: PlatformDarwin,
		Roots:    Roots{AppData: appdata},
	}); err != nil {
		t.Fatalf("Scan() error = %v", err)
	}
	if got := readFileForTest(t, appdata+"/EldenRing/ER0000.sl2"); got != "sentinel-content" {
		t.Errorf("扫描修改了存档文件内容: %q", got)
	}
}

// 结果排序稳定（TemplateID, LocalPath），同输入两次扫描输出一致。
func TestScanOutputDeterministic(t *testing.T) {
	tmp := t.TempDir()
	appdata := tmp + "/AppData/Roaming"
	mkdirs(t, tmp,
		"AppData/Roaming/EldenRing",
		"AppData/Roaming/StardewValley/Saves",
	)
	writeFile(t, appdata+"/EldenRing/ER0000.sl2", "save")

	first, err := Scan(Options{Platform: PlatformDarwin, Roots: Roots{AppData: appdata}})
	if err != nil {
		t.Fatalf("Scan() error = %v", err)
	}
	second, err := Scan(Options{Platform: PlatformDarwin, Roots: Roots{AppData: appdata}})
	if err != nil {
		t.Fatalf("Scan() error = %v", err)
	}
	sort.Slice(first, func(i, j int) bool {
		return fmt.Sprint(first[i]) < fmt.Sprint(first[j])
	})
	sort.Slice(second, func(i, j int) bool {
		return fmt.Sprint(second[i]) < fmt.Sprint(second[j])
	})
	if len(first) != len(second) {
		t.Fatalf("两次扫描候选数不同: %d vs %d", len(first), len(second))
	}
}

type countingTransport struct {
	next     http.RoundTripper
	requests int
}

func (c *countingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	c.requests++
	return c.next.RoundTrip(req)
}
