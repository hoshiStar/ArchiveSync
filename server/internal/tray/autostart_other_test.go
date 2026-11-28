//go:build !windows && !darwin

package tray

import (
	"errors"
	"testing"
)

// TestAutostartUnsupported 其他平台 stub：注册一律返回「不支持」，
// Sync 把它记成失败原因而不 panic（go build ./... 在 linux 上必须通过）。
func TestAutostartUnsupported(t *testing.T) {
	reg := newAutostartRegistrar(AutostartOptions{ExePath: "/usr/bin/tray"})
	if err := reg.Register(); !errors.Is(err, ErrAutostartUnsupported) {
		t.Fatalf("Register 应返回 ErrAutostartUnsupported，got %v", err)
	}
	if err := reg.Unregister(); !errors.Is(err, ErrAutostartUnsupported) {
		t.Fatalf("Unregister 应返回 ErrAutostartUnsupported，got %v", err)
	}
	if _, err := reg.Registered(); !errors.Is(err, ErrAutostartUnsupported) {
		t.Fatalf("Registered 应返回 ErrAutostartUnsupported，got %v", err)
	}
}
