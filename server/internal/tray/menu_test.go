package tray

import "testing"

// 菜单规格是 cmd/archivesync-tray 接线的唯一来源：顺序与文案以任务卡 P0-1.1
// 第 6 条为准（打开设置、立即备份、暂停 1 小时、暂停到游戏退出、查看历史、
// 打开日志、退出）。恢复备份是暂停的解除入口（验收项「恢复后 60 秒内补传」），
// 插在两个暂停项之后。

func TestMenuItems_OrderAndTitles(t *testing.T) {
	want := []struct {
		action MenuAction
		title  string
	}{
		{MenuOpenSettings, "打开设置"},
		{MenuBackupNow, "立即备份"},
		{MenuPauseOneHour, "暂停 1 小时"},
		{MenuPauseUntilGameExit, "暂停到游戏退出"},
		{MenuResume, "恢复备份"},
		{MenuOpenHistory, "查看历史"},
		{MenuViewHandoff, "查看接力"},
		{MenuOpenLog, "打开日志"},
		{MenuQuit, "退出"},
	}
	items := MenuItems()
	if len(items) != len(want) {
		t.Fatalf("菜单项数量 = %d, want %d（%v）", len(items), len(want), items)
	}
	for i, w := range want {
		if items[i].Action != w.action || items[i].Title != w.title {
			t.Fatalf("菜单第 %d 项 = {%v %q}, want {%v %q}", i, items[i].Action, items[i].Title, w.action, w.title)
		}
	}
}

func TestMenuItems_TitlesUseGlossary(t *testing.T) {
	// 术语表口径：用户可见文案不出现内部枚举与英文黑话。
	banned := []string{"ver_", "queuedUpload", "object_id", "handoff", "error", "pending"}
	for _, it := range MenuItems() {
		for _, b := range banned {
			if containsFold(it.Title, b) {
				t.Fatalf("菜单项 %q 含禁用词 %q", it.Title, b)
			}
		}
	}
}

func containsFold(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if equalFold(s[i:i+len(sub)], sub) {
			return true
		}
	}
	return false
}

func equalFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca, cb := a[i], b[i]
		if 'A' <= ca && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if 'A' <= cb && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}
