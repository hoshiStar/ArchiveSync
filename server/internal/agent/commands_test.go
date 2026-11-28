package agent

// P1-2.2 Agent 指令执行器与回执的测试。
//
// 覆盖任务卡验收清单的可自动化项（双 agent httptest 集成沿用 P0-4.1 双 state 模式，
// 服务端行为按契约 §4.5 用桩实现）：
//  1. state.json 的 commands_seq 游标：落盘回读，旧 state 无字段按 0 处理；
//  2. client 指令 API：路径 / 字段 / 错误码映射严格按契约 §4.5；
//  3. 全链路：发起 → 拉取 → accept → 回滚 → 下载校验替换 → complete，
//     本地文件哈希 == 目标版本哈希；
//  4. PC「离线」期间指令保持排队（等待 PC 上线），恢复拉取后 60 秒内执行完成
//     （可控时钟断言）；
//  5. 游戏运行中 → 回执 game_running，本地文件未动；
//  6. 手动暂停期间不执行、解除后执行；
//  7. 回滚失败 / 内容哈希不一致 → 失败回执且本地原子性保持；
//  8. accept 幂等：执行期间重复拉取不产生第二次 accept / 第二次执行；
//  9. 上一进程崩溃残留的 running 指令：租约未超时等待、超时后重新接手执行
//     （契约 4.5.6 至少一次语义），游标始终不越过未终态指令。

import (
	"os"
	"path/filepath"
	"testing"
)

// ---------------------------------------------------------------------------
// state.json 的 commands_seq（提交 1）
// ---------------------------------------------------------------------------

func TestStateCommandsSeqRoundTrip(t *testing.T) {
	dir := t.TempDir()
	st, err := LoadState(dir)
	if err != nil {
		t.Fatal(err)
	}
	st.CommandsSeq = 41
	if err := st.Save(); err != nil {
		t.Fatal(err)
	}
	again, err := LoadState(dir)
	if err != nil {
		t.Fatal(err)
	}
	if again.CommandsSeq != 41 {
		t.Fatalf("commands_seq 落盘回读 = %d，期望 41", again.CommandsSeq)
	}
}

func TestStateCommandsSeqOldFileDefaultsZero(t *testing.T) {
	// P0 时代的 state.json 没有 commands_seq 字段：按 0 处理，行为不变。
	dir := t.TempDir()
	old := `{"version":1,"targets":{},"changelog_seq":7}`
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := LoadState(dir)
	if err != nil {
		t.Fatal(err)
	}
	if st.CommandsSeq != 0 {
		t.Fatalf("旧 state 的 commands_seq = %d，期望按 0 处理", st.CommandsSeq)
	}
	if st.ChangelogSeq != 7 {
		t.Fatalf("旧 state 的 changelog_seq = %d，期望 7（其他字段不受影响）", st.ChangelogSeq)
	}
}
