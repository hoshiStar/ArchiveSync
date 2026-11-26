// Package auth 负责设备配对码换会话令牌的认证流程。
//
// 已冻结的约束（设计文档 v1.2）：
//   - 认证方式：设备配对码换会话令牌，客户端凭据存 Keychain（第 168-172 行）。
//   - 服务端只存令牌哈希与配对码哈希，绝不明文（第 127/170 行）。
//   - 必须支持按设备撤销（DELETE /devices/{id}），见第 13 节验收标准。
//
// 密码学实现全部走标准库：crypto/rand 取随机、crypto/sha256 存哈希、
// encoding/hex 与 encoding/base64 做编码，不引入第三方密码库。
package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"archivesync/server/internal/device"
)

// 哨兵错误。上层用它决定返回哪个 HTTP 状态码与错误码，不要靠错误字符串匹配。
var (
	// ErrInvalidPairingCode 表示配对码不存在、已被消费，或格式对但查不到记录。
	ErrInvalidPairingCode = errors.New("auth: 配对码无效")
	// ErrPairingCodeExpired 表示配对码存在但已超过有效期。
	ErrPairingCodeExpired = errors.New("auth: 配对码已过期")
	// ErrTokenNotFound 表示令牌哈希在库里查不到。
	ErrTokenNotFound = errors.New("auth: 会话令牌不存在")
	// ErrTokenRevoked 表示令牌或它所属设备已被撤销。
	ErrTokenRevoked = errors.New("auth: 会话令牌已撤销")
	// ErrTokenExpired 表示令牌已过有效期。
	ErrTokenExpired = errors.New("auth: 会话令牌已过期")
	// ErrPairingCodeFormat 表示配对码不是 8 位数字。
	ErrPairingCodeFormat = errors.New("auth: 配对码必须为 8 位数字")
	// ErrDeviceInfoMissing 表示设备名或平台为空。
	ErrDeviceInfoMissing = errors.New("auth: 设备名称与平台不能为空")
	// ErrFingerprintInvalid 表示设备指纹非空但超出长度限制（或格式不被接受）。
	ErrFingerprintInvalid = errors.New("auth: 设备指纹不合法")
)

const (
	// PairingCodeDigits 是配对码的位数，与设计文档第 168 行「设备配对码」一致。
	// 8 位纯数字的可猜空间是 1e8；配合一次性与 10 分钟有效期，
	// 单次窗口内的在线爆破概率见提交说明里的实测换算。
	PairingCodeDigits = 8

	// pairingCodeSpace 是配对码取值空间大小，用作 crypto/rand.Int 的上界（左闭右开）。
	pairingCodeSpace = int64(100_000_000)

	// DefaultPairingTTL 是配对码默认有效期 600 秒（10 分钟）。
	DefaultPairingTTL = 10 * time.Minute

	// DefaultTokenTTL 是会话令牌默认有效期 30 天。
	//
	// 设计文档没有冻结这个值，只要求「带过期时间」。取 30 天的理由：
	// 配对流程需要用户在两台设备上手动操作，太短会让用户频繁重配对；
	// 太长会让丢失设备的窗口变长。撤销接口是真正的止损手段（见 device 包）。
	DefaultTokenTTL = 30 * 24 * time.Hour

	// tokenBytes 是会话令牌的随机比特数来源：32 字节 = 256 bit，满足「≥256 bit」要求。
	tokenBytes = 32

	// fingerprintMaxLen 是设备指纹允许的最大长度。客户端上报的是本地 UUID 的
	// hex / base64url 形态，正常远短于此；限制长度是防止请求体把指纹列当成
	// 任意文本塞长串。
	fingerprintMaxLen = 128
)

