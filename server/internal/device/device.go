// Package device 负责设备登记、查询与撤销。
//
// 撤销能力是设计文档第 13 节验收标准的一条（「可撤销丢失设备的服务端凭据」），
// 所以这里的 Revoke 不只是打个标记——它必须同时让该设备已签发的会话令牌立即失效。
package device

import (
	"context"
	"errors"
	"time"
)

// ErrNotFound 表示设备不存在。
var ErrNotFound = errors.New("device: 设备不存在")

// ErrAlreadyRevoked 表示设备此前已被撤销。上层可以把它当作幂等成功，
// 但需要区分「这次真的撤销了」和「早就撤过了」时用它判断。
var ErrAlreadyRevoked = errors.New("device: 设备此前已撤销")

// Device 对应服务端 devices 表（设计文档第 128 行）。
type Device struct {
	ID          string
	UserID      string
	DisplayName string
	Platform    string
	// Fingerprint 是客户端本地持久化的匿名稳定标识（B3）；空表示该客户端
	// 不上报指纹（旧版本 / 手工配对），配对时每次新建身份行。
	Fingerprint string
	// RevokedAt 非零即表示该设备的凭据已撤销，不再能换取会话令牌。
	RevokedAt  time.Time
	LastSeenAt time.Time
	CreatedAt  time.Time
}

// Revoked 报告设备是否已被撤销。
func (d Device) Revoked() bool { return !d.RevokedAt.IsZero() }

// Store 是 device 依赖的存储接口，由 metadata 包实现。
type Store interface {
	// List 列出某用户的设备；includeRevoked=false 时排除已撤销条目。
	List(ctx context.Context, userID string, includeRevoked bool) ([]Device, error)
	// Get 按 ID 取设备，不存在返回 ErrNotFound。
	Get(ctx context.Context, id string) (Device, error)
	// Revoke 撤销设备：置 devices.revoked_at，并在同一事务里把该设备名下所有
	// 未撤销的 session_token 凭据一并置 revoked_at。
	// 不做这一步的话，被撤销设备的旧令牌还能继续用，撤销就是假的。
	Revoke(ctx context.Context, userID, id string, at time.Time) error
	// Touch 更新设备最后活动时间。失败不应影响请求处理，调用方可忽略错误。
	Touch(ctx context.Context, id string, at time.Time) error
}

// Service 包装 Store，给 HTTP 层提供比裸 Store 更窄的接口。
type Service struct {
	store Store
}

// NewService 构造设备服务。
func NewService(store Store) *Service { return &Service{store: store} }

// List 列出某用户的设备；includeRevoked=false 时排除已撤销条目。
func (s *Service) List(ctx context.Context, userID string, includeRevoked bool) ([]Device, error) {
	return s.store.List(ctx, userID, includeRevoked)
}

// Touch 刷新设备最后活动时间；失败只由调用方忽略，不改变认证结论。
func (s *Service) Touch(ctx context.Context, id string, at time.Time) error {
	return s.store.Touch(ctx, id, at)
}

// Revoke 撤销指定设备。设备不属于该用户时返回 ErrNotFound，
// 避免用别人的设备 ID 探测设备是否存在。
func (s *Service) Revoke(ctx context.Context, userID, id string, at time.Time) error {
	dev, err := s.store.Get(ctx, id)
	if err != nil {
		return err
	}
	if dev.UserID != userID {
		return ErrNotFound
	}
	return s.store.Revoke(ctx, userID, id, at)
}
