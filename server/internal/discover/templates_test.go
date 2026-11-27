package discover

import (
	"testing"
)

// 模板库是本卡的核心资产：字段缺失或取值漂移会让向导（P0-1.3）
// 生成不合法的 target。这里对内嵌 templates.json 做全量校验。
func TestLoadTemplates(t *testing.T) {
	ts, err := LoadTemplates()
	if err != nil {
		t.Fatalf("LoadTemplates() error = %v", err)
	}
	if len(ts) < 6 {
		t.Fatalf("v1 模板至少 6 个，实际 %d 个", len(ts))
	}
	byID := map[string]Template{}
	for _, tmpl := range ts {
		if _, dup := byID[tmpl.ID]; dup {
			t.Errorf("模板 id 重复: %s", tmpl.ID)
		}
		byID[tmpl.ID] = tmpl
	}

	// v1 必须覆盖的 6 个游戏（按显示名断言，id 只是内部键）。
	wantNames := []string{
		"Elden Ring",
		"Stardew Valley",
		"Baldur's Gate 3",
		"Cyberpunk 2077",
		"Hollow Knight",
		"The Witcher 3",
	}
	for _, name := range wantNames {
		found := false
		for _, tmpl := range ts {
			if tmpl.Name == name {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("缺少模板: %s", name)
		}
	}

	for _, tmpl := range ts {
		if tmpl.Kind != "save" {
			t.Errorf("模板 %s kind = %q，必须是 save", tmpl.ID, tmpl.Kind)
		}
		if tmpl.ConflictPolicy != "handoff" {
			t.Errorf("模板 %s conflict_policy = %q，必须是 handoff", tmpl.ID, tmpl.ConflictPolicy)
		}
		if tmpl.Retention != "tiered" {
			t.Errorf("模板 %s retention = %q，必须是 tiered", tmpl.ID, tmpl.Retention)
		}
		switch tmpl.Mode {
		case ModeSingleFile, ModeMirrorDir:
		default:
			t.Errorf("模板 %s mode = %q 非法", tmpl.ID, tmpl.Mode)
		}
		if len(tmpl.Paths) == 0 {
			t.Errorf("模板 %s 没有任何 paths", tmpl.ID)
		}
		if len(tmpl.PauseWhenRunning) == 0 {
			t.Errorf("模板 %s 没有 pause_when_running，游戏运行时无法自动暂停", tmpl.ID)
		}
	}
}

// 每条 path 的 base 必须在支持的集合里，steam 类必须带 appid，
// os 标记只能是空/windows/darwin。坏一条就整库拒绝加载。
func TestValidateTemplates(t *testing.T) {
	valid := Template{
		ID: "demo", Name: "Demo", Kind: "save", Mode: ModeMirrorDir,
		ConflictPolicy: "handoff", Retention: "tiered",
		Paths:            []PathSpec{{Base: BaseAppData, Rel: "Demo"}},
		PauseWhenRunning: []string{"demo.exe"},
	}

	tests := []struct {
		name    string
		mutate  func(*Template)
		wantErr bool
	}{
		{"合法模板", func(_ *Template) {}, false},
		{"缺 id", func(t *Template) { t.ID = "" }, true},
		{"缺 name", func(t *Template) { t.Name = "" }, true},
		{"kind 不是 save", func(t *Template) { t.Kind = "doc" }, true},
		{"mode 非法", func(t *Template) { t.Mode = "sync_all" }, true},
		{"conflict_policy 非法", func(t *Template) { t.ConflictPolicy = "keep_both" }, true},
		{"retention 非法", func(t *Template) { t.Retention = "count" }, true},
		{"没有 paths", func(t *Template) { t.Paths = nil }, true},
		{"没有 pause_when_running", func(t *Template) { t.PauseWhenRunning = nil }, true},
		{"base 未知", func(t *Template) { t.Paths[0].Base = "registry" }, true},
		{"steam 类缺 appid", func(t *Template) {
			t.Paths[0] = PathSpec{Base: BaseSteamCompat, Rel: "Demo"}
		}, true},
		{"os 标记非法", func(t *Template) { t.Paths[0].OS = "linux" }, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpl := valid
			tt.mutate(&tmpl)
			err := validateTemplates([]Template{tmpl})
			if (err != nil) != tt.wantErr {
				t.Fatalf("validateTemplates() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

// 模板 paths[] 是声明式的相对路径，落到具体候选路径是纯字符串运算，
// 平台形状必须在这里锁死（Windows 用字符串 fixture 覆盖）。
func TestResolveTemplatePaths(t *testing.T) {
	winRoots := Roots{
		AppData:      `C:\Users\player\AppData\Roaming`,
		LocalAppData: `C:\Users\player\AppData\Local`,
		LocalLow:     `C:\Users\player\AppData\LocalLow`,
		Documents:    `C:\Users\player\Documents`,
		SavedGames:   `C:\Users\player\Saved Games`,
	}
	darwinRoots := Roots{
		AppData:   "/Users/player/Library/Application Support",
		Documents: "/Users/player/Documents",
	}

	tests := []struct {
		name     string
		template Template
		platform Platform
		roots    Roots
		want     []string
	}{
		{
			name: "Windows %APPDATA% 形状（Elden Ring）",
			template: Template{
				Paths: []PathSpec{{Base: BaseAppData, Rel: "EldenRing"}},
			},
			platform: PlatformWindows,
			roots:    winRoots,
			want:     []string{`C:\Users\player\AppData\Roaming\EldenRing`},
		},
		{
			name: "Windows %LOCALAPPDATA% 形状（Baldur's Gate 3）",
			template: Template{
				Paths: []PathSpec{{Base: BaseLocalAppData, Rel: "Larian Studios/Baldur's Gate 3/PlayerProfiles/Public/Savegames"}},
			},
			platform: PlatformWindows,
			roots:    winRoots,
			want:     []string{`C:\Users\player\AppData\Local\Larian Studios\Baldur's Gate 3\PlayerProfiles\Public\Savegames`},
		},
		{
			name: "Windows Saved Games 形状（Cyberpunk 2077）",
			template: Template{
				Paths: []PathSpec{{Base: BaseSavedGames, Rel: "CD Projekt Red/Cyberpunk 2077"}},
			},
			platform: PlatformWindows,
			roots:    winRoots,
			want:     []string{`C:\Users\player\Saved Games\CD Projekt Red\Cyberpunk 2077`},
		},
		{
			name: "Windows LocalLow（Hollow Knight）",
			template: Template{
				Paths: []PathSpec{{Base: BaseLocalLow, Rel: "Team Cherry/Hollow Knight", OS: "windows"}},
			},
			platform: PlatformWindows,
			roots:    winRoots,
			want:     []string{`C:\Users\player\AppData\LocalLow\Team Cherry\Hollow Knight`},
		},
		{
			name: "macOS Application Support 形状（Hollow Knight）",
			template: Template{
				Paths: []PathSpec{{Base: BaseAppData, Rel: "com.teamcherry.hollowknight", OS: "darwin"}},
			},
			platform: PlatformDarwin,
			roots:    darwinRoots,
			want:     []string{"/Users/player/Library/Application Support/com.teamcherry.hollowknight"},
		},
		{
			name: "Windows Documents 子目录（The Witcher 3）",
			template: Template{
				Paths: []PathSpec{{Base: BaseDocuments, Rel: "The Witcher 3/gamesaves", OS: "windows"}},
			},
			platform: PlatformWindows,
			roots:    winRoots,
			want:     []string{`C:\Users\player\Documents\The Witcher 3\gamesaves`},
		},
		{
			name: "os=windows 的路径在 darwin 上跳过",
			template: Template{
				Paths: []PathSpec{{Base: BaseSavedGames, Rel: "CD Projekt Red/Cyberpunk 2077", OS: "windows"}},
			},
			platform: PlatformDarwin,
			roots:    darwinRoots,
			want:     nil,
		},
		{
			name: "根为空（未安装/无该目录）不产生候选路径",
			template: Template{
				Paths: []PathSpec{{Base: BaseAppData, Rel: "EldenRing"}},
			},
			platform: PlatformWindows,
			roots:    Roots{},
			want:     nil,
		},
		{
			name: "Proton compatdata 展开到每个 Steam 库",
			template: Template{
				Paths: []PathSpec{{Base: BaseSteamCompat, AppID: 1245620, Rel: "EldenRing"}},
			},
			platform: PlatformWindows,
			roots: Roots{
				SteamLibraries: []SteamLibrary{
					{Root: `C:\Program Files (x86)\Steam`},
					{Root: `D:\SteamLibrary`},
				},
			},
			want: []string{
				`C:\Program Files (x86)\Steam\steamapps\compatdata\1245620\pfx\drive_c\users\steamuser\EldenRing`,
				`D:\SteamLibrary\steamapps\compatdata\1245620\pfx\drive_c\users\steamuser\EldenRing`,
			},
		},
		{
			name: "steam_userdata 展开到每个账号（listAccounts 为 nil 时不展开）",
			template: Template{
				Paths: []PathSpec{{Base: BaseSteamUserdata, AppID: 413150}},
			},
			platform: PlatformWindows,
			roots: Roots{
				SteamLibraries: []SteamLibrary{
					{Root: `C:\Program Files (x86)\Steam`, Userdata: `C:\Program Files (x86)\Steam\userdata`},
				},
			},
			want: nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := resolveTemplatePaths(&tt.template, &tt.roots, tt.platform, nil)
			if len(got) != len(tt.want) {
				t.Fatalf("resolveTemplatePaths() = %v, want %v", got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Errorf("resolveTemplatePaths()[%d] = %q, want %q", i, got[i], tt.want[i])
				}
			}
		})
	}
}

// steam_userdata 需要枚举 userdata/<account>；账号目录里出现符号链接环时
// 必须跳过而不是死循环。
func TestListSteamUserdataAccounts(t *testing.T) {
	tmp := t.TempDir()
	userdata := tmp + "/userdata"
	mkdirs(t, tmp, "userdata/12345678", "userdata/87654321")
	writeFile(t, userdata+"/12345678/keep", "x") // 普通文件不是账号目录
	if err := symlink(userdata, userdata+"/loop"); err != nil {
		t.Fatalf("创建符号链接失败: %v", err)
	}

	got := listAccounts(userdata)
	want := []string{"12345678", "87654321"}
	if len(got) != len(want) {
		t.Fatalf("listAccounts() = %v, want %v（文件与符号链接都不是账号）", got, want)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Errorf("listAccounts()[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}