// HashSecret 返回秘密材料的 SHA-256 十六进制摘要。
//
// 配对码与会话令牌都只存这个摘要，库里不出现明文。
func HashSecret(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

// GeneratePairingCode 生成一个 8 位纯数字配对码，并返回它和它的哈希。
//
// 明文只在签发那一刻返回给调用方（用于写进响应或打印到服务端控制台），
// 落库的只有哈希。前导零是有效位，所以按字符串格式化而不是数字运算。
func GeneratePairingCode() (code, hash string, err error) {
	n, err := rand.Int(rand.Reader, big.NewInt(pairingCodeSpace))
	if err != nil {
		return "", "", fmt.Errorf("auth: 生成配对码失败: %w", err)
	}
	code = fmt.Sprintf("%0*d", PairingCodeDigits, n.Int64())
	return code, HashSecret(code), nil
}

// GenerateSessionToken 生成会话令牌明文（base64url，无填充）与它的哈希。
//
// 32 字节随机数编码后是 43 个字符，含 256 bit 熵，满足「≥256 bit」要求。
func GenerateSessionToken() (token, hash string, err error) {
	buf := make([]byte, tokenBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", "", fmt.Errorf("auth: 生成会话令牌失败: %w", err)
	}
	token = base64.RawURLEncoding.EncodeToString(buf)
	return token, HashSecret(token), nil
}

// NormalizePairingCode 去掉用户输入里的空白与连字符，并校验为 8 位数字。
//
// 用户从控制台抄码时可能带上空格或分组连字符（"1234 5678"、"1234-5678"），
// 这里统一规整，避免「码明明对却登不上」。
func NormalizePairingCode(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	s = strings.ReplaceAll(s, " ", "")
	s = strings.ReplaceAll(s, "-", "")
	s = strings.ReplaceAll(s, "　", "") // 全角空格，中文输入法下很常见
	if len(s) != PairingCodeDigits {
		return "", ErrPairingCodeFormat
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return "", ErrPairingCodeFormat
		}
	}
	return s, nil
}

// PairingCode 是一条待核销的配对码记录（落 credentials 表，kind='pairing_code'）。
type PairingCode struct {
	ID        string
	UserID    string
	Hash      string
	ExpiresAt time.Time
	CreatedAt time.Time
}

// SessionToken 是一条会话令牌记录（落 credentials 表，kind='session_token'）。
//
// 明文只在签发时返回客户端一次，服务端只存 Hash。
type SessionToken struct {
	ID        string
	UserID    string
	DeviceID  string
	Hash      string
	ExpiresAt time.Time
	// RevokedAt 非零表示这条令牌已被单独撤销（或因所属设备被撤销而连带失效）。
	RevokedAt time.Time
	CreatedAt time.Time
}

// Store 是 auth 依赖的存储接口，由 metadata 包实现。
//
// 核销配对码必须是「同一个事务里校验、消费、登记设备、写入令牌」，
// 否则并发核销同一个码会出现两台设备都拿到凭据的情况。
type Store interface {
	// CreatePairingCode 保存配对码哈希。
	CreatePairingCode(ctx context.Context, c PairingCode) error
	// RedeemPairingCode 原子核销配对码：校验有效期 → 标记已消费 → 登记/复用设备 → 写入令牌哈希。
	// 返回落库后的设备（指纹复用时沿用原设备 ID）。
	// 失败时返回 ErrInvalidPairingCode 或 ErrPairingCodeExpired。
	RedeemPairingCode(ctx context.Context, codeHash string, now time.Time, dev device.Device, tok SessionToken) (device.Device, error)
	// LookupSessionToken 按令牌哈希取出令牌与它所属的设备。
	// 失败时返回 ErrTokenNotFound / ErrTokenRevoked / ErrTokenExpired。
	LookupSessionToken(ctx context.Context, tokenHash string, now time.Time) (SessionToken, device.Device, error)
}

// Options 是 Service 的可选参数。零值字段取默认值。
type Options struct {
	// PairingTTL 是配对码有效期，默认 DefaultPairingTTL（600 秒）。
	PairingTTL time.Duration
	// TokenTTL 是会话令牌有效期，默认 DefaultTokenTTL。
	TokenTTL time.Duration
	// Now 便于测试注入假时钟；为零则用 time.Now。
	Now func() time.Time
}

// Service 是认证服务。
//
// MVP 是单用户自建服务，所以 Service 在构造时绑定一个用户 ID，
// 不把 userID 作为每个方法的参数来回传。
type Service struct {
	store      Store
	userID     string
	pairingTTL time.Duration
	tokenTTL   time.Duration
	now        func() time.Time
}

