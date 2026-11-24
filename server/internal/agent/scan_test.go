package agent

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestScannerRequiresStability 覆盖三道闸里的后两道：静默期与双采样。
func TestScannerRequiresStability(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ER0000.sl2")
	if err := os.WriteFile(path, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}

	target := Target{ID: "er", LocalPath: path, RemoteFolderID: "f", RemoteLogicalPath: "/GameSaves/ER/ER0000.sl2", Mode: ModeSingleFile}
	sc := NewScanner(target, 3*time.Second)
	now := time.Now()

	ready, _, err := sc.Ready(now)
	if err != nil {
		t.Fatal(err)
	}
	if len(ready) != 0 {
		t.Fatalf("第一次观测不该放行（Seen=1），实际 %d 个", len(ready))
	}

	ready, _, err = sc.Ready(now.Add(1 * time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if len(ready) != 0 {
		t.Fatalf("静默期未满不该放行，实际 %d 个", len(ready))
	}

	ready, _, err = sc.Ready(now.Add(3 * time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if len(ready) != 1 || ready[0].Rel != "ER0000.sl2" {
		t.Fatalf("静默期满且两次采样一致应放行，实际 %+v", ready)
	}
}

// TestScannerResetsOnChange 覆盖「写了一半又继续写」：文件一变就要重新计时。
func TestScannerResetsOnChange(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "slot1.dat")
	if err := os.WriteFile(path, []byte("partial"), 0o644); err != nil {
		t.Fatal(err)
	}
	target := Target{ID: "t", LocalPath: dir, RemoteFolderID: "f", RemoteLogicalPath: "/S", Mode: ModeMirrorDir}
	sc := NewScanner(target, 3*time.Second)
	now := time.Now()

	sc.Ready(now)
	sc.Ready(now.Add(2 * time.Second))

	// 2s 时文件又长了（游戏继续写），第三轮不能放行。
	if err := os.WriteFile(path, []byte("partial-more"), 0o644); err != nil {
		t.Fatal(err)
	}
	ready, _, err := sc.Ready(now.Add(3 * time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if len(ready) != 0 {
		t.Fatalf("文件刚变过，不该放行，实际 %+v", ready)
	}

	// 变化发生在 3s 这一轮，所以静默期要到 6s 才满。
	ready, _, _ = sc.Ready(now.Add(6 * time.Second))
	if len(ready) != 1 {
		t.Fatalf("静默期重新满后应放行，实际 %+v", ready)
	}
}

// TestScannerFiltersTempAndGlobs 覆盖第一闸与 ignore_globs。
func TestScannerFiltersTempAndGlobs(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"slot1.sav":     "a",
		"slot1.sav.tmp": "b",
		"debug.log":     "c",
		"notes.txt":     "d",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub", "slot2.sav"), []byte("e"), 0o644); err != nil {
		t.Fatal(err)
	}

	target := Target{
		ID: "t", LocalPath: dir, RemoteFolderID: "f", RemoteLogicalPath: "/Saves",
		Mode:        ModeMirrorDir,
		IgnoreGlobs: []string{"*.log", "notes.txt"},
	}
	sc := NewScanner(target, 0)
	now := time.Now()
	sc.Ready(now)
	ready, _, err := sc.Ready(now.Add(100 * time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range ready {
		got = append(got, c.Rel)
	}
	want := []string{"slot1.sav", "sub/slot2.sav"}
	if len(got) != len(want) {
		t.Fatalf("放行文件不对：got %v want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("放行文件不对：got %v want %v", got, want)
		}
	}
}

func TestRemoteLogicalPathFor(t *testing.T) {
	single := Target{LocalPath: "/x/ER0000.sl2", RemoteLogicalPath: "/GameSaves/ER0000.sl2", Mode: ModeSingleFile}
	if got := RemoteLogicalPathFor(single, "ER0000.sl2"); got != "/GameSaves/ER0000.sl2" {
		t.Fatalf("单文件路径应为配置值，实际 %s", got)
	}
	dir := Target{LocalPath: "/x/EldenRing", RemoteLogicalPath: "/GameSaves/EldenRing/", Mode: ModeMirrorDir}
	if got := RemoteLogicalPathFor(dir, "sub/slot1.sl2"); got != "/GameSaves/EldenRing/sub/slot1.sl2" {
		t.Fatalf("目录镜像应拼接相对路径，实际 %s", got)
	}
}
