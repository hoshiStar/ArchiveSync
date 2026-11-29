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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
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

// ---------------------------------------------------------------------------
// 指令桩服务端：契约 §4.5 的最小实现（对象 / 版本 / 回滚 / 下载沿用
// handoffServer 的形状；指令状态机按 4.5.2 / 4.5.6 实现到本卡测试需要的程度）
// ---------------------------------------------------------------------------

const (
	cmdObjID  = "obj_1"
	cmdFolder = "f1"
	cmdPath   = "/GameSaves/ER/ER0000.sl2"
	cmdFile   = "ER0000.sl2"

	saveV1 = "save v1 content" // ver_B1：指令要恢复到的目标版本
	saveV2 = "save v2 content" // ver_B2：当前版本（B 机本地内容）
)

type stubVersion struct {
	id      string
	hash    string
	size    int64
	device  string
	created string
	content []byte
}

// stubCommand 复用 agent.DeviceCommand 作为存储与 JSON 视图（omitempty 语义同）。
type stubCommand struct {
	view DeviceCommand
}

type commandServer struct {
	mu  sync.Mutex
	srv *httptest.Server

	// 桩时钟：租约测试用 advance 推进；其余用真实时刻。
	base   time.Time
	offset time.Duration

	uploadDevice string // complete 时版本行记录的上传设备（模拟另一台机器）
	versions     map[string]stubVersion
	current      string

	commands map[string]*stubCommand
	nextSeq  int64

	rollbackErr string        // 注入：rollback 返回该错误码（HTTP 404）
	contentBody []byte        // 注入：content 端点返回该内容（哈希不一致场景）
	acceptGate  chan struct{} // 非 nil：accept 阻塞直到关闭（幂等测试）

	completeErrStatus int // 注入：complete 返回该状态码（回执丢失场景）

	accepts       int
	rollbacks     int
	commandCompl  int // 指令 complete 次数
	uploadCompl   int // 上传 complete 次数（模拟另一台机器上传）
	fails         map[string]int
	downloads     int
	uploadCreates int
	pulls         []string

	// acceptAttempts 在 accept 门（acceptGate）之前计数：门阻塞期间也能观察到
	// 「请求已到达」，幂等测试据此等待，避免等一个永远不会增长的计数。
	acceptAttempts int
	// sessions 记录开会话请求体（complete 端点不带 content_hash / size，
	// 服务端语义是从会话取，见契约 2.2 / 2.3）。
	sessions map[string]map[string]any
}