// NewService 构造认证服务。
func NewService(store Store, userID string, opts Options) *Service {
	if opts.PairingTTL <= 0 {
		opts.PairingTTL = DefaultPairingTTL
	}
	if opts.TokenTTL <= 0 {
		opts.TokenTTL = DefaultTokenTTL
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &Service{
		store:      store,
		userID:     userID,
		pairingTTL: opts.PairingTTL,
		tokenTTL:   opts.TokenTTL,
		now:        opts.Now,
	}
}

// RequestPairing 签发一条一次性配对码，返回落库记录与明文。
//
// 明文只在这里返回一次，调用方负责写进响应或打印到服务端控制台。
func (s *Service) RequestPairing(ctx context.Context) (PairingCode, string, error) {
	code, hash, err := GeneratePairingCode()
	if err != nil {
		return PairingCode{}, "", err
	}
	now := s.now()
	rec := PairingCode{
		ID:        newID("pcode"),
		UserID:    s.userID,
		Hash:      hash,
		ExpiresAt: now.Add(s.pairingTTL),
		CreatedAt: now,
	}
	if err := s.store.CreatePairingCode(ctx, rec); err != nil {
		return PairingCode{}, "", err
	}
	return rec, code, nil
}

// VerifyPairing 用配对码核销并登记设备，返回会话令牌记录、设备与令牌明文。
//
// fingerprint 是客户端本地持久化的匿名稳定标识；为空表示不上报（旧客户端），
// 服务端按原逻辑新建身份行。非空时命中同用户未撤销的同指纹身份则复用该行。
func (s *Service) VerifyPairing(ctx context.Context, rawCode, deviceName, platform, fingerprint string) (SessionToken, device.Device, string, error) {
	code, err := NormalizePairingCode(rawCode)
	if err != nil {
		return SessionToken{}, device.Device{}, "", err
	}
	deviceName = strings.TrimSpace(deviceName)
	platform = strings.TrimSpace(platform)
	fingerprint = strings.TrimSpace(fingerprint)
	if deviceName == "" || platform == "" {
		return SessionToken{}, device.Device{}, "", ErrDeviceInfoMissing
	}
	if len(fingerprint) > fingerprintMaxLen {
		return SessionToken{}, device.Device{}, "", ErrFingerprintInvalid
	}

	now := s.now()
	dev := device.Device{
		ID:          newID("dev"),
		UserID:      s.userID,
		DisplayName: deviceName,
		Platform:    platform,
		Fingerprint: fingerprint,
		CreatedAt:   now,
	}
	token, tokenHash, err := GenerateSessionToken()
	if err != nil {
		return SessionToken{}, device.Device{}, "", err
	}
	tok := SessionToken{
		ID:        newID("tok"),
		UserID:    s.userID,
		DeviceID:  dev.ID,
		Hash:      tokenHash,
		ExpiresAt: now.Add(s.tokenTTL),
		CreatedAt: now,
	}
	savedDev, err := s.store.RedeemPairingCode(ctx, HashSecret(code), now, dev, tok)
	if err != nil {
		return SessionToken{}, device.Device{}, "", err
	}
	// 复用场景下令牌挂到原设备行；新建设备行时 DeviceID 本就是 dev.ID。
	tok.DeviceID = savedDev.ID
	return tok, savedDev, token, nil
}

// Authenticate 校验 Bearer 令牌明文，返回令牌记录与所属设备。
func (s *Service) Authenticate(ctx context.Context, plainToken string) (SessionToken, device.Device, error) {
	plainToken = strings.TrimSpace(plainToken)
	if plainToken == "" {
		return SessionToken{}, device.Device{}, ErrTokenNotFound
	}
	return s.store.LookupSessionToken(ctx, HashSecret(plainToken), s.now())
}

// newID 生成带前缀的随机标识，例如 dev_9f3c1a...。
//
// 用 crypto/rand 而不是时间戳：ID 不应可预测，也不该因为同毫秒并发而碰撞。
func newID(prefix string) string {
	buf := make([]byte, 12)
	if _, err := rand.Read(buf); err != nil {
		// crypto/rand 失败在正常系统上意味着底层熵源坏了，继续跑没有意义。
		panic("auth: 无法获取随机数: " + err.Error())
	}
	return prefix + "_" + hex.EncodeToString(buf)
}
