package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeServer 是最小服务端桩：计数收到 PUT /api/v1/folders 的次数，
// failFirst 次 500，其余返回合法 folder JSON。
type fakeServer struct {
	failFirst int64
	hits      atomic.Int64
	srv       *httptest.Server
}

func newFakeServer(t *testing.T, failFirst int64) *fakeServer {
	t.Helper()
	fs := &fakeServer{failFirst: failFirst}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/folders/", func(w http.ResponseWriter, r *http.Request) {
		n := fs.hits.Add(1)
		if n <= fs.failFirst {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "boom", "message": "boom"})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"folder": map[string]string{
				"id":           "f-1",
				"logical_path": "/GameSaves/Demo",
				"name":         "Demo",
				"sync_mode":    "sync",
			},
		})
	})
	fs.srv = httptest.NewServer(mux)
	t.Cleanup(fs.srv.Close)
	return fs
}

func newTestConfig(t *testing.T, baseURL string) (*Config, string) {
	t.Helper()
	dir := t.TempDir()
	local := filepath.Join(dir, "saves")
	if err := os.MkdirAll(local, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := &Config{}
	cfg.Server.BaseURL = baseURL
	cfg.Server.Token = "t"
	cfg.StateDir = filepath.Join(dir, "state")
	cfg.Targets = []Target{{
		ID:                "demo",
		LocalPath:         local,
		RemoteFolderID:    "f-1",
		RemoteLogicalPath: "/GameSaves/Demo",
		Mode:              ModeMirrorDir,
	}}
	return cfg, cfg.StateDir
}

func TestSyncerStatus_PauseCheckSkipsRound(t *testing.T) {
	tests := []struct {
		name       string
		pauseFn    func() (bool, string)
		wantPaused bool
		wantReason string
		wantHits   int64
	}{
		{
			name:       "没有暂停钩子时正常跑一轮",
			pauseFn:    nil,
			wantPaused: false,
			wantHits:   1,
		},
		{
			name: "暂停钩子生效时不发起任何请求",
			pauseFn: func() (bool, string) {
				return true, "已暂停至明天"
			},
			wantPaused: true,
			wantReason: "已暂停至明天",
			wantHits:   0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fs := newFakeServer(t, 0)
			cfg, _ := newTestConfig(t, fs.srv.URL)
			state2, err := LoadState(cfg.StateDir)
			if err != nil {
				t.Fatal(err)
			}
			s := NewSyncer(cfg, NewClient(fs.srv.URL, "t"), state2, nil)
			s.SetPauseCheck(tt.pauseFn)
			s.tick(context.Background(), map[string]*Scanner{"demo": NewScanner(cfg.Targets[0], 0)}, time.Now())

			st := s.Status()
			if st.Paused != tt.wantPaused {
				t.Fatalf("Paused = %v, want %v", st.Paused, tt.wantPaused)
			}
			if tt.wantReason != "" && st.PauseReason != tt.wantReason {
				t.Fatalf("PauseReason = %q, want %q", st.PauseReason, tt.wantReason)
			}
			if got := fs.hits.Load(); got != tt.wantHits {
				t.Fatalf("服务端请求数 = %d, want %d", got, tt.wantHits)
			}
		})
	}
}

func TestSyncerStatus_ErrorThenSuccess(t *testing.T) {
	fs := newFakeServer(t, 1) // 第一次 PUT 目录失败
	cfg, _ := newTestConfig(t, fs.srv.URL)
	s := NewSyncer(cfg, NewClient(fs.srv.URL, "t"), mustLoadState(t, cfg.StateDir), nil)

	scanners := map[string]*Scanner{"demo": NewScanner(cfg.Targets[0], 0)}
	s.tick(context.Background(), scanners, time.Now())
	st := s.Status()
	if st.LastError == "" {
		t.Fatal("第一轮失败后 LastError 不应为空")
	}
	if !st.LastSuccessAt.IsZero() {
		t.Fatalf("从未成功时 LastSuccessAt 应为零值，得到 %v", st.LastSuccessAt)
	}
	if st.CurrentTarget != "" {
		t.Fatalf("轮次结束后 CurrentTarget 应清空，得到 %q", st.CurrentTarget)
	}

	s.tick(context.Background(), scanners, time.Now())
	st = s.Status()
	if st.LastError != "" {
		t.Fatalf("成功一轮后 LastError 应清空，得到 %q", st.LastError)
	}
	if st.LastSuccessAt.IsZero() {
		t.Fatal("成功一轮后 LastSuccessAt 不应为零值")
	}
}

func TestSyncerStatus_ListenerSawCurrentTarget(t *testing.T) {
	fs := newFakeServer(t, 0)
	cfg, _ := newTestConfig(t, fs.srv.URL)
	s := NewSyncer(cfg, NewClient(fs.srv.URL, "t"), mustLoadState(t, cfg.StateDir), nil)

	var mu sync.Mutex
	var sawTarget bool
	s.SetStatusListener(func(st Status) {
		mu.Lock()
		defer mu.Unlock()
		if st.CurrentTarget == "demo" {
			sawTarget = true
		}
	})
	s.tick(context.Background(), map[string]*Scanner{"demo": NewScanner(cfg.Targets[0], 0)}, time.Now())
	mu.Lock()
	defer mu.Unlock()
	if !sawTarget {
		t.Fatal("状态回调序列里没有看到 CurrentTarget=demo")
	}
}

func TestSyncerWakeNow_TriggersRoundBeforePollInterval(t *testing.T) {
	fs := newFakeServer(t, 1) // 启动轮失败，之后成功
	cfg, _ := newTestConfig(t, fs.srv.URL)
	cfg.Defaults.PollSeconds = 3600 // 常规轮询在一个小时内不会再跑
	s := NewSyncer(cfg, NewClient(fs.srv.URL, "t"), mustLoadState(t, cfg.StateDir), nil)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if fs.hits.Load() >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	s.WakeNow() // 立即备份：不等轮询间隔

	ok := false
	for time.Now().Before(deadline) {
		if st := s.Status(); !st.LastSuccessAt.IsZero() {
			ok = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Run 未在取消后退出")
	}
	if !ok {
		t.Fatalf("WakeNow 没有触发新的一轮：hits=%d status=%+v", fs.hits.Load(), s.Status())
	}
}

func mustLoadState(t *testing.T, dir string) *State {
	t.Helper()
	s, err := LoadState(dir)
	if err != nil {
		t.Fatal(err)
	}
	return s
}
