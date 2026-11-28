//go:build !windows && !darwin

package tray

// 其他平台（Linux 等）没有托盘图形入口，也不做开机自启：一律返回 ErrAutostartUnsupported，
// 保证 `GOOS=linux go build ./...` / `go test ./...` 通过。Autostart.Sync 会把它记成
// 失败原因，不会 panic。
type unsupportedRegistrar struct{}

func newAutostartRegistrar(AutostartOptions) AutostartRegistrar { return unsupportedRegistrar{} }

func (unsupportedRegistrar) Registered() (bool, error) { return false, ErrAutostartUnsupported }
func (unsupportedRegistrar) Register() error           { return ErrAutostartUnsupported }
func (unsupportedRegistrar) Unregister() error         { return ErrAutostartUnsupported }