func newCommandServer(t *testing.T) *commandServer {
	t.Helper()
	cs := &commandServer{
		base:     time.Date(2026, 11, 28, 15, 0, 0, 0, time.UTC),
		versions: map[string]stubVersion{},
		commands: map[string]*stubCommand{},
		sessions: map[string]map[string]any{},
		fails:    map[string]int{},
	}
	mux := http.NewServeMux()

	// POST /api/v1/commands：发起指令（4.5.3）。source 不在请求体里（取令牌），
	// 桩用固定值 dev_phone 代表发起方。
	mux.HandleFunc("POST /api/v1/commands", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			TargetDeviceID string         `json:"target_device_id"`
			Type           string         `json:"type"`
			Payload        CommandPayload `json:"payload"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.TargetDeviceID == "" ||
			body.Type != "restore_request" || body.Payload.ObjectID == "" || body.Payload.VersionID == "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_payload","message":"bad payload"}`))
			return
		}
		cs.mu.Lock()
		cs.nextSeq++
		now := cs.now()
		cmd := stubCommand{view: DeviceCommand{
			Seq:            cs.nextSeq,
			ID:             fmt.Sprintf("cmd_%024x", cs.nextSeq),
			SourceDeviceID: "dev_phone",
			TargetDeviceID: body.TargetDeviceID,
			Type:           body.Type,
			Status:         "queued",
			Payload:        body.Payload,
			CreatedAt:      now.UTC().Format(time.RFC3339),
			ExpiresAt:      now.Add(24 * time.Hour).UTC().Format(time.RFC3339),
		}}
		cs.commands[cmd.view.ID] = &cmd
		cs.mu.Unlock()
		writeCommandView(w, http.StatusOK, cmd.view)
	})

	// GET /api/v1/commands?role=&since=：按角色游标拉取（4.5.4）。
	mux.HandleFunc("GET /api/v1/commands", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		role := q.Get("role")
		if role != "target" && role != "source" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_request","message":"role"}`))
			return
		}
		var since int64
		fmt.Sscanf(q.Get("since"), "%d", &since)
		cs.mu.Lock()
		cs.pulls = append(cs.pulls, role+"@"+q.Get("since"))
		now := cs.now()
		// 惰性过期：拉取时把已过 expires_at 的 queued 置 expired（4.5.2）。
		for _, c := range cs.commands {
			if c.view.Status == "queued" {
				if exp, err := time.Parse(time.RFC3339, c.view.ExpiresAt); err == nil && exp.Before(now) {
					c.view.Status = "expired"
					c.view.FinishedAt = now.UTC().Format(time.RFC3339)
				}
			}
		}
		out := struct {
			Since     int64           `json:"since"`
			LatestSeq int64           `json:"latest_seq"`
			Limit     int             `json:"limit"`
			Commands  []DeviceCommand `json:"commands"`
		}{Since: since, Limit: 100, Commands: []DeviceCommand{}}
		ids := make([]string, 0, len(cs.commands))
		for id, c := range cs.commands {
			own := (role == "target" && c.view.TargetDeviceID == "dev_B") ||
				(role == "source" && c.view.SourceDeviceID == "dev_phone")
			if own && c.view.Seq > since {
				out.Commands = append(out.Commands, c.view)
			}
			if own {
				ids = append(ids, id)
			}
		}
		for _, id := range ids {
			if c := cs.commands[id]; (role == "target" && c.view.TargetDeviceID == "dev_B") ||
				(role == "source" && c.view.SourceDeviceID == "dev_phone") {
				if c.view.Seq > out.LatestSeq {
					out.LatestSeq = c.view.Seq
				}
			}
		}
		cs.mu.Unlock()
		sortCommandViews(out.Commands)
		writeJSONRaw(w, mustJSON(out))
	})

	// GET /api/v1/commands/{id}：详情（测试断言用）。
	mux.HandleFunc("GET /api/v1/commands/{id}", func(w http.ResponseWriter, r *http.Request) {
		cs.mu.Lock()
		c := cs.commands[r.PathValue("id")]
		cs.mu.Unlock()
		if c == nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"not_found","message":"no command"}`))
			return
		}
		writeCommandView(w, http.StatusOK, c.view)
	})

	// POST /api/v1/commands/{id}/accept（4.5.6）：queued → running，租约内幂等。
	mux.HandleFunc("POST /api/v1/commands/{id}/accept", func(w http.ResponseWriter, r *http.Request) {
		cs.mu.Lock()
		cs.acceptAttempts++
		cs.mu.Unlock()
		if cs.acceptGate != nil {
			<-cs.acceptGate
		}
		cs.mu.Lock()
		defer cs.mu.Unlock()
		cs.accepts++
		c := cs.commands[r.PathValue("id")]
		if c == nil {
			writeCommandError(w, http.StatusNotFound, "not_found")
			return
		}
		now := cs.now()
		switch c.view.Status {
		case "queued":
			c.view.Status = "running"
			c.view.AcceptedAt = now.UTC().Format(time.RFC3339)
		case "running":
			acc, _ := time.Parse(time.RFC3339, c.view.AcceptedAt)
			if now.Sub(acc) >= 10*time.Minute {
				// 租约超时：重新接手，刷新 accepted_at（至少一次语义）。
				c.view.AcceptedAt = now.UTC().Format(time.RFC3339)
			}
			// 租约内：幂等返回当前视图，不刷新。
		default:
			writeCommandError(w, http.StatusConflict, "command_not_actionable")
			return
		}
		writeCommandView(w, http.StatusOK, c.view)
	})

	// POST /api/v1/commands/{id}/complete（4.5.7）。
	mux.HandleFunc("POST /api/v1/commands/{id}/complete", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Result CommandResult `json:"result"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		cs.mu.Lock()
		defer cs.mu.Unlock()
		if cs.completeErrStatus != 0 {
			writeCommandError(w, cs.completeErrStatus, "internal")
			return
		}
		c := cs.commands[r.PathValue("id")]
		if c == nil {
			writeCommandError(w, http.StatusNotFound, "not_found")
			return
		}
		if c.view.Status != "running" {
			writeCommandError(w, http.StatusConflict, "command_not_actionable")
			return
		}
		cs.commandCompl++
		c.view.Status = "done"
		c.view.Result = &body.Result
		c.view.FinishedAt = cs.now().UTC().Format(time.RFC3339)
		writeCommandView(w, http.StatusOK, c.view)
	})

	// POST /api/v1/commands/{id}/fail（4.5.8）：error_code 枚举校验同服务端。
	mux.HandleFunc("POST /api/v1/commands/{id}/fail", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ErrorCode string `json:"error_code"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		cs.mu.Lock()
		defer cs.mu.Unlock()
		c := cs.commands[r.PathValue("id")]
		if c == nil {
			writeCommandError(w, http.StatusNotFound, "not_found")
			return
		}
		if c.view.Status != "running" {
			writeCommandError(w, http.StatusConflict, "command_not_actionable")
			return
		}
		switch body.ErrorCode {
		case "game_running", "file_locked", "disk_full", "download_failed", "version_pruned", "unknown":
		default:
			writeCommandError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		cs.fails[body.ErrorCode]++
		c.view.Status = "failed"
		c.view.ErrorCode = body.ErrorCode
		c.view.FinishedAt = cs.now().UTC().Format(time.RFC3339)
		writeCommandView(w, http.StatusOK, c.view)
	})

	// POST /api/v1/commands/{id}/cancel（4.5.9）：仅 queued 可取消。
	mux.HandleFunc("POST /api/v1/commands/{id}/cancel", func(w http.ResponseWriter, r *http.Request) {
		cs.mu.Lock()
		defer cs.mu.Unlock()
		c := cs.commands[r.PathValue("id")]
		if c == nil {
			writeCommandError(w, http.StatusNotFound, "not_found")
			return
		}
		if c.view.Status != "queued" {
			writeCommandError(w, http.StatusConflict, "command_not_actionable")
			return
		}
		c.view.Status = "canceled"
		c.view.FinishedAt = cs.now().UTC().Format(time.RFC3339)
		writeCommandView(w, http.StatusOK, c.view)
	})

	// POST /api/v1/objects/obj_1/rollback（4.4.2）：previous_version_id 回显。
	mux.HandleFunc("POST /api/v1/objects/"+cmdObjID+"/rollback", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			VersionID string `json:"version_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		cs.mu.Lock()
		defer cs.mu.Unlock()
		cs.rollbacks++
		if cs.rollbackErr != "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(fmt.Sprintf(`{"error":%q,"message":"rollback injected"}`, cs.rollbackErr)))
			return
		}
		if _, ok := cs.versions[body.VersionID]; !ok {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"version_pruned","message":"gone"}`))
			return
		}
		previous := cs.current
		cs.current = body.VersionID
		writeJSONRaw(w, fmt.Sprintf(`{"object":%s,"previous_version_id":%q}`, cs.objectJSONLocked(), previous))
	})

	// GET /api/v1/objects/obj_1：对象元数据。
	mux.HandleFunc("GET /api/v1/objects/"+cmdObjID, func(w http.ResponseWriter, r *http.Request) {
		cs.mu.Lock()
		defer cs.mu.Unlock()
		writeJSONRaw(w, fmt.Sprintf(`{"object":%s}`, cs.objectJSONLocked()))
	})

	// GET /api/v1/objects/obj_1/versions：版本列表（含 is_current）。
	mux.HandleFunc("GET /api/v1/objects/"+cmdObjID+"/versions", func(w http.ResponseWriter, r *http.Request) {
		cs.mu.Lock()
		defer cs.mu.Unlock()
		var rows []string
		for _, v := range cs.sortedVersionsLocked() {
			rows = append(rows, fmt.Sprintf(`{"id":%q,"size":%d,"content_hash":%q,"device_id":%q,"created_at":%q,"is_current":%t}`,
				v.id, v.size, v.hash, v.device, v.created, v.id == cs.current))
		}
		writeJSONRaw(w, fmt.Sprintf(`{"object_id":%q,"current_version_id":%q,"retained_limit":5,"versions":[%s]}`,
			cmdObjID, cs.current, strings.Join(rows, ",")))
	})

	// GET /api/v1/objects/obj_1/content：当前版本内容。
	mux.HandleFunc("GET /api/v1/objects/"+cmdObjID+"/content", func(w http.ResponseWriter, r *http.Request) {
		cs.mu.Lock()
		body := cs.contentBody
		if body == nil {
			body = cs.versions[cs.current].content
		}
		cs.downloads++
		cs.mu.Unlock()
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(body)
	})

	// 上传三步（模拟另一台机器 A 上传新版本，双 state 用）。
	mux.HandleFunc("POST /api/v1/uploads", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		cs.mu.Lock()
		cs.uploadCreates++
		cs.sessions["up1"] = body
		cs.mu.Unlock()
		writeJSONRaw(w, `{"upload_id":"up1","object_id":"obj_1","chunk_size":8388608,"byte_offset":0,"total_size":0,"created":true}`)
	})
	mux.HandleFunc("/api/v1/uploads/", func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/uploads/"), "/")
		if len(parts) == 1 && r.Method == http.MethodPut {
			writeJSONRaw(w, `{"upload_id":"up1","byte_offset":1,"total_size":1,"chunk_size":8388608}`)
			return
		}
		if len(parts) == 2 && parts[1] == "complete" && r.Method == http.MethodPost {
			// POST .../complete：A 的新版本成为 current。content_hash / size
			// 从开会话请求体取（complete 的 body 为空，契约 2.3）。
			cs.mu.Lock()
			sess := cs.sessions["up1"]
			cs.uploadCompl++
			hash, _ := sess["content_hash"].(string)
			size, _ := sess["size"].(float64)
			verID := fmt.Sprintf("ver_A%d", cs.uploadCompl)
			cs.versions[verID] = stubVersion{id: verID, hash: hash, size: int64(size), device: cs.uploadDevice,
				created: cs.now().UTC().Format(time.RFC3339), content: []byte{}}
			cs.current = verID
			created := cs.versions[verID].created
			dev := cs.uploadDevice
			cs.mu.Unlock()
			writeJSONRaw(w, fmt.Sprintf(`{"object":{"id":%q,"folder_id":%q,"logical_path":%q,"name":%q,"current_version_id":%q,"size":%d,"content_hash":%q},"version":{"id":%q,"size":%d,"content_hash":%q,"device_id":%q,"created_at":%q,"is_current":true},"created":true}`,
				cmdObjID, cmdFolder, cmdPath, cmdFile, verID, int64(size), hash, verID, int64(size), hash, dev, created))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"not_found","message":"upload path"}`))
	})

	// PUT /api/v1/folders/{id}：Run 主循环启动轮的 EnsureFolder 用。
	mux.HandleFunc("/api/v1/folders/"+cmdFolder, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusMethodNotAllowed)
			_, _ = w.Write([]byte(`{"error":"method_not_allowed","message":"method"}`))
			return
		}
		writeJSONRaw(w, fmt.Sprintf(`{"folder":{"id":%q,"logical_path":%q,"name":"ER","sync_mode":"sync","version_retention":"tiered","conflict_policy":"handoff"},"created":true}`, cmdFolder, cmdPath))
	})

	cs.srv = httptest.NewServer(mux)
	t.Cleanup(cs.srv.Close)
	return cs
}

