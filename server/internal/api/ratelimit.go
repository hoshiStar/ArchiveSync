package api

import (
	"fmt"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// 配对端点的限流阈值（设计文档第 14 节与看板任务 #13 冻结的初值）。
//
// verify 是「用配对码换令牌」，攻击者可以拿一个 8 位数字空间（1 亿）暴力试；
// request 是「要一个配对码」，本身不消耗别人的秘密，但被刷爆会让真用户
// 拿到的码互相覆盖、也白占数据库。
//
// 取值的理由：正常配对一次只花 1 次 request + 1 次 verify，远低于 5 / 10；
// 而 60 秒内 10 次 verify 对 1 亿的码空间来说，猜中的期望时间是数十年量级。
const (
	// defaultPairingVerifyLimit 是 POST /api/v1/pairing/verify 每个 IP 每窗口的允许次数。
	defaultPairingVerifyLimit = 10
	// defaultPairingRequestLimit 是 POST /api/v1/pairing/request 每个 IP 每窗口的允许次数。
	defaultPairingRequestLimit = 5
	// pairingRateWindow 是限流窗口长度。
	pairingRateWindow = time.Minute
	// maxRateLimitKeys 是限流器最多记住多少个来源。
	//
	// 超过这个数说明要么被大量不同 IP 扫（IPv6 下很便宜），要么本机被反代
	// 遮住了真实来源（所有请求都来自 127.0.0.1，反而不会撑大 map）。
	// 超限时先清一遍过期记录，仍然超限就整体清空——宁可短暂放宽，也不让
	// 一个扫端口的攻击者把服务端内存撑爆。
	maxRateLimitKeys = 4096
)

// errCodeTooManyRequests 表示单位时间内请求次数超过阈值。
//
// 用 429 而不是 403：429 的语义是「稍后重试就行」，配合 Retry-After 头，
// 客户端可以自己等到窗口结束，不需要用户干预。
const errCodeTooManyRequests = "too_many_requests"

// rateLimiter 是按 key 计数的滑动窗口限流器。
//
// 窗口内的时间戳全部留着重算，而不是「固定窗口 + 一个计数器」：
// 固定窗口在边界处允许 2 倍突发（59 秒和 61 秒各打满一次），对暴力猜码
// 来说是实打实的漏洞。代价是每个 key 存最多 limit 个 time.Time，
// limit 只有 10，可以忽略。
//
// 零值不可用，必须用 newRateLimiter 构造。
type rateLimiter struct {
	mu     sync.Mutex
	limit  int
	window time.Duration
	now    func() time.Time
	hits   map[string][]time.Time
	swept  time.Time
}

// newRateLimiter 构造一个限流器。limit <= 0 表示关闭（只给测试用）。
func newRateLimiter(limit int, window time.Duration) *rateLimiter {
	return &rateLimiter{
		limit:  limit,
		window: window,
		now:    time.Now,
		hits:   make(map[string][]time.Time),
	}
}

// enabled 报告这个限流器是否真的在拦人。
//
// nil 接收者返回 false：Server 用零值构造（例如只测 /healthz 的用例）时
// 不该因为少装一个限流器就 panic。
func (l *rateLimiter) enabled() bool {
	return l != nil && l.limit > 0 && l.window > 0
}

// allow 记一次访问并回答是否放行；不放行时同时给出建议的重试等待时间。
//
// key 由调用方决定（当前是客户端 IP）。放行与否只取决于窗口内已有次数，
// 与 key 的内容无关，所以 key 可被伪造时也不会放宽配额。
func (l *rateLimiter) allow(key string) (bool, time.Duration) {
	if !l.enabled() {
		return true, 0
	}

	now := l.now()
	cutoff := now.Add(-l.window)

	l.mu.Lock()
	defer l.mu.Unlock()

	// 先把窗口外的旧记录摘掉，再判断。kept 复用底层数组，避免每次请求都分配。
	kept := l.hits[key][:0]
	for _, t := range l.hits[key] {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}

	if len(kept) >= l.limit {
		// 最早那一次滑出窗口时就有空位了，这是最短的合法等待时间。
		retry := kept[0].Add(l.window).Sub(now)
		if retry < 0 {
			retry = 0
		}
		l.hits[key] = kept
		return false, retry
	}

	l.hits[key] = append(kept, now)
	l.sweepLocked(now, cutoff)
	return true, 0
}

// sweepLocked 周期性清掉整窗都没动静的 key，防止 map 只增不减。
//
// 调用方必须已持有 l.mu。
func (l *rateLimiter) sweepLocked(now, cutoff time.Time) {
	if now.Sub(l.swept) < l.window && len(l.hits) <= maxRateLimitKeys {
		return
	}
	l.swept = now
	for k, ts := range l.hits {
		if len(ts) == 0 || !ts[len(ts)-1].After(cutoff) {
			delete(l.hits, k)
		}
	}
	if len(l.hits) > maxRateLimitKeys {
		// 仍然超限：说明窗口内真的有海量来源。整体清空是唯一不会越清越慢的选择，
		// 代价是给这些来源各放宽一次配额——比 OOM 好。
		l.hits = make(map[string][]time.Time)
	}
}

// clientIP 从 RemoteAddr 取出调用方 IP，用作限流 key。
//
// 只看 RemoteAddr，**不读 X-Forwarded-For**：那个头是客户端可以随便填的，
// 采信它等于让攻击者自己决定用哪个配额桶，一次请求就能绕过限流。
// 代价是部署在 Caddy 反代后面时所有请求的来源都是 127.0.0.1，
// 限流退化成「全站共享一份配额」——见 docs/api-contract.md 第 7 节。
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		// RemoteAddr 不是 host:port（测试里可能被直接赋值），原样当 key 用。
		return r.RemoteAddr
	}
	return host
}

// limitedByRate 在超限时写出 429 响应并返回 true。
//
// 必须在 allowMethod 之后调用：方法不对的请求应该先拿到 405 与 Allow 头，
// 而不是先被计一次数、最后变成一个莫名其妙的 429。
//
// action 是给用户看的动作名（如「校验配对码」）；提示里的次数取自限流器本身，
// 而不是另抄一份常量——否则测试把阈值改成 3 时，提示仍会说 10，误导排查。
func limitedByRate(w http.ResponseWriter, r *http.Request, l *rateLimiter, action string) bool {
	if !l.enabled() {
		return false
	}
	ok, retry := l.allow(clientIP(r))
	if ok {
		return false
	}

	seconds := int64(retry.Round(time.Second) / time.Second)
	if seconds < 1 {
		seconds = 1
	}
	// Retry-After 让客户端自己等到窗口结束，不必靠「过几秒再盲试」。
	w.Header().Set("Retry-After", strconv.FormatInt(seconds, 10))
	message := fmt.Sprintf("%s过于频繁，请稍后重试（每 IP 每 %s 最多 %d 次）",
		action, l.window, l.limit)
	writeJSON(w, http.StatusTooManyRequests, errorBody(errCodeTooManyRequests, message))
	return true
}
