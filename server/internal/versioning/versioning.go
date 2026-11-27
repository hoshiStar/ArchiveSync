// Package versioning 负责对象版本的保留策略：哪些版本留、哪些版本裁。
//
// 这里只放「判定」——纯函数，不碰数据库也不碰磁盘。真正删行由
// internal/metadata、真正删文件由 internal/api 的编排层完成，原因是
// 删磁盘文件必须发生在数据库事务之外（事务只能回滚数据库，删掉的文件回不来）。
// 把判定与副作用分开，才能让「留哪些」这条产品规则被单独测透。
//
// 保留策略按目标类型区分（设计文档 v1.4 第 14 节第 6 条「版本与回收站」）：
//   - 文档类目标（count）：保留最近 MaxVersions 个版本，当前版本永不删。
//   - 存档类目标（tiered）：最近 Recent 个 recent 环 + 近 1 小时每 10 分钟
//     1 个 + 近 24 小时每小时 1 个 + 近 30 天每天 1 个检查点；手动 pin
//     （manual）与恢复前快照（pre_restore）不参与裁剪。
//   - 单对象历史总量上限 MaxBytes（默认 2 GiB），超限按 日→小时→10 分钟→
//     recent 的顺序从最旧开始裁，current/pinned/pre_restore 不裁。
//   - 回收站保留 30 天；删除一律先进墓碑，因此没有阻断式二次确认。
//   - 所有时间计算一律用 UTC，时区/夏令时只在展示层转换。
package versioning

import (
	"errors"
	"time"
)

// 冻结的保留策略参数。改这些值等于改产品规则，需同步改设计文档第 14 节。
const (
	// MaxVersionsPerObject 是 count 模式下每个对象保留的版本数上限（文档类默认）。
	MaxVersionsPerObject = 5
	// RecycleBinRetention 是回收站保留时长。
	RecycleBinRetention = 30 * 24 * time.Hour
	// DefaultChunkSize 是分块大小初值 8 MB。
	DefaultChunkSize = 8 << 20
	// MaxObjectSize 是单文件上限初值 4 GB。
	MaxObjectSize = int64(4) << 30
)

// 分层保留（tiered）默认参数，与设计文档 v1.4 第 14 节第 6 条一一对应。
const (
	// DefaultRecent 是 recent 环长度（最近 20 次写入）。
	DefaultRecent = 20
	// DefaultTenMinute 是近 1 小时 10 分钟桶的桶数上限。
	DefaultTenMinute = 6
	// DefaultHourly 是近 24 小时小时桶的桶数上限。
	DefaultHourly = 24
	// DefaultDaily 是近 30 天日桶的桶数上限。
	DefaultDaily = 30
)

// DefaultMaxBytesPerObject 是单对象历史总量上限（2 GiB）。
const DefaultMaxBytesPerObject = int64(2) << 30

// 各分层的回看窗口。桶按 UTC 绝对时刻对齐，窗口含边界（age <= window）。
const (
	// TenMinuteWindow 是 10 分钟桶的回看窗口（近 1 小时）。
	TenMinuteWindow = time.Hour
	// HourlyWindow 是小时桶的回看窗口（近 24 小时）。
	HourlyWindow = 24 * time.Hour
	// DailyWindow 是日桶的回看窗口（近 30 天）。
	DailyWindow = 30 * 24 * time.Hour
)

// 保留策略模式。
const (
	// ModeCount 按个数保留（文档类）。
	ModeCount = "count"
	// ModeTiered 按分层保留（存档类）。
	ModeTiered = "tiered"
)

// checkpoint_kind 的取值。写入时默认 recent；裁剪计划会把保留版本回填成
// 选中它的那条规则；手动 pin 为 manual；恢复前快照为 pre_restore。
const (
	CheckpointRecent     = "recent"
	CheckpointTenMinute  = "ten_minute"
	CheckpointHourly     = "hourly"
	CheckpointDaily      = "daily"
	CheckpointManual     = "manual"
	CheckpointPreRestore = "pre_restore"
)

// ErrNoVersion 表示对象没有任何版本可回滚。
var ErrNoVersion = errors.New("versioning: 对象没有可用版本")