// now 返回桩当前时刻（base + offset，offset 由 advance 推进）。
func (cs *commandServer) now() time.Time { return cs.base.Add(cs.offset) }

// advance 推进桩时钟（租约测试用）。
func (cs *commandServer) advance(d time.Duration) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	cs.offset += d
}

// addVersion 预置一个版本（不经上传路径，测试布置用）。
func (cs *commandServer) addVersion(id, device, content string) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	cs.versions[id] = stubVersion{
		id: id, hash: hashFileHex(content), size: int64(len(content)), device: device,
		created: cs.now().UTC().Format(time.RFC3339), content: []byte(content),
	}
}

// sortedVersionsLocked 按 id 排序输出（versions map 遍历序不稳定）。
func (cs *commandServer) sortedVersionsLocked() []stubVersion {
	out := make([]stubVersion, 0, len(cs.versions))
	for _, v := range cs.versions {
		out = append(out, v)
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j].id < out[j-1].id; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

// objectJSONLocked 构造对象视图（调用方须持锁）。
func (cs *commandServer) objectJSONLocked() string {
	v := cs.versions[cs.current]
	return fmt.Sprintf(`{"id":%q,"folder_id":%q,"logical_path":%q,"name":%q,"current_version_id":%q,"current_version_device_id":%q,"size":%d,"content_hash":%q}`,
		cmdObjID, cmdFolder, cmdPath, cmdFile, cs.current, v.device, v.size, v.hash)
}

// versionHash 返回指定版本的哈希（本地断言用）。
func (cs *commandServer) versionHash(t *testing.T, id string) string {
	t.Helper()
	cs.mu.Lock()
	defer cs.mu.Unlock()
	v, ok := cs.versions[id]
	if !ok {
		t.Fatalf("桩上没有版本 %s", id)
	}
	return v.hash
}

func writeCommandView(w http.ResponseWriter, status int, view DeviceCommand) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(view)
}

func writeCommandError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(fmt.Sprintf(`{"error":%q,"message":"stub"}`, code)))
}

func sortCommandViews(cmds []DeviceCommand) {
	for i := 1; i < len(cmds); i++ {
		for j := i; j > 0 && cmds[j].Seq < cmds[j-1].Seq; j-- {
			cmds[j], cmds[j-1] = cmds[j-1], cmds[j]
		}
	}
}

func mustJSON(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(raw)
}

// --- 桩的测试侧动作（走真实 HTTP，保持与客户端同一条链路）---

func (cs *commandServer) createCommand(t *testing.T, source, target, objectID, versionID string) DeviceCommand {
	t.Helper()
	body := map[string]any{
		"target_device_id": target,
		"type":             "restore_request",
		"payload":          map[string]string{"object_id": objectID, "version_id": versionID},
	}
	resp, err := http.Post(cs.srv.URL+"/api/v1/commands", "application/json", strings.NewReader(mustJSON(body)))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var view DeviceCommand
	if err := json.NewDecoder(resp.Body).Decode(&view); err != nil {
		t.Fatal(err)
	}
	if view.ID == "" || view.Status != "queued" {
		t.Fatalf("发起指令结果异常: %+v", view)
	}
	return view
}

func (cs *commandServer) cancelCommand(t *testing.T, id string) {
	t.Helper()
	resp, err := http.Post(cs.srv.URL+"/api/v1/commands/"+id+"/cancel", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("取消指令失败: HTTP %d", resp.StatusCode)
	}
}

// commandView 读单条指令视图（断言状态 / result / error_code）。
func (cs *commandServer) commandView(t *testing.T, id string) DeviceCommand {
	t.Helper()
	resp, err := http.Get(cs.srv.URL + "/api/v1/commands/" + id)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var view DeviceCommand
	if err := json.NewDecoder(resp.Body).Decode(&view); err != nil {
		t.Fatal(err)
	}
	return view
}

func (cs *commandServer) acceptCount() int {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	return cs.accepts
}

func (cs *commandServer) rollbackCount() int {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	return cs.rollbacks
}

// commandCompleteCount 返回指令 complete 回执次数（区别于上传 complete）。
func (cs *commandServer) commandCompleteCount() int {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	return cs.commandCompl
}

// uploadCompleteCount 返回上传 complete 次数（另一台机器上传新版本用）。
func (cs *commandServer) uploadCompleteCount() int {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	return cs.uploadCompl
}

func (cs *commandServer) failCount(code string) int {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	return cs.fails[code]
}

func (cs *commandServer) pullCount() int {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	return len(cs.pulls)
}

func (cs *commandServer) acceptAttemptCount() int {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	return cs.acceptAttempts
}

func (cs *commandServer) uploadCreateCount() int {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	return cs.uploadCreates
}

// forceAccept 不走 accept 端点、直接把指令置为 running（模拟上一进程执行中
// 崩溃的残留），acceptedAt 回退 acceptedAgo。
func (cs *commandServer) forceAccept(id string, acceptedAgo time.Duration) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	c := cs.commands[id]
	c.view.Status = "running"
	c.view.AcceptedAt = cs.now().Add(-acceptedAgo).UTC().Format(time.RFC3339)
}

