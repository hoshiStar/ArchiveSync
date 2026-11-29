//go:build windows

package tray

import (
	"errors"
	"fmt"
	"strings"

	"golang.org/x/sys/windows/registry"
)

// runKey 把开机自启写进当前用户的 Run 键：
// HKCU\Software\Microsoft\Windows\CurrentVersion\Run，值名 ArchiveSync Tray，
// 值为带引号的托盘 exe 绝对路径（加上启动参数）。HKCU 不需要管理员权限。
type runKey struct {
	keyPath string
	name    string
	exe     string
	args    []string
	store   runKeyStore
}

// runKeyStore 是注册表访问的最小抽象：生产用 registry.RunStore（真注册表），
// 测试换成落在 .work 临时目录的文件替身，不碰真实 Run 键。
type runKeyStore interface {
	Get(name string) (string, error) // 值不存在 → errValueNotFound
	Set(name, value string) error
	Delete(name string) error
}

func newAutostartRegistrar(opts AutostartOptions) AutostartRegistrar {
	exe, err := resolveExePath(opts.ExePath)
	if err != nil {
		return failedRegistrar{err}
	}
	keyPath := opts.RunKeyPath
	if keyPath == "" {
		keyPath = AutostartRunKeyPath
	}
	name := opts.RunValueName
	if name == "" {
		name = AutostartRunValueName
	}
	return &runKey{keyPath: keyPath, name: name, exe: exe, args: opts.Args, store: registryRunStore{keyPath: keyPath}}
}

func (r *runKey) Registered() (bool, error) {
	_, err := r.store.Get(r.name)
	if errors.Is(err, errValueNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// runValue 拼 Run 键值：exe 恒定加引号；-config 的路径恒定加引号——配置路径
// 含空格时未加引号会被 CommandLineToArgvW 拆参，路径不以有无空格为前提
//（TestRunKeyRegister 锁定该契约）；其余参数只在含空白时加引号。
func runValue(exe string, args []string) string {
	quoted := make([]string, 0, len(args)+1)
	quoted = append(quoted, quoteArg(exe, true))
	for i, a := range args {
		force := i > 0 && args[i-1] == "-config"
		quoted = append(quoted, quoteArg(a, force))
	}
	return strings.Join(quoted, " ")
}

func (r *runKey) Register() error {
	want := runValue(r.exe, r.args)
	cur, err := r.store.Get(r.name)
	if err == nil && cur == want {
		return nil // 幂等：值一致不重写
	}
	if err != nil && !errors.Is(err, errValueNotFound) {
		return err
	}
	if err := r.store.Set(r.name, want); err != nil {
		return fmt.Errorf("写入注册表 Run 键失败: %w", err)
	}
	return nil
}

func (r *runKey) Unregister() error {
	if err := r.store.Delete(r.name); err != nil {
		return fmt.Errorf("删除注册表 Run 键失败: %w", err)
	}
	return nil
}

// registryRunStore 是真实注册表实现（HKCU）。
type registryRunStore struct{ keyPath string }

func (s registryRunStore) Get(name string) (string, error) {
	k, err := registry.OpenKey(registry.CURRENT_USER, s.keyPath, registry.QUERY_VALUE)
	if errors.Is(err, registry.ErrNotExist) {
		return "", errValueNotFound // 键都没有 = 未注册
	}
	if err != nil {
		return "", err
	}
	defer k.Close()
	val, _, err := k.GetStringValue(name)
	if errors.Is(err, registry.ErrNotExist) {
		return "", errValueNotFound
	}
	return val, err
}

func (s registryRunStore) Set(name, value string) error {
	// Run 键正常已存在；CREATE_SUB_KEY 只在键缺失时补建（如测试指向的空路径）。
	k, _, err := registry.CreateKey(registry.CURRENT_USER, s.keyPath, registry.SET_VALUE|registry.QUERY_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	return k.SetStringValue(name, value)
}

func (s registryRunStore) Delete(name string) error {
	k, err := registry.OpenKey(registry.CURRENT_USER, s.keyPath, registry.SET_VALUE)
	if errors.Is(err, registry.ErrNotExist) {
		return nil // 键不存在视为已注销（幂等）
	}
	if err != nil {
		return err
	}
	defer k.Close()
	if err := k.DeleteValue(name); err != nil && !errors.Is(err, registry.ErrNotExist) {
		return err
	}
	return nil
}

// failedRegistrar 把构造期的错误延迟成每次调用都返回同一个原因。
type failedRegistrar struct{ err error }

func (f failedRegistrar) Registered() (bool, error) { return false, f.err }
func (f failedRegistrar) Register() error           { return f.err }
func (f failedRegistrar) Unregister() error         { return f.err }
