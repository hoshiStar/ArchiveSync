package tray

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"archivesync/server/internal/agent"
)

// MapStatus 把 agent 轮次状态 + 手动暂停翻译成托盘四态。
//
// 优先级：手动暂停 > agent 全局暂停 > 同步中 > 有问题 > 正常。
// （同步中优先于有问题：错误是「最近一轮失败」，但当前这一轮正在跑，
// 图标应先反映正在进行的事，这一轮的结果马上会覆盖错误态。）
func MapStatus(st agent.Status, manualPaused bool, manualReason string) (State, string) {
	if manualPaused {
		return StatePaused, manualReason
	}
	if st.Paused {
		return StatePaused, st.PauseReason
	}
	// 接力待处置（P0-4.2）：术语表里归入「有问题」（冲突、接力、失败需要
	// 用户处理）。优先于同步中——轮次开始回调每秒都置 CurrentTarget，若
	// syncing 优先，接力在稳态下每秒只剩几毫秒，四态机永远显示「同步中」
	//（2026-11-28 实机验证发现）；也优先于普通错误——接力是用户能一键
	// 处置的事，先展示它。
	if st.HandoffPending {
		return StateError, "接力待处置：云端有另一台设备的更新存档，等待选择"
	}
	if st.CurrentTarget != "" {
		return StateSyncing, st.CurrentTarget
	}
	if st.LastError != "" {
		return StateError, st.LastError
	}
	return StateIdle, ""
}

// Snapshot 是 status.json 的内容：托盘四态的可观察证据（任务卡证据项），也供
// 外部诊断脚本读取。全部字段使用术语表文案口径，不暴露内部枚举之外的东西。
type Snapshot struct {
	State         State  `json:"state"`
	Detail        string `json:"detail,omitempty"`
	LastSuccessAt string `json:"last_success_at,omitempty"` // RFC3339
	CurrentTarget string `json:"current_target,omitempty"`
	LastError     string `json:"last_error,omitempty"`
	UpdatedAt     string `json:"updated_at"` // RFC3339
}

const snapshotFileName = "status.json"

// WriteSnapshot 原子写 status.json（临时文件 + rename）。
func WriteSnapshot(stateDir string, snap Snapshot) error {
	if stateDir == "" {
		return errors.New("状态目录为空")
	}
	if snap.UpdatedAt == "" {
		snap.UpdatedAt = time.Now().Format(time.RFC3339)
	}
	raw, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return fmt.Errorf("序列化状态失败: %w", err)
	}
	path := filepath.Join(stateDir, snapshotFileName)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("创建状态目录失败: %w", err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return fmt.Errorf("写状态临时文件失败: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("落状态文件失败: %w", err)
	}
	return nil
}

// ReadSnapshot 读取 status.json；不存在返回零值快照（首次运行是正常路径）。
func ReadSnapshot(stateDir string) (Snapshot, error) {
	var snap Snapshot
	raw, err := os.ReadFile(filepath.Join(stateDir, snapshotFileName))
	if os.IsNotExist(err) {
		return snap, nil
	}
	if err != nil {
		return snap, fmt.Errorf("读取状态文件失败: %w", err)
	}
	if err := json.Unmarshal(raw, &snap); err != nil {
		return snap, fmt.Errorf("解析状态文件失败: %w", err)
	}
	return snap, nil
}