// ---------------------------------------------------------------------------
// 执行器测试（提交 3）：单条指令的执行与回执，同步驱动
// ---------------------------------------------------------------------------

// commandFixture 建好 B 机环境：桩服务端、B 的 state（obj_1 → ver_B2）与
// 本地文件（v2 内容）。
type commandFixture struct {
	cs     *commandServer
	s      *Syncer
	target Target
	path   string
	stDir  string
	buf    *bytes.Buffer
}

func newCommandFixture(t *testing.T) *commandFixture {
	t.Helper()
	cs := newCommandServer(t)
	cs.addVersion("ver_B1", "dev_B", saveV1)
	cs.addVersion("ver_B2", "dev_B", saveV2)
	cs.mu.Lock()
	cs.current = "ver_B2"
	cs.mu.Unlock()

	dir := t.TempDir()
	path := filepath.Join(dir, cmdFile)
	if err := os.WriteFile(path, []byte(saveV2), 0o644); err != nil {
		t.Fatal(err)
	}
	stDir := t.TempDir()
	st, err := LoadState(stDir)
	if err != nil {
		t.Fatal(err)
	}
	rec := st.Target("er")
	rec.Files[cmdFile] = FileRecord{ObjectID: cmdObjID, VersionID: "ver_B2", Hash: hashFileHex(saveV2), Size: int64(len(saveV2))}
	st.PutTarget("er", *rec)
	if err := st.Save(); err != nil {
		t.Fatal(err)
	}
	cfg := &Config{}
	cfg.Targets = []Target{{
		ID:                "er",
		LocalPath:         path,
		RemoteFolderID:    cmdFolder,
		RemoteLogicalPath: cmdPath,
		Mode:              ModeSingleFile,
		ConflictPolicy:    PolicyHandoff,
		PauseWhenRunning:  []string{"game.exe"},
	}}
	buf := &bytes.Buffer{}
	s := NewSyncer(cfg, NewClient(cs.srv.URL, "tok"), st, log.New(buf, "", 0))
	// 进程检测统一注入为「没在跑」：单测不打真实 ps/tasklist，
	// 游戏运行场景由各用例显式覆盖。
	s.gameProcessCheck = func([]string) bool { return false }
	return &commandFixture{cs: cs, s: s, target: cfg.Targets[0], path: path, stDir: stDir, buf: buf}
}

// runCommand 同步驱动一次指令执行：启动执行协程并等回执事件，交给主循环处理。
func runCommand(t *testing.T, f *commandFixture, cmd DeviceCommand) commandEvent {
	t.Helper()
	go f.s.executeCommand(context.Background(), cmd, f.target, cmdFile)
	select {
	case ev := <-f.s.cmdEvents:
		f.s.handleCommandEvent(ev)
		return ev
	case <-time.After(5 * time.Second):
		t.Fatal("执行协程未在 5 秒内回执事件")
		return commandEvent{}
	}
}

func TestExecuteCommandEndToEnd(t *testing.T) {
	f := newCommandFixture(t)
	cmd := f.cs.createCommand(t, "dev_phone", "dev_B", cmdObjID, "ver_B1")

	ev := runCommand(t, f, cmd)
	if !ev.OK {
		t.Fatalf("应执行成功，实际 %+v（code=%s summary=%s）", ev, ev.Code, ev.Summary)
	}
	if ev.TargetID != "er" || ev.VersionID != "ver_B1" || ev.ObjectID != cmdObjID {
		t.Fatalf("回执事件字段错误: %+v", ev)
	}

	// 本地文件哈希 == 目标版本哈希。
	raw, err := os.ReadFile(f.path)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != saveV1 {
		t.Fatalf("本地文件内容 = %q，期望目标版本内容 %q", raw, saveV1)
	}
	if h, _, err := hashFile(f.path); err != nil || h != f.cs.versionHash(t, "ver_B1") {
		t.Fatalf("本地哈希 = %s（err=%v），期望 %s", h, err, f.cs.versionHash(t, "ver_B1"))
	}

	// 本地状态对齐到 ver_B1，否则下轮会把恢复后的内容再传一遍。
	rec := f.s.state.Target("er").Files[cmdFile]
	if rec.VersionID != "ver_B1" || rec.Hash != hashFileHex(saveV1) || rec.Size != int64(len(saveV1)) {
		t.Fatalf("文件记录 = %+v，期望对齐到 ver_B1", rec)
	}

	// 回执链路：accept / rollback / complete 各一次，previous_version_id 是恢复前版本。
	if f.cs.acceptCount() != 1 || f.cs.rollbackCount() != 1 || f.cs.commandCompleteCount() != 1 {
		t.Fatalf("回执次数 accept=%d rollback=%d complete=%d，期望各 1",
			f.cs.acceptCount(), f.cs.rollbackCount(), f.cs.commandCompleteCount())
	}
	view := f.cs.commandView(t, cmd.ID)
	if view.Status != "done" || view.Result == nil || view.Result.PreviousVersionID != "ver_B2" {
		t.Fatalf("指令终态 = %+v，期望 done 且 previous_version_id=ver_B2", view)
	}
}

func TestExecuteCommandFailsWhenGameRunning(t *testing.T) {
	f := newCommandFixture(t)
	f.s.gameProcessCheck = func([]string) bool { return true }
	cmd := f.cs.createCommand(t, "dev_phone", "dev_B", cmdObjID, "ver_B1")

	ev := runCommand(t, f, cmd)
	if ev.OK || ev.Code != "game_running" {
		t.Fatalf("应回执 game_running，实际 %+v", ev)
	}
	// 本地文件未动。
	raw, _ := os.ReadFile(f.path)
	if string(raw) != saveV2 {
		t.Fatalf("本地文件被改动: %q", raw)
	}
	// 守卫在回滚之前：rollback / complete 都没发生。
	if f.cs.rollbackCount() != 0 || f.cs.commandCompleteCount() != 0 || f.cs.failCount("game_running") != 1 {
		t.Fatalf("回执次数 rollback=%d complete=%d fail(game_running)=%d",
			f.cs.rollbackCount(), f.cs.commandCompleteCount(), f.cs.failCount("game_running"))
	}
	view := f.cs.commandView(t, cmd.ID)
	if view.Status != "failed" || view.ErrorCode != "game_running" {
		t.Fatalf("指令终态 = %+v，期望 failed/game_running", view)
	}
}

func TestExecuteCommandRollbackFailure(t *testing.T) {
	f := newCommandFixture(t)
	f.cs.mu.Lock()
	f.cs.rollbackErr = "version_pruned"
	f.cs.mu.Unlock()
	cmd := f.cs.createCommand(t, "dev_phone", "dev_B", cmdObjID, "ver_B1")

	ev := runCommand(t, f, cmd)
	if ev.OK || ev.Code != "version_pruned" {
		t.Fatalf("应回执 version_pruned，实际 %+v", ev)
	}
	raw, _ := os.ReadFile(f.path)
	if string(raw) != saveV2 {
		t.Fatalf("本地文件被改动: %q", raw)
	}
	if f.cs.commandCompleteCount() != 0 || f.cs.failCount("version_pruned") != 1 {
		t.Fatalf("回执次数 complete=%d fail=%d", f.cs.commandCompleteCount(), f.cs.failCount("version_pruned"))
	}
}

