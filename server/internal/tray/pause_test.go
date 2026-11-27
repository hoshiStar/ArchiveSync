package tray

import (
	"testing"
	"time"
)

func TestPauseStore_ExpiredUntilCleanedOnLoad(t *testing.T) {
	dir := t.TempDir()
	store, err := LoadPause(dir)
	if err != nil {
		t.Fatalf("LoadPause: %v", err)
	}
	if err := store.PauseUntil(time.Now().Add(-time.Hour)); err != nil {
		t.Fatalf("PauseUntil: %v", err)
	}
	reloaded, err := LoadPause(dir)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if active, _ := reloaded.Active(time.Now()); active {
		t.Fatal("过期 until 加载后不应生效")
	}
	// 文件应已被清理：下一次加载拿到的是干净状态。
	again, err := LoadPause(dir)
	if err != nil {
		t.Fatalf("再次加载: %v", err)
	}
	if p := again.Current(); !p.Until.IsZero() || p.UntilGameExit {
		t.Fatalf("过期文件应被清理，Current = %+v", p)
	}
}
