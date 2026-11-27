package discover

import "testing"

// Steam 的 libraryfolders.vdf 是本卡唯一需要解析的外部格式。
// 用自写最小 KV 解析器（不引第三方依赖），这里锁住它的行为边界。
func TestParseVDF(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantErr bool
		check   func(t *testing.T, top map[string]any)
	}{
		{
			name: "标准 libraryfolders.vdf（嵌套块 + 转义反斜杠 + 注释）",
			input: "\"libraryfolders\"\n" +
				"{\n" +
				"\t// 注释应被忽略\n" +
				"\t\"0\"\n" +
				"\t{\n" +
				"\t\t\"path\"\t\t\"C:\\\\Program Files (x86)\\\\Steam\"\n" +
				"\t\t\"label\"\t\"Library 0\"\n" +
				"\t}\n" +
				"\t\"1\"\n" +
				"\t{\n" +
				"\t\t\"path\"\t\"D:\\\\SteamLibrary\"\n" +
				"\t}\n" +
				"}\n",
			check: func(t *testing.T, top map[string]any) {
				lf, ok := top["libraryfolders"].(map[string]any)
				if !ok {
					t.Fatalf("顶层缺 libraryfolders 块: %#v", top)
				}
				e0, ok := lf["0"].(map[string]any)
				if !ok {
					t.Fatalf("libraryfolders 缺 \"0\" 块: %#v", lf)
				}
				if got, _ := e0["path"].(string); got != `C:\Program Files (x86)\Steam` {
					t.Errorf("path 0 = %q, want %q", got, `C:\Program Files (x86)\Steam`)
				}
				e1, ok := lf["1"].(map[string]any)
				if !ok {
					t.Fatalf("libraryfolders 缺 \"1\" 块: %#v", lf)
				}
				if got, _ := e1["path"].(string); got != `D:\SteamLibrary` {
					t.Errorf("path 1 = %q, want %q", got, `D:\SteamLibrary`)
				}
			},
		},
		{
			name:  "转义引号",
			input: "\"a\"\n{\n\"b\"\t\"say \\\"hi\\\"\"\n}\n",
			check: func(t *testing.T, top map[string]any) {
				blk := top["a"].(map[string]any)
				if got := blk["b"]; got != `say "hi"` {
					t.Errorf("b = %q, want %q", got, `say "hi"`)
				}
			},
		},
		{
			name:    "花括号未闭合",
			input:   "\"a\"\n{\n\"b\"\t\"1\"\n",
			wantErr: true,
		},
		{
			name:    "引号未闭合",
			input:   "\"a\"\t\"unclosed\n",
			wantErr: true,
		},
		{
			name:    "多余的右花括号",
			input:   "\"a\"\t\"1\"\n}\n",
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			top, err := parseVDF([]byte(tt.input))
			if (err != nil) != tt.wantErr {
				t.Fatalf("parseVDF() error = %v, wantErr %v", err, tt.wantErr)
			}
			if !tt.wantErr && tt.check != nil {
				tt.check(t, top)
			}
		})
	}
}

// 从解析结果里按数字序提取库路径；path 缺失的块跳过。
func TestSteamLibraryPaths(t *testing.T) {
	top, err := parseVDF([]byte(
		"\"libraryfolders\"\n{\n" +
			"\"1\"\n{\n\"path\"\t\"D:\\\\SteamLibrary\"\n}\n" +
			"\"0\"\n{\n\"path\"\t\"C:\\\\Steam\"\n}\n" +
			"\"2\"\n{\n\"name\"\t\"no path here\"\n}\n" +
			"}\n"))
	if err != nil {
		t.Fatalf("parseVDF() error = %v", err)
	}
	got := steamLibraryPaths(top)
	want := []string{`C:\Steam`, `D:\SteamLibrary`}
	if len(got) != len(want) {
		t.Fatalf("steamLibraryPaths() = %v, want %v", got, want)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Errorf("steamLibraryPaths()[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

// 真实文件读取 + 主库userdata 目录标记。
func TestLoadSteamLibraries(t *testing.T) {
	t.Run("vdf 文件不存在 → 按未安装 Steam 处理", func(t *testing.T) {
		dir := t.TempDir()
		libs, err := LoadSteamLibraries(PlatformDarwin, dir)
		if err != nil {
			t.Fatalf("LoadSteamLibraries() error = %v", err)
		}
		if len(libs) != 0 {
			t.Errorf("无 vdf 时应返回空库列表，实际 %v", libs)
		}
	})

	t.Run("vdf 损坏 → 返回错误由调用方按未安装处理", func(t *testing.T) {
		dir := t.TempDir()
		mkdirs(t, dir, "steamapps")
		writeFile(t, dir+"/steamapps/libraryfolders.vdf", "\"broken\" {\n")
		if _, err := LoadSteamLibraries(PlatformDarwin, dir); err == nil {
			t.Fatal("损坏 vdf 应返回错误")
		}
	})

	t.Run("主库自身进列表且带 userdata", func(t *testing.T) {
		dir := t.TempDir()
		mkdirs(t, dir, "steamapps")
		writeFile(t, dir+"/steamapps/libraryfolders.vdf",
			"\"libraryfolders\"\n{\n\"1\"\n{\n\"path\"\t\"/other/Library\"\n}\n}\n")
		libs, err := LoadSteamLibraries(PlatformDarwin, dir)
		if err != nil {
			t.Fatalf("LoadSteamLibraries() error = %v", err)
		}
		if len(libs) != 2 {
			t.Fatalf("应有 2 个库（主库 + vdf 里的 1 个），实际 %d: %v", len(libs), libs)
		}
		var primary *SteamLibrary
		for i := range libs {
			if libs[i].Root == dir {
				primary = &libs[i]
			}
		}
		if primary == nil {
			t.Fatalf("主库 %s 不在列表里: %v", dir, libs)
		}
		if primary.Userdata != dir+"/userdata" {
			t.Errorf("主库 userdata = %q, want %q", primary.Userdata, dir+"/userdata")
		}
	})
}