// Version 对应服务端 object_versions 表的一行。
type Version struct {
	ID          string
	ObjectID    string
	StorageKey  string
	ContentHash string
	Size        int64
	DeviceID    string
	CreatedAt   time.Time
	// Pinned 表示是否被固定（手动 pin 或恢复前保护）。PinExpiresAt 为零值
	// 表示永久；已过期的 pin 不再受保护，退回普通检查点参与分层判定。
	Pinned bool
	// PinExpiresAt 是 pin 的到期时刻（UTC 语义，比较前会转 UTC）。
	PinExpiresAt time.Time
	// CheckpointKind 是入参自带的检查点类型（DB 里的 checkpoint_kind 列）；
	// PlanTiered 返回的 retained 会按保留原因回填这个字段。
	CheckpointKind string
}

// Policy 描述一个目录的版本保留策略，来自 folders.version_retention 及其参数。
type Policy struct {
	// Mode 取 ModeCount 或 ModeTiered。
	Mode string
	// MaxVersions 是 count 模式下的保留个数；<=0 时按 MaxVersionsPerObject 处理。
	MaxVersions int
	// Recent 是 tiered 模式 recent 环长度；<=0 时按 DefaultRecent 处理。
	Recent int
	// TenMinute 是 10 分钟桶的桶数上限；<=0 时按 DefaultTenMinute 处理。
	TenMinute int
	// Hourly 是小时桶的桶数上限；<=0 时按 DefaultHourly 处理。
	Hourly int
	// Daily 是日桶的桶数上限；<=0 时按 DefaultDaily 处理。
	Daily int
	// MaxBytes 是单对象历史总量上限；<=0 时按 DefaultMaxBytesPerObject 处理。
	MaxBytes int64
}

// DefaultPolicy 返回指定模式的冻结默认策略。
func DefaultPolicy(mode string) Policy {
	if mode == ModeCount {
		return Policy{Mode: ModeCount, MaxVersions: MaxVersionsPerObject}
	}
	return Policy{
		Mode:      ModeTiered,
		Recent:    DefaultRecent,
		TenMinute: DefaultTenMinute,
		Hourly:    DefaultHourly,
		Daily:     DefaultDaily,
		MaxBytes:  DefaultMaxBytesPerObject,
	}
}

// normalized 把零值字段回退到对应模式的默认值；空 Mode 按 tiered 处理
// （PlanTiered 的调用方省略 Mode 时意图就是分层）。
func (p Policy) normalized() Policy {
	if p.Mode != ModeCount {
		p.Mode = ModeTiered
	}
	def := DefaultPolicy(p.Mode)
	if p.Mode == ModeCount {
		if p.MaxVersions <= 0 {
			p.MaxVersions = def.MaxVersions
		}
		return p
	}
	if p.Recent <= 0 {
		p.Recent = def.Recent
	}
	if p.TenMinute <= 0 {
		p.TenMinute = def.TenMinute
	}
	if p.Hourly <= 0 {
		p.Hourly = def.Hourly
	}
	if p.Daily <= 0 {
		p.Daily = def.Daily
	}
	if p.MaxBytes <= 0 {
		p.MaxBytes = def.MaxBytes
	}
	return p
}

// Plan 决定一个对象的哪些版本留下、哪些可以裁掉（count 策略）。
//
// versions 必须按创建时间倒序（最新在前），与 object_versions 的查询顺序一致。
// currentID 是 objects.current_version_id，始终保留。
// keep <= 0 时按 MaxVersionsPerObject 处理。
//
// 返回的 retained 与 pruned 合起来是入参的一个划分，不重不漏；
// 两者都保持入参的相对顺序，方便调用方按序删行、按序删文件。
//
// 兼容约定：Plan 内部转调 count 策略，语义与分层改造前完全一致；
// 存档类的分层判定走 PlanTiered。
func Plan(versions []Version, currentID string, keep int) (retained, pruned []Version) {
	policy := Policy{Mode: ModeCount, MaxVersions: keep}.normalized()
	retained, pruned = planCount(versions, currentID, policy.MaxVersions)
	return retained, pruned
}

