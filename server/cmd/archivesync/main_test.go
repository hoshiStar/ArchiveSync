package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeFile 是测试里的写文件小工具。
func writeFile(t *testing.T, path string, body []byte) {
	t.Helper()
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatalf("写测试文件 %s 失败: %v", path, err)
	}
}

// withArgs 在测试期间替换 os.Args，函数返回后恢复。
func withArgs(t *testing.T, args ...string) {
	t.Helper()
	old := os.Args
	os.Args = append([]string{"archivesync"}, args...)
	t.Cleanup(func() { os.Args = old })
}

// clearConfigEnv 清掉可能影响测试的环境变量，并在结束后恢复。
func clearConfigEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{envListenAddr, envDataDir, envConfigFile, envLogFile, envRetention, envTokenTTL} {
		old, had := os.LookupEnv(name)
		os.Unsetenv(name)
		t.Cleanup(func() {
			if had {
				os.Setenv(name, old)
			} else {
				os.Unsetenv(name)
			}
		})
	}
}

// TestLoadConfigDefaults 验证没有任何配置来源时使用内置默认值，
// 且默认监听地址是回环（不能是对外网卡）。
func TestLoadConfigDefaults(t *testing.T) {
	clearConfigEnv(t)
	dir := t.TempDir()
	withArgs(t)
	t.Chdir(dir)

	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig 失败: %v", err)
	}
	if cfg.ListenAddr != defaultListenAddr {
		t.Errorf("ListenAddr = %q，期望 %q", cfg.ListenAddr, defaultListenAddr)
	}
	if cfg.DataDir != defaultDataDir {
		t.Errorf("DataDir = %q，期望 %q", cfg.DataDir, defaultDataDir)
	}
	if !strings.HasPrefix(cfg.ListenAddr, "127.0.0.1:") {
		t.Errorf("默认监听地址 %q 不是回环，会把服务暴露到局域网", cfg.ListenAddr)
	}
}

// TestLoadConfigReadsFileWithBOM 是一条真实缺陷的回归测试。
//
// Windows 记事本与 PowerShell 5.1 的 `Set-Content -Encoding UTF8` 默认写 UTF-8 BOM，
// 而 json.Unmarshal 遇到 BOM 会报 `invalid character '\ufeff' looking for beginning of value`。
// 实测：带 BOM 的配置文件会导致服务直接启动失败。修复后必须能正常读。
func TestLoadConfigReadsFileWithBOM(t *testing.T) {
	clearConfigEnv(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "archivesync.json")

	bom := []byte{0xEF, 0xBB, 0xBF}
	body := append(bom, []byte(`{"listen_addr":"127.0.0.1:19999","data_dir":"bomdata"}`)...)
	writeFile(t, path, body)

	withArgs(t, "-config", path)
	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("带 BOM 的配置文件读取失败: %v", err)
	}
	if cfg.ListenAddr != "127.0.0.1:19999" {
		t.Errorf("ListenAddr = %q，期望 127.0.0.1:19999", cfg.ListenAddr)
	}
	if cfg.DataDir != "bomdata" {
		t.Errorf("DataDir = %q，期望 bomdata", cfg.DataDir)
	}
}

