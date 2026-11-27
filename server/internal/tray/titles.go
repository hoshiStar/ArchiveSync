package tray

// TitleFor 是四态的用户可见文案，口径来自任务卡术语表：
// 正常 / 同步中 / 已暂停 / 有问题。菜单、tooltip 与通知统一取这里。
func TitleFor(s State) string {
	switch s {
	case StateIdle:
		return "正常"
	case StateSyncing:
		return "同步中"
	case StatePaused:
		return "已暂停"
	case StateError:
		return "有问题"
	default:
		return "正常"
	}
}
