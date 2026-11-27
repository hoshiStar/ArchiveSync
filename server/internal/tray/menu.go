package tray

// MenuAction 是托盘菜单项的动作标识。cmd/archivesync-tray 按顺序取 MenuItems()
// 建菜单，再按 Action 接线；文案是用户可见口径，统一走任务卡术语表。
type MenuAction int

const (
	// MenuOpenSettings 打开设置（本地 Web 页；页面本体在 P0-1.3 实现）。
	MenuOpenSettings MenuAction = iota
	// MenuBackupNow 立即备份：唤醒 agent 马上跑一轮。
	MenuBackupNow
	// MenuPauseOneHour 暂停 1 小时（pause.json 落盘 until）。
	MenuPauseOneHour
	// MenuPauseUntilGameExit 暂停到游戏退出（pause.json 落盘 until_game_exit）。
	MenuPauseUntilGameExit
	// MenuResume 恢复备份：解除手动暂停并立即补传。
	MenuResume
	// MenuOpenHistory 查看历史（本地 Web 页入口；页面本体在 P0-1.3 实现）。
	MenuOpenHistory
	// MenuViewHandoff 查看接力（P0-4.2）：云端有更新的存档等待选择时的手动
	// 处置入口。忽略后 24 小时不再自动弹出，但这里始终可打开。
	MenuViewHandoff
	// MenuOpenLog 打开日志文件。
	MenuOpenLog
	// MenuQuit 退出托盘。
	MenuQuit
)

// MenuItem 是一条菜单的规格。
type MenuItem struct {
	Action  MenuAction
	Title   string
	Tooltip string
}

// MenuItems 返回托盘菜单完整规格，顺序即显示顺序（任务卡 P0-1.1 第 6 条）。
// 「恢复备份」插在两个暂停项之后：它平时置灰，暂停期间才可用。
func MenuItems() []MenuItem {
	return []MenuItem{
		{Action: MenuOpenSettings, Title: "打开设置", Tooltip: "设置页由首次向导提供（P0-1.3）"},
		{Action: MenuBackupNow, Title: "立即备份", Tooltip: "现在就同步一遍所有目标"},
		{Action: MenuPauseOneHour, Title: "暂停 1 小时", Tooltip: "1 小时内不上传，到期自动恢复"},
		{Action: MenuPauseUntilGameExit, Title: "暂停到游戏退出", Tooltip: "游戏退出后自动恢复备份"},
		{Action: MenuResume, Title: "恢复备份", Tooltip: "解除暂停并立即补传"},
		{Action: MenuOpenHistory, Title: "查看历史", Tooltip: "历史版本浏览由首次向导提供（P0-1.3）"},
		{Action: MenuViewHandoff, Title: "查看接力", Tooltip: "云端有更新的存档等待选择时，从这里打开处置卡片"},
		{Action: MenuOpenLog, Title: "打开日志", Tooltip: "查看 agent 与托盘日志"},
		{Action: MenuQuit, Title: "退出", Tooltip: "退出 ArchiveSync 托盘"},
	}
}
