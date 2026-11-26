package auth_test

// 本文件验证任务 #3 要求的三类真断言：配对码一次性与过期、令牌签发/校验/撤销后失效、
// 以及秘密材料不以明文落盘。全部走真实的 SQLite（metadata 包），
// 不用替身，因为要断言的正是「库里存了什么」。

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"archivesync/server/internal/auth"
	"archivesync/server/internal/device"
	"archivesync/server/internal/metadata"
)

// newTestService 建一个临时库 + 认证服务，并返回可控时钟的推进函数。
func newTestService(t *testing.T, tokenTTL time.Duration) (*auth.Service, *metadata.DB, func(time.Duration)) {
	t.Helper()

	dir := t.TempDir()
	db, err := metadata.Open(context.Background(), dir)
	if err != nil {
		t.Fatalf("打开元数据库失败: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	if err := db.EnsureUser(context.Background(), metadata.DefaultUserID, "测试用户"); err != nil {
		t.Fatalf("建用户失败: %v", err)
	}

	now := time.Date(2026, 11, 18, 10, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	svc := auth.NewService(db, metadata.DefaultUserID, auth.Options{
		TokenTTL: tokenTTL,
		Now:      clock,
	})
	advance := func(d time.Duration) { now = now.Add(d) }
	return svc, db, advance
}

// TestPairingCodeIsOneShot 验证配对码只能用一次：
// 第一次 verify 成功，同一个码第二次 verify 必须失败。
func TestPairingCodeIsOneShot(t *testing.T) {
	svc, _, _ := newTestService(t, time.Hour)
	ctx := context.Background()

	_, code, err := svc.RequestPairing(ctx)
	if err != nil {
		t.Fatalf("签发配对码失败: %v", err)
	}

	if _, _, token, err := svc.VerifyPairing(ctx, code, "iPad Air 2", "iOS", ""); err != nil {
		t.Fatalf("第一次核销应当成功，却失败: %v", err)
	} else if token == "" {
		t.Fatal("第一次核销成功但没返回令牌明文")
	}

	_, _, _, err = svc.VerifyPairing(ctx, code, "第二台设备", "iOS", "")
	if !errors.Is(err, auth.ErrInvalidPairingCode) {
		t.Fatalf("同一个配对码第二次核销，期望 ErrInvalidPairingCode，实际 %v", err)
	}
}

// TestPairingCodeExpires 验证配对码超过 TTL 后无法核销。
func TestPairingCodeExpires(t *testing.T) {
	svc, _, advance := newTestService(t, time.Hour)
	ctx := context.Background()

	_, code, err := svc.RequestPairing(ctx)
	if err != nil {
		t.Fatalf("签发配对码失败: %v", err)
	}

	// 越过默认 10 分钟有效期（再多一秒，避免边界相等时判定含糊）。
	advance(auth.DefaultPairingTTL + time.Second)

	_, _, _, err = svc.VerifyPairing(ctx, code, "iPad Air 2", "iOS", "")
	if !errors.Is(err, auth.ErrPairingCodeExpired) {
		t.Fatalf("过期配对码核销，期望 ErrPairingCodeExpired，实际 %v", err)
	}
}

// TestSessionTokenLifecycle 验证令牌签发后能用、错令牌不能用。
func TestSessionTokenLifecycle(t *testing.T) {
	svc, _, _ := newTestService(t, time.Hour)
	ctx := context.Background()

	_, code, err := svc.RequestPairing(ctx)
	if err != nil {
		t.Fatalf("签发配对码失败: %v", err)
	}
	_, dev, token, err := svc.VerifyPairing(ctx, code, "iPad Air 2", "iPadOS 15.8.2", "")
	if err != nil {
		t.Fatalf("核销失败: %v", err)
	}

	gotTok, gotDev, err := svc.Authenticate(ctx, token)
	if err != nil {
		t.Fatalf("刚签发的令牌校验失败: %v", err)
	}
	if gotDev.ID != dev.ID {
		t.Errorf("校验返回的设备 ID = %q，期望 %q", gotDev.ID, dev.ID)
	}
	if gotTok.UserID != metadata.DefaultUserID {
		t.Errorf("令牌归属用户 = %q，期望 %q", gotTok.UserID, metadata.DefaultUserID)
	}

	if _, _, err := svc.Authenticate(ctx, "不是真的令牌"); !errors.Is(err, auth.ErrTokenNotFound) {
		t.Fatalf("错令牌校验，期望 ErrTokenNotFound，实际 %v", err)
	}
	if _, _, err := svc.Authenticate(ctx, ""); !errors.Is(err, auth.ErrTokenNotFound) {
		t.Fatalf("空令牌校验，期望 ErrTokenNotFound，实际 %v", err)
	}
}

// TestSessionTokenExpires 验证令牌超过有效期后校验失败。
func TestSessionTokenExpires(t *testing.T) {
	svc, _, advance := newTestService(t, time.Hour)
	ctx := context.Background()

	_, code, err := svc.RequestPairing(ctx)
	if err != nil {
		t.Fatalf("签发配对码失败: %v", err)
	}
	_, _, token, err := svc.VerifyPairing(ctx, code, "iPad Air 2", "iOS", "")
	if err != nil {
		t.Fatalf("核销失败: %v", err)
	}

	advance(time.Hour + time.Second)

	if _, _, err := svc.Authenticate(ctx, token); !errors.Is(err, auth.ErrTokenExpired) {
		t.Fatalf("过期令牌校验，期望 ErrTokenExpired，实际 %v", err)
	}
}

// TestRevokedDeviceTokenImmediatelyInvalid 是本任务最关键的一条：
// 撤销设备之后，它此前拿到的令牌必须立刻失效，不能等 TTL 到期。
func TestRevokedDeviceTokenImmediatelyInvalid(t *testing.T) {
	svc, db, _ := newTestService(t, time.Hour)
	ctx := context.Background()
	devSvc := device.NewService(db)

	_, code, err := svc.RequestPairing(ctx)
	if err != nil {
		t.Fatalf("签发配对码失败: %v", err)
	}
	_, dev, token, err := svc.VerifyPairing(ctx, code, "要丢失的 iPhone", "iOS", "")
	if err != nil {
		t.Fatalf("核销失败: %v", err)
	}

	// 撤销之前令牌可用，作为对照。
	if _, _, err := svc.Authenticate(ctx, token); err != nil {
		t.Fatalf("撤销前令牌应当可用，却失败: %v", err)
	}

	if err := devSvc.Revoke(ctx, metadata.DefaultUserID, dev.ID, time.Now()); err != nil {
		t.Fatalf("撤销设备失败: %v", err)
	}

	if _, _, err := svc.Authenticate(ctx, token); !errors.Is(err, auth.ErrTokenRevoked) {
		t.Fatalf("撤销后旧令牌校验，期望 ErrTokenRevoked，实际 %v", err)
	}
}

// TestSecretsNeverStoredInPlaintext 直接查库，断言配对码与会话令牌的明文
// 在 credentials 表里任何一列都查不到。
func TestSecretsNeverStoredInPlaintext(t *testing.T) {
	svc, db, _ := newTestService(t, time.Hour)
	ctx := context.Background()

	_, code, err := svc.RequestPairing(ctx)
	if err != nil {
		t.Fatalf("签发配对码失败: %v", err)
	}
	_, _, token, err := svc.VerifyPairing(ctx, code, "iPad Air 2", "iOS", "")
	if err != nil {
		t.Fatalf("核销失败: %v", err)
	}

	// 整张表扫一遍，把每一行的每一列都拼成字符串，检查明文是否出现。
	rows, err := db.Query(`SELECT id, user_id, COALESCE(device_id, ''), kind, secret_hash,
	                              COALESCE(expires_at, 0), COALESCE(revoked_at, 0), created_at
	                       FROM credentials`)
	if err != nil {
		t.Fatalf("查询 credentials 失败: %v", err)
	}
	defer rows.Close()

	var rowsSeen int
	for rows.Next() {
		var (
			id, userID, deviceID, kind, hash string
			expiresAt, revokedAt, createdAt  int64
		)
		if err := rows.Scan(&id, &userID, &deviceID, &kind, &hash, &expiresAt, &revokedAt, &createdAt); err != nil {
			t.Fatalf("扫描 credentials 失败: %v", err)
		}
		rowsSeen++

		if hash == code {
			t.Errorf("credentials.secret_hash 直接等于配对码明文 %q", code)
		}
		if hash == token {
			t.Errorf("credentials.secret_hash 直接等于令牌明文 %q", token)
		}
		// 期望存的是 SHA-256 十六进制摘要：64 个字符。
		if len(hash) != 64 {
			t.Errorf("secret_hash 长度 = %d，期望 64（SHA-256 十六进制），实际值 %q", len(hash), hash)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("遍历 credentials 失败: %v", err)
	}
	if rowsSeen < 2 {
		t.Fatalf("credentials 只有 %d 行，期望至少 2 行（一条配对码 + 一条会话令牌）", rowsSeen)
	}

	// 再确认哈希确实是明文的标准 SHA-256，而不是别的编码方式。
	var stored string
	if err := db.QueryRow(`SELECT secret_hash FROM credentials WHERE kind = 'session_token'`).Scan(&stored); err != nil {
		t.Fatalf("读取会话令牌哈希失败: %v", err)
	}
	if stored != auth.HashSecret(token) {
		t.Errorf("会话令牌哈希 = %q，期望 %q", stored, auth.HashSecret(token))
	}

	// 整个数据库文件里也不该出现明文（WAL 也算，因为明文一旦写进页里就会留痕）。
	// 这一条防止「表里存哈希，但在别的列或 WAL 里漏了明文」。
	blob := readDBBytes(t, db.Path())
	assertNoPlaintext(t, blob, code, "配对码")
	assertNoPlaintext(t, blob, token, "会话令牌")
	// 正向对照：哈希字符串必须能在同一批字节里找到，否则上面的「找不到明文」
	// 可能只是因为压根没读到数据（比如数据全在 WAL 里而只读了主库）。
	if !bytes.Contains(blob, []byte(auth.HashSecret(token))) {
		t.Errorf("在数据库字节里找不到会话令牌的哈希，说明扫描目标不对，明文断言无效")
	}

	// 顺带确认 devices 表里登记了这台设备（QA checklist 第 4 条）。
	var devCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM devices`).Scan(&devCount); err != nil {
		t.Fatalf("查询 devices 失败: %v", err)
	}
	if devCount != 1 {
		t.Errorf("devices 行数 = %d，期望 1", devCount)
	}
}

// readDBBytes 读取主库与 WAL 文件的全部字节。
//
// 库是 WAL 模式，刚写入的数据大概率还在 -wal 里没合并回主库，
// 所以只读主库文件会漏掉真正的落盘内容。
func readDBBytes(t *testing.T, dbPath string) []byte {
	t.Helper()
	var out []byte
	for _, p := range []string{dbPath, dbPath + "-wal"} {
		body, err := os.ReadFile(p)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			t.Fatalf("读取 %s 失败: %v", p, err)
		}
		out = append(out, body...)
	}
	if len(out) == 0 {
		t.Fatalf("没有读到任何数据库字节（%s）", dbPath)
	}
	return out
}

// assertNoPlaintext 在字节里搜明文，命中即失败。
func assertNoPlaintext(t *testing.T, blob []byte, secret, label string) {
	t.Helper()
	if secret == "" {
		t.Fatalf("%s 明文为空，断言无意义", label)
	}
	if bytes.Contains(blob, []byte(secret)) {
		t.Errorf("数据库文件字节中出现了%s明文 %q", label, secret)
	}
}

// TestGeneratePairingCodeFormat 验证配对码是 8 位纯数字，含前导零也能正确补位。
func TestGeneratePairingCodeFormat(t *testing.T) {
	seen := make(map[string]struct{}, 500)
	for i := 0; i < 500; i++ {
		code, hash, err := auth.GeneratePairingCode()
		if err != nil {
			t.Fatalf("生成配对码失败: %v", err)
		}
		if len(code) != auth.PairingCodeDigits {
			t.Fatalf("配对码 %q 长度 = %d，期望 %d", code, len(code), auth.PairingCodeDigits)
		}
		for _, r := range code {
			if r < '0' || r > '9' {
				t.Fatalf("配对码 %q 含非数字字符 %q", code, r)
			}
		}
		if hash != auth.HashSecret(code) {
			t.Fatalf("配对码哈希与 HashSecret(code) 不一致: %q vs %q", hash, auth.HashSecret(code))
		}
		seen[code] = struct{}{}
	}
	// 500 次取 8 位随机数，撞车概率极低；真撞了说明随机源有问题。
	if len(seen) < 495 {
		t.Errorf("500 次生成只有 %d 个不同值，随机性可疑", len(seen))
	}
}

// TestGenerateSessionTokenEntropy 验证令牌编码长度对应 256 bit 熵。
func TestGenerateSessionTokenEntropy(t *testing.T) {
	seen := make(map[string]struct{}, 200)
	for i := 0; i < 200; i++ {
		token, hash, err := auth.GenerateSessionToken()
		if err != nil {
			t.Fatalf("生成令牌失败: %v", err)
		}
		// 32 字节 base64url 无填充 = 43 个字符。
		if len(token) != 43 {
			t.Fatalf("令牌 %q 长度 = %d，期望 43（32 字节 base64url）", token, len(token))
		}
		if strings.ContainsAny(token, "+/=") {
			t.Fatalf("令牌 %q 含 URL 不安全字符，客户端塞进 Authorization 头会有问题", token)
		}
		if hash != auth.HashSecret(token) {
			t.Fatalf("令牌哈希不一致")
		}
		seen[token] = struct{}{}
	}
	if len(seen) != 200 {
		t.Errorf("200 次生成出现重复令牌（%d 个不同值）", len(seen))
	}
}

// TestNormalizePairingCode 验证用户抄码时带的分隔符都能被规整掉。
func TestNormalizePairingCode(t *testing.T) {
	ok := []struct {
		in   string
		want string
	}{
		{"12345678", "12345678"},
		{" 12345678 ", "12345678"},
		{"1234 5678", "12345678"},
		{"1234-5678", "12345678"},
		{"1234　5678", "12345678"}, // 全角空格
		{"00000000", "00000000"},  // 前导零是有效位
	}
	for _, c := range ok {
		got, err := auth.NormalizePairingCode(c.in)
		if err != nil {
			t.Errorf("NormalizePairingCode(%q) 返回错误: %v", c.in, err)
			continue
		}
		if got != c.want {
			t.Errorf("NormalizePairingCode(%q) = %q，期望 %q", c.in, got, c.want)
		}
	}

	bad := []string{"", "1234567", "123456789", "1234567a", "abcdefgh", "1234 567"}
	for _, in := range bad {
		if _, err := auth.NormalizePairingCode(in); !errors.Is(err, auth.ErrPairingCodeFormat) {
			t.Errorf("NormalizePairingCode(%q) 期望 ErrPairingCodeFormat，实际 %v", in, err)
		}
	}
}

// TestVerifyPairingRejectsMissingDeviceInfo 验证设备信息缺失时不会被登记成一台空设备。
func TestVerifyPairingRejectsMissingDeviceInfo(t *testing.T) {
	svc, _, _ := newTestService(t, time.Hour)
	ctx := context.Background()

	_, code, err := svc.RequestPairing(ctx)
	if err != nil {
		t.Fatalf("签发配对码失败: %v", err)
	}

	for _, c := range []struct{ name, platform string }{
		{"", "iOS"},
		{"iPad Air 2", ""},
		{"   ", "iOS"},
	} {
		if _, _, _, err := svc.VerifyPairing(ctx, code, c.name, c.platform, ""); !errors.Is(err, auth.ErrDeviceInfoMissing) {
			t.Errorf("设备名 %q / 平台 %q 期望 ErrDeviceInfoMissing，实际 %v", c.name, c.platform, err)
		}
	}

	// 失败的尝试不能把配对码消耗掉——否则用户少填一个字段就要重新生成码。
	if _, _, token, err := svc.VerifyPairing(ctx, code, "iPad Air 2", "iOS", ""); err != nil {
		t.Fatalf("补齐设备信息后应当核销成功，却失败: %v", err)
	} else if token == "" {
		t.Fatal("核销成功但令牌为空")
	}
}

// TestRevokeIsIdempotentAndScoped 验证重复撤销返回 ErrAlreadyRevoked、
// 撤销别人的设备返回 ErrNotFound（不泄漏存在性）。
func TestRevokeIsIdempotentAndScoped(t *testing.T) {
	svc, db, _ := newTestService(t, time.Hour)
	ctx := context.Background()
	devSvc := device.NewService(db)

	_, code, err := svc.RequestPairing(ctx)
	if err != nil {
		t.Fatalf("签发配对码失败: %v", err)
	}
	_, dev, _, err := svc.VerifyPairing(ctx, code, "iPad Air 2", "iOS", "")
	if err != nil {
		t.Fatalf("核销失败: %v", err)
	}

	if err := devSvc.Revoke(ctx, metadata.DefaultUserID, dev.ID, time.Now()); err != nil {
		t.Fatalf("第一次撤销失败: %v", err)
	}
	if err := devSvc.Revoke(ctx, metadata.DefaultUserID, dev.ID, time.Now()); !errors.Is(err, device.ErrAlreadyRevoked) {
		t.Fatalf("第二次撤销期望 ErrAlreadyRevoked，实际 %v", err)
	}
	if err := devSvc.Revoke(ctx, "别的用户", dev.ID, time.Now()); !errors.Is(err, device.ErrNotFound) {
		t.Fatalf("跨用户撤销期望 ErrNotFound，实际 %v", err)
	}
	if err := devSvc.Revoke(ctx, metadata.DefaultUserID, "dev_不存在", time.Now()); !errors.Is(err, device.ErrNotFound) {
		t.Fatalf("撤销不存在的设备期望 ErrNotFound，实际 %v", err)
	}
}

// TestListRevokedDeviceVisibility 验证：默认设备列表隐藏已撤销设备；
// 显式 includeRevoked=true 时仍能取回撤销条目及其标记。
func TestListRevokedDeviceVisibility(t *testing.T) {
	svc, db, _ := newTestService(t, time.Hour)
	ctx := context.Background()
	devSvc := device.NewService(db)

	_, code, err := svc.RequestPairing(ctx)
	if err != nil {
		t.Fatalf("签发配对码失败: %v", err)
	}
	_, dev, _, err := svc.VerifyPairing(ctx, code, "iPad Air 2", "iOS", "")
	if err != nil {
		t.Fatalf("核销失败: %v", err)
	}
	if err := devSvc.Revoke(ctx, metadata.DefaultUserID, dev.ID, time.Now()); err != nil {
		t.Fatalf("撤销失败: %v", err)
	}

	active, err := devSvc.List(ctx, metadata.DefaultUserID, false)
	if err != nil {
		t.Fatalf("列设备失败: %v", err)
	}
	if len(active) != 0 {
		t.Fatalf("默认列表应隐藏已撤销设备，实际 %d 台", len(active))
	}

	all, err := devSvc.List(ctx, metadata.DefaultUserID, true)
	if err != nil {
		t.Fatalf("列设备失败: %v", err)
	}
	if len(all) != 1 {
		t.Fatalf("含撤销的列表设备数 = %d，期望 1", len(all))
	}
	if !all[0].Revoked() {
		t.Error("列表里的设备没标记为已撤销")
	}
}

// pairCode 辅助：签发一个配对码明文。
func pairCode(t *testing.T, svc *auth.Service, ctx context.Context) string {
	t.Helper()
	_, code, err := svc.RequestPairing(ctx)
	if err != nil {
		t.Fatalf("签发配对码失败: %v", err)
	}
	return code
}

// TestFingerprintReusesActiveDevice 同指纹重新配对复用同一设备行：
// 设备 ID 不变、旧令牌被吊销、新令牌可用、库里只有一条活跃设备。
func TestFingerprintReusesActiveDevice(t *testing.T) {
	svc, db, _ := newTestService(t, time.Hour)
	ctx := context.Background()
	devSvc := device.NewService(db)

	const fp = "fp-reuse-001"
	code1 := pairCode(t, svc, ctx)
	_, dev1, tok1, err := svc.VerifyPairing(ctx, code1, "iPhone 14", "iOS", fp)
	if err != nil {
		t.Fatalf("第一次核销失败: %v", err)
	}

	code2 := pairCode(t, svc, ctx)
	_, dev2, tok2, err := svc.VerifyPairing(ctx, code2, "iPhone 14", "iOS", fp)
	if err != nil {
		t.Fatalf("第二次核销失败: %v", err)
	}

	if dev1.ID != dev2.ID {
		t.Errorf("同指纹复用设备 ID = %q / %q，期望相同", dev1.ID, dev2.ID)
	}
	// 复用身份等于轮换凭据：旧令牌必须立即失效。
	if _, _, err := svc.Authenticate(ctx, tok1); !errors.Is(err, auth.ErrTokenRevoked) {
		t.Errorf("复用后旧令牌期望 ErrTokenRevoked，实际 %v", err)
	}
	if _, _, err := svc.Authenticate(ctx, tok2); err != nil {
		t.Errorf("复用后新令牌校验失败: %v", err)
	}
	active, err := devSvc.List(ctx, metadata.DefaultUserID, false)
	if err != nil {
		t.Fatalf("列设备失败: %v", err)
	}
	if len(active) != 1 {
		t.Errorf("复用后活跃设备数 = %d，期望 1", len(active))
	}
}

// TestDifferentFingerprintsCreateSeparateDevices 不同指纹各自新建设备行。
func TestDifferentFingerprintsCreateSeparateDevices(t *testing.T) {
	svc, db, _ := newTestService(t, time.Hour)
	ctx := context.Background()
	devSvc := device.NewService(db)

	c1 := pairCode(t, svc, ctx)
	_, d1, _, err := svc.VerifyPairing(ctx, c1, "iPad", "iOS", "fp-a")
	if err != nil {
		t.Fatalf("第一次核销失败: %v", err)
	}
	c2 := pairCode(t, svc, ctx)
	_, d2, _, err := svc.VerifyPairing(ctx, c2, "iPad", "iOS", "fp-b")
	if err != nil {
		t.Fatalf("第二次核销失败: %v", err)
	}
	if d1.ID == d2.ID {
		t.Error("不同指纹不应复用同一设备行")
	}
	active, err := devSvc.List(ctx, metadata.DefaultUserID, false)
	if err != nil {
		t.Fatalf("列设备失败: %v", err)
	}
	if len(active) != 2 {
		t.Errorf("活跃设备数 = %d，期望 2", len(active))
	}
}

// TestFingerprintDoesNotReviveRevokedDevice 指纹命中已撤销身份时不复用，新建一行；
// 被撤销的设备不能凭旧指纹复活。
func TestFingerprintDoesNotReviveRevokedDevice(t *testing.T) {
	svc, db, _ := newTestService(t, time.Hour)
	ctx := context.Background()
	devSvc := device.NewService(db)

	const fp = "fp-revived"
	c1 := pairCode(t, svc, ctx)
	_, d1, _, err := svc.VerifyPairing(ctx, c1, "旧手机", "iOS", fp)
	if err != nil {
		t.Fatalf("第一次核销失败: %v", err)
	}
	if err := devSvc.Revoke(ctx, metadata.DefaultUserID, d1.ID, time.Now()); err != nil {
		t.Fatalf("撤销设备失败: %v", err)
	}

	c2 := pairCode(t, svc, ctx)
	_, d2, _, err := svc.VerifyPairing(ctx, c2, "旧手机", "iOS", fp)
	if err != nil {
		t.Fatalf("第二次核销失败: %v", err)
	}
	if d1.ID == d2.ID {
		t.Error("已撤销身份不能凭指纹复活")
	}
	all, err := devSvc.List(ctx, metadata.DefaultUserID, true)
	if err != nil {
		t.Fatalf("列设备失败: %v", err)
	}
	if len(all) != 2 {
		t.Errorf("归档设备数 = %d，期望 2（原撤销行 + 新行）", len(all))
	}
}

// TestFingerprintTooLongRejected 超长指纹被 400 拒绝，且不消耗配对码。
func TestFingerprintTooLongRejected(t *testing.T) {
	svc, _, _ := newTestService(t, time.Hour)
	ctx := context.Background()
	c := pairCode(t, svc, ctx)

	long := strings.Repeat("x", 129)
	if _, _, _, err := svc.VerifyPairing(ctx, c, "iPad", "iOS", long); !errors.Is(err, auth.ErrFingerprintInvalid) {
		t.Errorf("超长指纹期望 ErrFingerprintInvalid，实际 %v", err)
	}
	// 失败的校验不能把配对码消耗掉：补齐后仍可正常核销。
	if _, _, tok, err := svc.VerifyPairing(ctx, c, "iPad", "iOS", ""); err != nil || tok == "" {
		t.Errorf("未消耗的配对码应仍可核销，err=%v tok=%q", err, tok)
	}
}