// TestLoadConfigPrecedence 验证优先级：命令行 > 环境变量 > 配置文件 > 默认值。
// 这条是运维最常用的路径（配置写文件、临时用环境变量或参数覆盖）。
func TestLoadConfigPrecedence(t *testing.T) {
	clearConfigEnv(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "archivesync.json")
	writeFile(t, path, []byte(`{"listen_addr":"127.0.0.1:19001","data_dir":"filedata"}`))

	// 只有配置文件。
	withArgs(t, "-config", path)
	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig 失败: %v", err)
	}
	if cfg.ListenAddr != "127.0.0.1:19001" || cfg.DataDir != "filedata" {
		t.Fatalf("配置文件未生效: ListenAddr=%q DataDir=%q", cfg.ListenAddr, cfg.DataDir)
	}

	// 环境变量应覆盖配置文件。
	os.Setenv(envListenAddr, "127.0.0.1:19002")
	os.Setenv(envDataDir, "envdata")
	cfg, err = loadConfig()
	if err != nil {
		t.Fatalf("loadConfig 失败: %v", err)
	}
	if cfg.ListenAddr != "127.0.0.1:19002" || cfg.DataDir != "envdata" {
		t.Fatalf("环境变量未覆盖配置文件: ListenAddr=%q DataDir=%q", cfg.ListenAddr, cfg.DataDir)
	}

	// 命令行参数应覆盖环境变量。
	withArgs(t, "-config", path, "-listen", "127.0.0.1:19003", "-data-dir", "flagdata")
	cfg, err = loadConfig()
	if err != nil {
		t.Fatalf("loadConfig 失败: %v", err)
	}
	if cfg.ListenAddr != "127.0.0.1:19003" || cfg.DataDir != "flagdata" {
		t.Fatalf("命令行参数未覆盖环境变量: ListenAddr=%q DataDir=%q", cfg.ListenAddr, cfg.DataDir)
	}
}

// TestLoadConfigRejectsEmptyListenAddr 验证空监听地址被拒绝。
//
// 理由：net.Listen("") 监听所有网卡。若静默放行，一个手误的空值就把明文服务暴露到局域网。
func TestLoadConfigRejectsEmptyListenAddr(t *testing.T) {
	clearConfigEnv(t)
	dir := t.TempDir()
	withArgs(t, "-listen", " ", "-data-dir", "x")
	t.Chdir(dir)

	if _, err := loadConfig(); err == nil {
		t.Fatal("空监听地址竟然通过了校验，应被拒绝")
	}
}

// TestLoadConfigRejectsEmptyDataDir 验证空数据目录被拒绝。
func TestLoadConfigRejectsEmptyDataDir(t *testing.T) {
	clearConfigEnv(t)
	dir := t.TempDir()
	withArgs(t, "-listen", "127.0.0.1:1234", "-data-dir", "  ")
	t.Chdir(dir)

	if _, err := loadConfig(); err == nil {
		t.Fatal("空数据目录竟然通过了校验，应被拒绝")
	}
}

// TestLoadConfigPortOnlyListenAddr 验证只写端口时补上回环主机，
// 避免用户写 ":8080" 就把服务绑到所有网卡。
func TestLoadConfigPortOnlyListenAddr(t *testing.T) {
	clearConfigEnv(t)
	dir := t.TempDir()
	withArgs(t, "-listen", ":19005", "-data-dir", filepath.Join(dir, "d"))

	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig 失败: %v", err)
	}
	if cfg.ListenAddr != "127.0.0.1:19005" {
		t.Errorf("ListenAddr = %q，期望 127.0.0.1:19005（只写端口应补回环主机）", cfg.ListenAddr)
	}
}

// TestLoadConfigRejectsMalformedJSON 验证配置文件语法错误要报错，
// 不能带着半截配置启动（会让人误以为配好了）。
func TestLoadConfigRejectsMalformedJSON(t *testing.T) {
	clearConfigEnv(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "bad.json")
	writeFile(t, path, []byte(`{"listen_addr": `))

	withArgs(t, "-config", path)
	if _, err := loadConfig(); err == nil {
		t.Fatal("语法错误的配置文件竟然被接受了")
	}
}

// TestLoadConfigMissingFileIsOK 验证配置文件不存在不算错误（纯环境变量部署合法）。
func TestLoadConfigMissingFileIsOK(t *testing.T) {
	clearConfigEnv(t)
	dir := t.TempDir()
	withArgs(t, "-config", filepath.Join(dir, "nope.json"))

	if _, err := loadConfig(); err != nil {
		t.Fatalf("配置文件不存在时不应报错，实际: %v", err)
	}
}