// PlanTiered 决定分层保留（tiered）下哪些版本留下、哪些裁掉。
//
// versions 必须按创建时间倒序（最新在前），ID 唯一，与 object_versions 的
// 查询顺序 (object_id, created_at DESC) 一致；同一秒的多个版本按入参顺序
// 视作从新到旧。currentID 是 objects.current_version_id，永远保留。
// now 是固定时钟（内部转 UTC 计算），单测用它冻结时间。
// policy 的零值字段回退到该模式默认值；Mode 传 ModeCount 时转调 count 策略。
//
// 保留集合 = 永远保留者 ∪ recent 环 ∪ 各层检查点：
//   - 永远保留：current、未过期的 pinned、未过期的 pre_restore；
//   - recent：入参前 Recent 个；
//   - ten_minute：近 1 小时按 UTC 10 分钟桶取每桶最新，至多 TenMinute 个桶；
//   - hourly：近 24 小时按 UTC 小时桶取每桶最新，至多 Hourly 个桶；
//   - daily：近 30 天按 UTC 日桶取每桶最新，至多 Daily 个桶。
//
// 去重后若保留集合总字节超 MaxBytes，按 最旧 daily → 最旧 hourly →
// 最旧 ten_minute → 最旧 recent 的顺序裁，直到降回上限内或无可裁对象；
// current/pinned/pre_restore 不裁。retentionCapped 表示本轮触发了字节上限
// （无论最终是否降到上限内）。
//
// retained 里每个版本的 CheckpointKind 会按保留原因回填：手动 pin 为
// manual、恢复前为 pre_restore，其余为选中它的规则（recent/ten_minute/
// hourly/daily）；已过期的 pre_restore 若仍被某条规则选中，则降级为该规则
// 的检查点类型。retained 与 pruned 合起来是入参的一个划分，不重不漏，
// 都保持入参的相对顺序。
func PlanTiered(versions []Version, currentID string, now time.Time, policy Policy) (retained, pruned []Version, retentionCapped bool) {
	policy = policy.normalized()
	if policy.Mode == ModeCount {
		retained, pruned = planCount(versions, currentID, policy.MaxVersions)
		return retained, pruned, false
	}

	now = now.UTC()
	protected := make(map[string]bool, len(versions))
	for _, v := range versions {
		if isProtected(v, currentID, now) {
			protected[v.ID] = true
		}
	}

	// 各规则的选中集合。回填 kind 时的优先级 recent > ten_minute > hourly >
	// daily，与下面的填充顺序一致：先到的规则先占坑。
	ruleByID := make(map[string]string, len(versions))
	recent := make([]Version, 0, policy.Recent)
	for i, v := range versions {
		if i >= policy.Recent {
			break
		}
		recent = append(recent, v)
		markRule(ruleByID, v.ID, CheckpointRecent)
	}
	tenMinute := newestPerBucket(versions, now, TenMinuteWindow, 10*time.Minute, policy.TenMinute)
	hourly := newestPerBucket(versions, now, HourlyWindow, time.Hour, policy.Hourly)
	daily := newestPerBucket(versions, now, DailyWindow, 24*time.Hour, policy.Daily)
	for _, group := range []struct {
		kind string
		list []Version
	}{{CheckpointTenMinute, tenMinute}, {CheckpointHourly, hourly}, {CheckpointDaily, daily}} {
		for _, v := range group.list {
			markRule(ruleByID, v.ID, group.kind)
		}
	}

	keep := make(map[string]bool, len(ruleByID)+len(protected))
	for id := range ruleByID {
		keep[id] = true
	}
	for id := range protected {
		keep[id] = true
	}

	// 字节上限：从最旧 daily 起裁，再 hourly、ten_minute、recent；
	// current/pinned/pre_restore 不裁。
	var total int64
	for _, v := range versions {
		if keep[v.ID] {
			total += v.Size
		}
	}
	retentionCapped = total > policy.MaxBytes
	if retentionCapped {
		pruneOrder := [][]Version{oldestFirst(daily), oldestFirst(hourly), oldestFirst(tenMinute), oldestFirst(recent)}
		for _, list := range pruneOrder {
			for _, v := range list {
				if total <= policy.MaxBytes {
					break
				}
				if protected[v.ID] || !keep[v.ID] {
					continue
				}
				delete(keep, v.ID)
				total -= v.Size
			}
			if total <= policy.MaxBytes {
				break
			}
		}
	}

	retained = make([]Version, 0, len(keep))
	pruned = make([]Version, 0, len(versions)-len(keep))
	for _, v := range versions {
		if keep[v.ID] {
			v.CheckpointKind = resolveKind(v, ruleByID[v.ID], protected[v.ID])
			retained = append(retained, v)
			continue
		}
		pruned = append(pruned, v)
	}
	return retained, pruned, retentionCapped
}