func TestExecuteCommandHashMismatchKeepsLocalIntact(t *testing.T) {
	f := newCommandFixture(t)
	// 下载内容被篡改：先落临时文件校验，不过则本地保持原内容（原子性）。
	f.cs.mu.Lock()
	f.cs.contentBody = []byte("corrupted-download-body")
	f.cs.mu.Unlock()
	cmd := f.cs.createCommand(t, "dev_phone", "dev_B", cmdObjID, "ver_B1")

	ev := runCommand(t, f, cmd)
	if ev.OK || ev.Code != "download_failed" {
		t.Fatalf("应回执 download_failed，实际 %+v", ev)
	}
	raw, _ := os.ReadFile(f.path)
	if string(raw) != saveV2 {
		t.Fatalf("本地文件应保持原内容，实际 %q", raw)
	}
	rec := f.s.state.Target("er").Files[cmdFile]
	if rec.VersionID != "ver_B2" {
		t.Fatalf("文件记录应不变，实际 %+v", rec)
	}
	// 下载落盘的临时文件不应残留。
	if _, err := os.Stat(f.path + ".archivesync-part"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("临时文件应清理干净: %v", err)
	}
	if f.cs.commandCompleteCount() != 0 || f.cs.failCount("download_failed") != 1 {
		t.Fatalf("回执次数 complete=%d fail=%d", f.cs.commandCompleteCount(), f.cs.failCount("download_failed"))
	}
}

func TestExecuteCommandAcceptConflictSkips(t *testing.T) {
	f := newCommandFixture(t)
	cmd := f.cs.createCommand(t, "dev_phone", "dev_B", cmdObjID, "ver_B1")
	f.cs.cancelCommand(t, cmd.ID) // 发起方在执行前取消

	ev := runCommand(t, f, cmd)
	if ev.OK || ev.Code != "" {
		t.Fatalf("被取消的指令不应执行也不应回执失败，实际 %+v", ev)
	}
	if f.cs.rollbackCount() != 0 || f.cs.commandCompleteCount() != 0 {
		t.Fatalf("取消后不应有任何执行动作")
	}
	if view := f.cs.commandView(t, cmd.ID); view.Status != "canceled" {
		t.Fatalf("指令状态应保持 canceled，实际 %s", view.Status)
	}
}

func TestExecuteCommandCompleteReceiptLostKeepsLocal(t *testing.T) {
	// complete 回执丢失（服务端 500）：恢复本身已成功、本地已替换；
	// 指令停在 running，由服务端租约超时后的重新接手兜底（至少一次）。
	f := newCommandFixture(t)
	f.cs.mu.Lock()
	f.cs.completeErrStatus = http.StatusInternalServerError
	f.cs.mu.Unlock()
	cmd := f.cs.createCommand(t, "dev_phone", "dev_B", cmdObjID, "ver_B1")

	ev := runCommand(t, f, cmd)
	if !ev.OK {
		t.Fatalf("恢复本身应算成功，实际 %+v（%s）", ev, ev.Summary)
	}
	raw, _ := os.ReadFile(f.path)
	if string(raw) != saveV1 {
		t.Fatalf("本地文件应已替换: %q", raw)
	}
	if view := f.cs.commandView(t, cmd.ID); view.Status != "running" {
		t.Fatalf("回执失败时指令应停在 running，实际 %s", view.Status)
	}
}

// ---------------------------------------------------------------------------
// 集成测试（提交 4）：tick 挂拉取、游标推进、跳过同步轮、租约接手。
// ---------------------------------------------------------------------------

// waitEvent 等执行协程的回执事件并交给主循环处理（真实 HTTP，毫秒级）。
func waitEvent(t *testing.T, f *commandFixture) commandEvent {
	t.Helper()
	select {
	case ev := <-f.s.cmdEvents:
		f.s.handleCommandEvent(ev)
		return ev
	case <-time.After(5 * time.Second):
		t.Fatal("执行协程未在 5 秒内回执事件")
		return commandEvent{}
	}
}

// waitFor 轮询等待条件成立（执行协程异步推进时用）。
func waitFor(t *testing.T, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("等待超时：%s", desc)
}

