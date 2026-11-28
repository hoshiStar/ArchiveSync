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
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ---------------------------------------------------------------------------
// client 指令 API（提交 2）：路径 / 字段 / 错误码映射严格按契约 §4.5
// ---------------------------------------------------------------------------

// rawRequest 记录桩收到的最近一次请求。
type rawRequest struct {
	method, path, body string
}

// rawCaptureServer 万能桩：把所有请求记进 got，固定回 status + resp。
func rawCaptureServer(t *testing.T, status int, resp string, got *rawRequest) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		*got = rawRequest{method: r.Method, path: r.URL.RequestURI(), body: string(raw)}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		fmt.Fprint(w, resp)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestPullCommandsPathAndParse(t *testing.T) {
	const view = `{
	  "since":41,"latest_seq":44,"limit":100,
	  "commands":[
	    {"seq":42,"id":"cmd_a","source_device_id":"dev_p","target_device_id":"dev_t","type":"restore_request","status":"queued","payload":{"object_id":"obj_1","version_id":"ver_9"},"created_at":"2026-11-28T07:00:00Z","expires_at":"2026-11-29T07:00:00Z"},
	    {"seq":44,"id":"cmd_b","source_device_id":"dev_p","target_device_id":"dev_t","type":"restore_request","status":"done","payload":{"object_id":"obj_1","version_id":"ver_8"},"result":{"previous_version_id":"ver_7"},"created_at":"2026-11-28T07:00:00Z","accepted_at":"2026-11-28T07:00:20Z","finished_at":"2026-11-28T07:00:21Z","expires_at":"2026-11-29T07:00:00Z"}
	  ]}`
	tests := []struct {
		name         string
		since        int64
		limit        int
		wantPath     string
		wantLatest   int64
		wantStatuses []string
	}{
		{
			name:         "显式 limit 按原样拼在查询串里",
			since:        41,
			limit:        100,
			wantPath:     "/api/v1/commands?role=target&since=41&limit=100",
			wantLatest:   44,
			wantStatuses: []string{"queued", "done"},
		},
		{
			name:         "limit 缺省时不拼 limit 参数（服务端用默认 100）",
			since:        0,
			limit:        0,
			wantPath:     "/api/v1/commands?role=target&since=0",
			wantLatest:   44,
			wantStatuses: []string{"queued", "done"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got rawRequest
			srv := rawCaptureServer(t, 200, view, &got)
			cmds, latest, err := NewClient(srv.URL, "tok").PullCommands(context.Background(), "target", tt.since, tt.limit)
			if err != nil {
				t.Fatal(err)
			}
			if got.method != http.MethodGet || got.path != tt.wantPath {
				t.Fatalf("请求 = %s %s，期望 GET %s", got.method, got.path, tt.wantPath)
			}
			if latest != tt.wantLatest {
				t.Fatalf("latest_seq = %d，期望 %d", latest, tt.wantLatest)
			}
			if len(cmds) != 2 {
				t.Fatalf("指令条数 = %d，期望 2", len(cmds))
			}
			// seq 游标语义：视图按 seq 升序，payload / result 字段与契约一致。
			if cmds[0].Seq != 42 || cmds[0].Payload.ObjectID != "obj_1" || cmds[0].Payload.VersionID != "ver_9" {
				t.Fatalf("第 1 条解析错误: %+v", cmds[0])
			}
			if cmds[1].Status != "done" || cmds[1].Result == nil || cmds[1].Result.PreviousVersionID != "ver_7" {
				t.Fatalf("第 2 条解析错误: %+v", cmds[1])
			}
			if cmds[0].ErrorCode != "" || cmds[1].AcceptedAt == "" {
				t.Fatalf("空值字段应缺席（omitempty）: %+v", cmds)
			}
		})
	}
}

func TestCommandActionRequests(t *testing.T) {
	tests := []struct {
		name     string
		call     func(c *Client) (DeviceCommand, error)
		wantPath string
		wantBody string
	}{
		{
			name:     "accept 无请求体，路径带指令 id",
			call:     func(c *Client) (DeviceCommand, error) { return c.AcceptCommand(context.Background(), "cmd_a") },
			wantPath: "/api/v1/commands/cmd_a/accept",
			wantBody: "",
		},
		{
			name: "complete 的 body 是 {result:{previous_version_id}}",
			call: func(c *Client) (DeviceCommand, error) {
				return c.CompleteCommand(context.Background(), "cmd_a", CommandResult{PreviousVersionID: "ver_prev"})
			},
			wantPath: "/api/v1/commands/cmd_a/complete",
			wantBody: `{"result":{"previous_version_id":"ver_prev"}}`,
		},
		{
			name: "fail 的 body 是 {error_code}",
			call: func(c *Client) (DeviceCommand, error) {
				return c.FailCommand(context.Background(), "cmd_a", "game_running")
			},
			wantPath: "/api/v1/commands/cmd_a/fail",
			wantBody: `{"error_code":"game_running"}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got rawRequest
			srv := rawCaptureServer(t, 200, `{"seq":1,"id":"cmd_a","source_device_id":"dev_p","target_device_id":"dev_t","type":"restore_request","status":"running","payload":{"object_id":"obj_1","version_id":"ver_1"},"created_at":"2026-11-28T07:00:00Z","accepted_at":"2026-11-28T07:00:20Z","expires_at":"2026-11-29T07:00:00Z"}`, &got)
			cmd, err := tt.call(NewClient(srv.URL, "tok"))
			if err != nil {
				t.Fatal(err)
			}
			if got.method != http.MethodPost || got.path != tt.wantPath {
				t.Fatalf("请求 = %s %s，期望 POST %s", got.method, got.path, tt.wantPath)
			}
			if strings.TrimSpace(got.body) != tt.wantBody {
				t.Fatalf("请求体 = %q，期望 %q", got.body, tt.wantBody)
			}
			if cmd.Status != "running" || cmd.ID != "cmd_a" {
				t.Fatalf("视图解析错误: %+v", cmd)
			}
		})
	}
}

func TestCommandActionErrorMapping(t *testing.T) {
	tests := []struct {
		name       string
		status     int
		resp       string
		call       func(c *Client) (DeviceCommand, error)
		wantStatus int
		wantCode   string
	}{
		{
			name:       "对已取消/过期指令 accept 回 409 command_not_actionable",
			status:     409,
			resp:       `{"error":"command_not_actionable","message":"指令当前状态不允许该操作"}`,
			call:       func(c *Client) (DeviceCommand, error) { return c.AcceptCommand(context.Background(), "cmd_a") },
			wantStatus: 409,
			wantCode:   "command_not_actionable",
		},
		{
			name:       "fail 的 error_code 不在枚举内回 400 invalid_request",
			status:     400,
			resp:       `{"error":"invalid_request","message":"error_code 必须是 ..."}`,
			call:       func(c *Client) (DeviceCommand, error) { return c.FailCommand(context.Background(), "cmd_a", "nope") },
			wantStatus: 400,
			wantCode:   "invalid_request",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got rawRequest
			srv := rawCaptureServer(t, tt.status, tt.resp, &got)
			_, err := tt.call(NewClient(srv.URL, "tok"))
			var apiErr *APIError
			if !errors.As(err, &apiErr) {
				t.Fatalf("期望 APIError，得到 %v", err)
			}
			if apiErr.Status != tt.wantStatus || apiErr.Code != tt.wantCode {
				t.Fatalf("错误 = %v，期望 %d %s", apiErr, tt.wantStatus, tt.wantCode)
			}
		})
	}
}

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