// planCount 是 count 策略的实现：前 keep 个 + 当前版本例外，其余裁掉。
// 语义与分层改造前的 Plan 完全一致，由原黄金用例锁定。
func planCount(versions []Version, currentID string, keep int) (retained, pruned []Version) {
	retained = make([]Version, 0, len(versions))
	pruned = make([]Version, 0, len(versions))
	for i, v := range versions {
		// 窗口内的前 keep 个一律保留；窗口外的只有当前版本例外。
		// 写成「i < keep || v.ID == currentID」而不是先切窗口再回补，
		// 是为了让「当前版本永不删」这条规则在代码里一眼看得见。
		if i < keep || (currentID != "" && v.ID == currentID) {
			retained = append(retained, v)
			continue
		}
		pruned = append(pruned, v)
	}
	return retained, pruned
}

// isProtected 判断一个版本是否属于「永远保留」：current、未过期的 pinned、
// 未过期的 pre_restore。pin 到期（PinExpiresAt 非零且 <= now）即失去保护。
func isProtected(v Version, currentID string, now time.Time) bool {
	if currentID != "" && v.ID == currentID {
		return true
	}
	if pinExpired(v, now) {
		return false
	}
	return v.Pinned || v.CheckpointKind == CheckpointPreRestore
}

// pinExpired 判断 pin 是否已过期；零值 PinExpiresAt 表示永久，永不过期。
func pinExpired(v Version, now time.Time) bool {
	return !v.PinExpiresAt.IsZero() && !v.PinExpiresAt.After(now)
}

// newestPerBucket 在回看窗口内按桶取每桶最新版本。
// versions 必须按 CreatedAt 倒序，首见即桶内最新；桶按 UTC 绝对时刻对齐。
// limit 是桶数上限，超出时只保留较新的桶。窗口含边界（age <= maxAge）。
func newestPerBucket(versions []Version, now time.Time, maxAge, bucket time.Duration, limit int) []Version {
	if limit <= 0 {
		return nil
	}
	windowStart := now.Add(-maxAge)
	seen := make(map[time.Time]bool, limit)
	out := make([]Version, 0, limit)
	for _, v := range versions {
		if len(out) >= limit {
			break
		}
		t := v.CreatedAt.UTC()
		if t.Before(windowStart) {
			continue
		}
		b := t.Truncate(bucket)
		if seen[b] {
			continue
		}
		seen[b] = true
		out = append(out, v)
	}
	return out
}

// oldestFirst 把 newest-first 的列表翻转成 oldest-first，供字节裁剪从最旧开始。
func oldestFirst(list []Version) []Version {
	out := make([]Version, len(list))
	for i, v := range list {
		out[len(list)-1-i] = v
	}
	return out
}

// markRule 记录版本被哪条规则选中；先到的规则优先，不覆盖已记录的规则。
func markRule(ruleByID map[string]string, id, kind string) {
	if _, ok := ruleByID[id]; !ok {
		ruleByID[id] = kind
	}
}

// resolveKind 计算保留版本的最终 checkpoint_kind。
// 受保护版本保留其特殊身份（pre_restore 优先于 manual 的 pinned）；
// 其余按选中规则回填，无规则时沿用原值。
func resolveKind(v Version, rule string, protected bool) string {
	if protected {
		if v.CheckpointKind == CheckpointPreRestore {
			return CheckpointPreRestore
		}
		if v.Pinned {
			return CheckpointManual
		}
	}
	if rule != "" {
		return rule
	}
	return v.CheckpointKind
}

// StorageKeys 提取一批版本的磁盘存储键，供调用方在事务提交后逐个删文件。
func StorageKeys(versions []Version) []string {
	keys := make([]string, 0, len(versions))
	for _, v := range versions {
		if v.StorageKey != "" {
			keys = append(keys, v.StorageKey)
		}
	}
	return keys
}
