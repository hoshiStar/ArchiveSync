package tray

import (
	"testing"
)

// TestTitleFor 校验四态的用户可见文案走术语表口径（正常/同步中/已暂停/有问题）。
// MapStatus 与快照往返已由 state_test.go 覆盖。
func TestTitleFor(t *testing.T) {
	tests := []struct {
		s    State
		want string
	}{
		{StateIdle, "正常"},
		{StateSyncing, "同步中"},
		{StatePaused, "已暂停"},
		{StateError, "有问题"},
	}
	for _, tt := range tests {
		if got := TitleFor(tt.s); got != tt.want {
			t.Errorf("TitleFor(%q) = %q, want %q", tt.s, got, tt.want)
		}
	}
}

func TestSnapshotMissingFileIsZeroValue(t *testing.T) {
	got, err := ReadSnapshot(t.TempDir())
	if err != nil {
		t.Fatalf("首次运行读取 status.json 不应报错: %v", err)
	}
	if got.State != "" {
		t.Fatalf("零值快照 state = %q", got.State)
	}
}

func TestSnapshotRequiresStateDir(t *testing.T) {
	if err := WriteSnapshot("", Snapshot{}); err == nil {
		t.Fatal("空状态目录应报错")
	}
}