// TestCommandEndToEndViaTick 双 state 集成：另一台设备 A 上传新版本后，手机
// 发起「恢复到 PC」，B 的 tick 拉取执行，本地文件哈希 == 目标版本哈希；
// 恢复后的内容不回弹（不再上传），游标落盘。
func TestCommandEndToEndViaTick(t *testing.T) {
	f := newCommandFixture(t)

	// 双 state：A 机（另一套 state + client）经同一服务端上传 v3 成为当前版本。
	f.cs.mu.Lock()
	f.cs.uploadDevice = "dev_A"
	f.cs.mu.Unlock()
	aDir := t.TempDir()
	aPath := filepath.Join(aDir, cmdFile)
	const saveV3 = "save v3 from device A"
	if err := os.WriteFile(aPath, []byte(saveV3), 0o644); err != nil {
		t.Fatal(err)
	}
	aClient := NewClient(f.cs.srv.URL, "tokA")
	_, _, _, err := aClient.UploadFile(context.Background(), aPath, UploadInput{
		ObjectID:       cmdObjID,
		FolderID:       cmdFolder,
		LogicalPath:    cmdPath,
		Name:           cmdFile,
		Size:           int64(len(saveV3)),
		ContentHash:    hashFileHex(saveV3),
		IdempotencyKey: "agent-a-key",
		BaseVersionID:  "ver_B2",
	})
	if err != nil {
		t.Fatal(err)
	}
	if h := f.cs.versionHash(t, "ver_A1"); h != hashFileHex(saveV3) {
		t.Fatalf("A 上传后的版本哈希异常: %s", h)
	}

	// 手机发起：把 B 的存档恢复到 ver_B1（此刻云端 current 是 A 的 ver_A1）。
	cmd := f.cs.createCommand(t, "dev_phone", "dev_B", cmdObjID, "ver_B1")

	scanners := map[string]*Scanner{"er": NewScanner(f.target, 0)}
	f.s.tick(context.Background(), scanners, time.Now())
	ev := waitEvent(t, f)
	if !ev.OK {
		t.Fatalf("恢复应成功，实际 %+v（%s：%s）", ev, ev.Code, ev.Summary)
	}

	// 本地文件哈希 == 目标版本哈希。
	raw, err := os.ReadFile(f.path)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != saveV1 {
		t.Fatalf("本地文件内容 = %q，期望 %q", raw, saveV1)
	}
	if h, _, err := hashFile(f.path); err != nil || h != f.cs.versionHash(t, "ver_B1") {
		t.Fatalf("本地哈希 %s != 目标版本哈希 %s（err=%v）", h, f.cs.versionHash(t, "ver_B1"), err)
	}

	// 撤销链路：previous_version_id 是恢复前的版本（A 的 ver_A1）。
	view := f.cs.commandView(t, cmd.ID)
	if view.Status != "done" || view.Result == nil || view.Result.PreviousVersionID != "ver_A1" {
		t.Fatalf("指令终态 = %+v，期望 done + previous_version_id=ver_A1", view)
	}

	// 恢复后的内容不回弹：再跑一轮同步不产生任何上传（A 的上传算 1 次 complete）。
	f.s.tick(context.Background(), scanners, time.Now())
	if got := f.cs.uploadCompleteCount(); got != 1 {
		t.Fatalf("恢复后同步轮回弹上传：上传 complete 次数 = %d，期望仍为 1（A 的上传）\nagent 日志:\n%s\n文件记录: %+v\n本地内容: %q",
			got, f.buf.String(), f.s.state.Target("er").Files[cmdFile], mustRead(t, f.path))
	}

	// 游标推进到已终态指令并落盘。
	if f.s.state.CommandsSeq != cmd.Seq {
		t.Fatalf("commands_seq = %d，期望 %d", f.s.state.CommandsSeq, cmd.Seq)
	}
	diskRaw, err := os.ReadFile(filepath.Join(f.stDir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	var diskState State
	if err := json.Unmarshal(diskRaw, &diskState); err != nil {
		t.Fatal(err)
	}
	if diskState.CommandsSeq != cmd.Seq {
		t.Fatalf("state.json 落盘的 commands_seq = %d，期望 %d", diskState.CommandsSeq, cmd.Seq)
	}
}

// TestCommandWaitsOfflineThenRunsWithin60Seconds PC「离线」期间指令保持排队，
// 恢复拉取后 60 秒内执行完成（可控时钟断言）。
func TestCommandWaitsOfflineThenRunsWithin60Seconds(t *testing.T) {
	f := newCommandFixture(t)
	cmd := f.cs.createCommand(t, "dev_phone", "dev_B", cmdObjID, "ver_B1")

	// PC 离线：不拉取。指令在服务端保持排队（等待 PC 上线）。
	if view := f.cs.commandView(t, cmd.ID); view.Status != "queued" {
		t.Fatalf("离线期间指令状态 = %s，期望 queued", view.Status)
	}

	// PC 上线：可控时钟从 16:00 起按 1 秒一轮拉取，断言 60 秒内完成。
	start := time.Date(2026, 11, 28, 16, 0, 0, 0, time.UTC)
	now := start
	f.s.now = func() time.Time { return now }
	completed := false
	for !completed && !now.After(start.Add(60*time.Second)) {
		f.s.pollCommands(context.Background())
		select {
		case ev := <-f.s.cmdEvents:
			f.s.handleCommandEvent(ev)
			completed = ev.OK
		default:
		}
		now = now.Add(time.Second)
	}
	if !completed {
		t.Fatalf("恢复拉取后 60 秒内未执行完成（时钟已到 %s）", now)
	}
	raw, _ := os.ReadFile(f.path)
	if string(raw) != saveV1 {
		t.Fatalf("本地文件未恢复: %q", raw)
	}
}

// TestCommandNotExecutedWhilePaused 手动暂停期间不拉不执行、指令保持排队，
// 解除后下一轮自然执行。
func TestCommandNotExecutedWhilePaused(t *testing.T) {
	f := newCommandFixture(t)
	cmd := f.cs.createCommand(t, "dev_phone", "dev_B", cmdObjID, "ver_B1")

	paused := true
	f.s.SetPauseCheck(func() (bool, string) { return paused, "已手动暂停" })
	scanners := map[string]*Scanner{"er": NewScanner(f.target, 0)}
	f.s.tick(context.Background(), scanners, time.Now())

	if got := f.cs.pullCount(); got != 0 {
		t.Fatalf("暂停期间不应拉取指令，实际拉取 %d 次", got)
	}
	if f.cs.acceptCount() != 0 {
		t.Fatalf("暂停期间不应 accept")
	}
	if view := f.cs.commandView(t, cmd.ID); view.Status != "queued" {
		t.Fatalf("暂停期间指令状态 = %s，期望保持 queued", view.Status)
	}

	// 解除暂停：下一轮拉取并执行。
	paused = false
	f.s.tick(context.Background(), scanners, time.Now())
	ev := waitEvent(t, f)
	if !ev.OK {
		t.Fatalf("解除暂停后应执行成功，实际 %+v（%s）", ev, ev.Code)
	}
	raw, _ := os.ReadFile(f.path)
	if string(raw) != saveV1 {
		t.Fatalf("解除暂停后本地未恢复: %q", raw)
	}
}

// openGate 建一个 accept 门，并注册幂等关闭的清理：即便用例中途失败，
// 阻塞中的 accept 也能放行，httptest.Server.Close 不会永久等在途请求。
func openGate(t *testing.T, f *commandFixture) (blocked chan struct{}, release func()) {
	t.Helper()
	gate := make(chan struct{})
	f.cs.mu.Lock()
	f.cs.acceptGate = gate
	f.cs.mu.Unlock()
	var once sync.Once
	return gate, func() { once.Do(func() { close(gate) }) }
}

// TestAcceptIdempotentDuringExecution 执行期间重复拉取不产生第二次 accept、
// 不产生第二次执行（契约 4.5.6 租约内幂等 + 本卡「重复 accept 不产生第二次执行」）。
func TestAcceptIdempotentDuringExecution(t *testing.T) {
	f := newCommandFixture(t)
	f.cs.createCommand(t, "dev_phone", "dev_B", cmdObjID, "ver_B1")

	_, release := openGate(t, f)

	scanners := map[string]*Scanner{"er": NewScanner(f.target, 0)}
	f.s.tick(context.Background(), scanners, time.Now()) // 启动执行，accept 阻塞在门上
	waitFor(t, "第一次 accept 到达", func() bool { return f.cs.acceptAttemptCount() == 1 })

	// 执行期间再跑一轮：cmdExec 占位 → 不再启动执行、不再 accept。
	f.s.tick(context.Background(), scanners, time.Now())
	if got := f.cs.acceptAttemptCount(); got != 1 {
		t.Fatalf("执行期间重复拉取产生了第二次 accept（%d 次）", got)
	}

	release()
	ev := waitEvent(t, f)
	if !ev.OK {
		t.Fatalf("执行应成功，实际 %+v（%s）", ev, ev.Code)
	}
	if f.cs.acceptCount() != 1 || f.cs.commandCompleteCount() != 1 {
		t.Fatalf("accept=%d complete=%d，期望各 1（不重复执行）", f.cs.acceptCount(), f.cs.commandCompleteCount())
	}
	raw, _ := os.ReadFile(f.path)
	if string(raw) != saveV1 {
		t.Fatalf("本地应只恢复一次: %q", raw)
	}
}

// TestRunningCommandLeaseRecovery 上一进程崩溃残留的 running 指令：租约未超时
// 等待（游标不越过），超时后重新 accept 并重新执行（至少一次语义）。
func TestRunningCommandLeaseRecovery(t *testing.T) {
	f := newCommandFixture(t)
	cmd := f.cs.createCommand(t, "dev_phone", "dev_B", cmdObjID, "ver_B1")
	// 模拟崩溃残留：已被 accept 5 分钟（租约 10 分钟内）。
	f.cs.forceAccept(cmd.ID, 5*time.Minute)

	f.s.pollCommands(context.Background())
	if f.cs.commandCompleteCount() != 0 {
		t.Fatalf("租约未超时不应重新执行")
	}
	if f.s.state.CommandsSeq != 0 {
		t.Fatalf("游标不应越过 running 指令，实际 %d", f.s.state.CommandsSeq)
	}
	if view := f.cs.commandView(t, cmd.ID); view.Status != "running" {
		t.Fatalf("指令应保持 running，实际 %s", view.Status)
	}

	// 时钟推过租约：重新 accept 刷新租约并重新执行。
	f.cs.advance(11 * time.Minute)
	f.s.pollCommands(context.Background())
	ev := waitEvent(t, f)
	if !ev.OK {
		t.Fatalf("租约超时后应重新执行成功，实际 %+v（%s）", ev, ev.Code)
	}
	raw, _ := os.ReadFile(f.path)
	if string(raw) != saveV1 {
		t.Fatalf("本地未恢复: %q", raw)
	}
	// 下一轮拉取把终态指令越过。
	f.s.pollCommands(context.Background())
	if f.s.state.CommandsSeq != cmd.Seq {
		t.Fatalf("commands_seq = %d，期望 %d", f.s.state.CommandsSeq, cmd.Seq)
	}
}

// TestTickSkipsTargetSyncWhileRestoring 执行恢复期间跳过该目标的同步轮
// （P1-2.2 ⑤）：本地文件已变但恢复未完成时，两个 tick 都不上传。
func TestTickSkipsTargetSyncWhileRestoring(t *testing.T) {
	f := newCommandFixture(t)
	f.cs.createCommand(t, "dev_phone", "dev_B", cmdObjID, "ver_B1")

	_, release := openGate(t, f)

	scanners := map[string]*Scanner{"er": NewScanner(f.target, 0)}
	f.s.tick(context.Background(), scanners, time.Now()) // 启动执行（accept 阻塞）
	waitFor(t, "执行已启动", func() bool { return f.cs.acceptAttemptCount() == 1 })

	// 恢复执行中本地文件被写入新内容：两个 tick 都应跳过该目标，不上传。
	const saveV3 = "local edit during restore"
	if err := os.WriteFile(f.path, []byte(saveV3), 0o644); err != nil {
		t.Fatal(err)
	}
	f.s.tick(context.Background(), scanners, time.Now())
	f.s.tick(context.Background(), scanners, time.Now())
	if got := f.cs.uploadCreateCount(); got != 0 {
		t.Fatalf("恢复执行期间该目标应停传，实际发起 %d 次上传", got)
	}

	// 恢复完成后本地是 ver_B1 内容：正常同步轮不会回弹上传。
	release()
	if ev := waitEvent(t, f); !ev.OK {
		t.Fatalf("恢复应成功，实际 %+v（%s）", ev, ev.Code)
	}
	for i := 0; i < 3; i++ {
		f.s.tick(context.Background(), scanners, time.Now())
	}
	if got := f.cs.uploadCreateCount(); got != 0 {
		t.Fatalf("恢复后的内容不应回弹上传，实际 %d 次", got)
	}
	raw, _ := os.ReadFile(f.path)
	if string(raw) != saveV1 {
		t.Fatalf("恢复结果应保留: %q", raw)
	}
}

// TestCommandsCursorOnlyCrossesTerminalPrefix 游标只越过连续终态前缀：
// done 之后跟着 queued 时游标停在 queued 之前；queued 终态后一并越过。
func TestCommandsCursorOnlyCrossesTerminalPrefix(t *testing.T) {
	f := newCommandFixture(t)
	cmdA := f.cs.createCommand(t, "dev_phone", "dev_B", cmdObjID, "ver_B1")
	f.s.pollCommands(context.Background())
	if ev := waitEvent(t, f); !ev.OK {
		t.Fatalf("第一条应执行成功: %+v", ev)
	}

	_ = f.cs.createCommand(t, "dev_phone", "dev_B", cmdObjID, "ver_B1")
	cmdC := f.cs.createCommand(t, "dev_phone", "dev_B", cmdObjID, "ver_B1")
	f.cs.cancelCommand(t, cmdC.ID) // 终态，但排在 queued 之后，游标暂不能越过

	f.s.pollCommands(context.Background())
	if f.s.state.CommandsSeq != cmdA.Seq {
		t.Fatalf("游标应停在最后一条终态（%d），实际 %d", cmdA.Seq, f.s.state.CommandsSeq)
	}
	if ev := waitEvent(t, f); !ev.OK {
		t.Fatalf("排队指令应被执行: %+v", ev)
	}

	// 第二轮：全部终态，游标越过到最后一条（含 canceled）。
	f.s.pollCommands(context.Background())
	if f.s.state.CommandsSeq != cmdC.Seq {
		t.Fatalf("游标应越过全部终态（%d），实际 %d", cmdC.Seq, f.s.state.CommandsSeq)
	}
	if got := f.cs.acceptCount(); got != 2 {
		t.Fatalf("被取消的指令不应被 accept，实际 accept %d 次（期望 2：cmdA+cmdB）", got)
	}
	raw, _ := os.ReadFile(f.path)
	if string(raw) != saveV1 {
		t.Fatalf("本地内容 = %q，期望恢复结果 %q", raw, saveV1)
	}
}

func mustRead(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// ---------------------------------------------------------------------------
// commands 子命令的人话化列表（提交 5，风格对齐 P0-3.3 history）
// ---------------------------------------------------------------------------

func TestCommandStatusLabel(t *testing.T) {
	tests := []struct {
		status string
		want   string
	}{
		{commandStatusQueued, "等待 PC 上线"},
		{commandStatusRunning, "PC 执行中"},
		{commandStatusDone, "已完成"},
		{commandStatusFailed, "失败"},
		{commandStatusCanceled, "已取消"},
		{commandStatusExpired, "已过期"},
		{"weird", "未知状态"},
	}
	for _, tt := range tests {
		if got := CommandStatusLabel(tt.status); got != tt.want {
			t.Errorf("CommandStatusLabel(%q) = %q，期望 %q", tt.status, got, tt.want)
		}
	}
}

func TestCommandFailureLabel(t *testing.T) {
	tests := []struct {
		code string
		want string
	}{
		{commandFailGameRunning, "PC 正在运行游戏"},
		{commandFailFileLocked, "本地文件被占用"},
		{commandFailDiskFull, "磁盘空间不足"},
		{commandFailDownloadFailed, "云端下载失败"},
		{commandFailVersionPruned, "版本已超出保留范围"},
		{commandFailUnknown, "恢复失败"},
		{"some_future_code", "恢复失败"}, // 未知码不亮内部枚举
		{"target_revoked", "本机已被移除配对"},
		{"source_revoked", "发起设备已被移除配对"},
	}
	for _, tt := range tests {
		if got := CommandFailureLabel(tt.code); got != tt.want {
			t.Errorf("CommandFailureLabel(%q) = %q，期望 %q", tt.code, got, tt.want)
		}
	}
}

func cmdSample(status string, mutate func(*DeviceCommand)) DeviceCommand {
	cmd := DeviceCommand{
		Seq:            7,
		ID:             "cmd_0123456789abcdef01234567",
		SourceDeviceID: "dev_phone1234567890abcdef",
		TargetDeviceID: "dev_B1234567890abcdef",
		Type:           "restore_request",
		Status:         status,
		Payload:        CommandPayload{ObjectID: "obj_0123456789abcdef", VersionID: "ver_0123456789abcdef"},
		CreatedAt:      "2026-11-28T15:04:05Z",
		ExpiresAt:      "2026-11-29T15:04:05Z",
	}
	if mutate != nil {
		mutate(&cmd)
	}
	return cmd
}

func TestFormatCommandsEmpty(t *testing.T) {
	got := FormatCommands(nil, time.Date(2026, 11, 28, 16, 0, 0, 0, time.UTC))
	if got != "没有恢复指令记录\n" {
		t.Fatalf("空列表输出 = %q", got)
	}
}

func TestFormatCommandsNewestFirstAndResult(t *testing.T) {
	now := time.Date(2026, 11, 28, 16, 0, 0, 0, time.UTC)
	cmds := []DeviceCommand{
		cmdSample(commandStatusQueued, nil),
		cmdSample(commandStatusDone, func(c *DeviceCommand) {
			c.Result = &CommandResult{PreviousVersionID: "ver_prev0123456789abcdef"}
		}),
		cmdSample(commandStatusFailed, func(c *DeviceCommand) {
			c.ErrorCode = commandFailGameRunning
		}),
	}
	out := FormatCommands(cmds, now)
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	// 最新在前：第一行数据（跳过标题、空行、表头）是 seq 最大的 failed 那条。
	if !strings.Contains(lines[3], "失败") {
		t.Fatalf("第一行数据应是最新指令（failed），实际 %q", lines[3])
	}
	if !strings.Contains(out, "PC 正在运行游戏") {
		t.Fatalf("失败原因应人话化: %q", out)
	}
	if !strings.Contains(out, "已恢复") || !strings.Contains(out, "ver_prev") {
		t.Fatalf("done 的结果列应带可撤销提示: %q", out)
	}
	if !strings.Contains(out, "等待 PC 上线") {
		t.Fatalf("排队指令应显示「等待 PC 上线」: %q", out)
	}
}

func TestFormatCommandsFits80Columns(t *testing.T) {
	now := time.Date(2026, 11, 28, 16, 0, 0, 0, time.UTC)
	cmds := []DeviceCommand{
		cmdSample(commandStatusQueued, nil),
		cmdSample(commandStatusDone, func(c *DeviceCommand) {
			c.Result = &CommandResult{PreviousVersionID: "ver_0123456789abcdef012345"}
			c.CreatedAt = "2026-11-01T08:00:00Z"
		}),
		cmdSample(commandStatusFailed, func(c *DeviceCommand) {
			c.ErrorCode = commandFailUnknown
		}),
		cmdSample(commandStatusCanceled, func(c *DeviceCommand) {
			c.ErrorCode = "source_revoked"
		}),
		cmdSample(commandStatusExpired, nil),
		cmdSample(commandStatusRunning, nil),
		cmdSample("weird_status", func(c *DeviceCommand) {
			c.ErrorCode = "weird_code"
		}),
	}
	for _, line := range strings.Split(FormatCommands(cmds, now), "\n") {
		if line == "" {
			continue
		}
		if w := displayWidth(line); w > 80 {
			t.Fatalf("输出超 80 列（%d）：%q", w, line)
		}
	}
}

// TestCommandResolvesObjectViaServerForFreshDevice 新机被指恢复：本机 state 没有
// 该对象的任何记录（换机续玩场景），执行器经服务端元数据反查定位目标并完成恢复
// （验收发现②a，2026-11-29 实机联调暴露：原实现只查本地记录、直接失败）。
func TestCommandResolvesObjectViaServerForFreshDevice(t *testing.T) {
	f := newCommandFixture(t)
	rec := f.s.state.Target("er")
	rec.Files = map[string]FileRecord{}
	f.s.state.PutTarget("er", *rec)

	cmd := f.cs.createCommand(t, "dev_phone", "dev_B", cmdObjID, "ver_B1")
	scanners := map[string]*Scanner{"er": NewScanner(f.target, 0)}
	f.s.tick(context.Background(), scanners, time.Now())
	ev := waitEvent(t, f)
	if !ev.OK {
		t.Fatalf("新机应经服务端反查完成恢复，实际 %+v（%s：%s）\nagent 日志:\n%s", ev, ev.Code, ev.Summary, f.buf.String())
	}
	raw, err := os.ReadFile(f.path)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != saveV1 {
		t.Fatalf("本地文件内容 = %q，期望恢复到 %q", raw, saveV1)
	}
	view := f.cs.commandView(t, cmd.ID)
	if view.Status != "done" || view.Result == nil || view.Result.PreviousVersionID != "ver_B2" {
		t.Fatalf("指令终态 = %+v，期望 done + previous_version_id=ver_B2", view)
	}
}

// TestCommandUnknownObjectFailsViaAcceptThenFail 对象不属于本机任何已配置目标时，
// 先 accept 再 fail：契约没有 queued → failed 迁移，未 accept 直发 fail 会被 409
// command_not_actionable 拒绝、指令永久卡 queued 并每个轮询周期重复回执
// （验收发现②b，2026-11-29 实机联调暴露）。
func TestCommandUnknownObjectFailsViaAcceptThenFail(t *testing.T) {
	f := newCommandFixture(t)
	cmd := f.cs.createCommand(t, "dev_phone", "dev_B", "obj_unknown0000000000", "ver_B1")
	scanners := map[string]*Scanner{"er": NewScanner(f.target, 0)}
	f.s.tick(context.Background(), scanners, time.Now())
	ev := waitEvent(t, f)
	if ev.OK {
		t.Fatalf("未知对象不应执行成功: %+v", ev)
	}
	view := f.cs.commandView(t, cmd.ID)
	if view.Status != "failed" {
		t.Fatalf("指令终态 = %s，期望 failed（不能卡 queued）\nagent 日志:\n%s", view.Status, f.buf.String())
	}
	if view.ErrorCode != "unknown" {
		t.Fatalf("error_code = %s，期望 unknown", view.ErrorCode)
	}
	// 终态后下一轮游标越过，不再产生任何事件。
	go func() {
		f.s.tick(context.Background(), scanners, time.Now())
	}()
	select {
	case ev := <-f.s.cmdEvents:
		t.Fatalf("终态指令被再次处理: %+v", ev)
	case <-time.After(300 * time.Millisecond):
	}
}
