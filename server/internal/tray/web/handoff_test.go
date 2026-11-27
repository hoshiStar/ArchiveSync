package web

// P0-4.2 接力处置页的测试：卡片列表、三个按钮的处置分发、忽略入口。
// 页面入口复用设置页的一次性 token + 会话 cookie 机制。

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"strings"
	"sync/atomic"
	"testing"

	"archivesync/server/internal/agent"
	"archivesync/server/internal/tray"
)

// handoffTestServer 起一个带接力处置钩子的本地服务，并用 HandoffURL 的
// 一次性 token 兑换会话，返回带 cookie 的客户端与三个调用计数器。
func handoffTestServer(t *testing.T) (*Server, string, *http.Client, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	var chooses, ignores atomic.Int32
	srv := New(Options{
		Platform: "darwin",
		HandoffCards: func() []tray.HandoffCardView {
			return []tray.HandoffCardView{{
				HandoffCard: tray.BuildHandoffCard(agent.ConflictInfo{
					TargetID:        "er",
					Rel:             "ER0000.sl2",
					RemoteDevice:    "PC-B",
					RemoteCreatedAt: "2026-11-27T20:14:00+08:00",
					RemoteSize:      44140545,
				}),
			}}
		},
		HandoffChoose: func(ctx context.Context, targetID, rel, keep string) error {
			chooses.Add(1)
			valid := keep == agent.KeepRemote || keep == agent.KeepLocal || keep == agent.KeepBoth
			if targetID != "er" || rel != "ER0000.sl2" || !valid {
				return errors.New("参数不对")
			}
			return nil
		},
		HandoffIgnore: func(targetID, rel string) {
			ignores.Add(1)
		},
	})
	if err := srv.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar}
	resp, err := client.Get(srv.HandoffURL())
	if err != nil {
		t.Fatalf("接力页入口兑换失败: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("接力页入口应 200，got %d: %s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), "接力") {
		t.Fatalf("接力页内容缺少术语文案: %s", body)
	}
	return srv, srv.baseURLForTest(), client, &chooses, &ignores
}

func handoffGetJSON(t *testing.T, client *http.Client, url string) map[string]any {
	t.Helper()
	resp, err := client.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("响应不是 JSON: %s", data)
	}
	return out
}

func TestHandoffPage_ListsCards(t *testing.T) {
	_, base, client, _, _ := handoffTestServer(t)
	out := handoffGetJSON(t, client, base+"/api/handoff")
	cards, ok := out["cards"].([]any)
	if !ok || len(cards) != 1 {
		t.Fatalf("cards = %v", out["cards"])
	}
	card := cards[0].(map[string]any)
	if card["target_id"] != "er" || card["rel"] != "ER0000.sl2" {
		t.Fatalf("card = %v", card)
	}
	msg, _ := card["message"].(string)
	if msg == "" || strings.Contains(msg, "handoff") || strings.Contains(msg, "ver_") {
		t.Fatalf("卡片文案不符术语表口径: %q", msg)
	}
	btns, ok := out["buttons"].([]any)
	if !ok || len(btns) != 3 {
		t.Fatalf("buttons = %v", out["buttons"])
	}
	keeps := map[string]bool{}
	for _, b := range btns {
		m := b.(map[string]any)
		keeps[m["keep"].(string)] = true
	}
	if !keeps[agent.KeepLocal] || !keeps[agent.KeepRemote] || !keeps[agent.KeepBoth] {
		t.Fatalf("三个按钮的 keep 不全: %v", keeps)
	}
}

func TestHandoffPage_ChooseAndIgnore(t *testing.T) {
	_, base, client, chooses, ignores := handoffTestServer(t)

	// 三个 keep 都能分发到 resolve。
	for _, keep := range []string{agent.KeepRemote, agent.KeepLocal, agent.KeepBoth} {
		code, out := postJSON(t, client, base+"/api/handoff/choose", map[string]any{
			"target_id": "er", "rel": "ER0000.sl2", "keep": keep,
		})
		if code != http.StatusOK || out["ok"] != true {
			t.Fatalf("choose(%s) = %d %v", keep, code, out)
		}
	}
	if n := chooses.Load(); n != 3 {
		t.Fatalf("choose 分发次数 = %d, want 3", n)
	}

	// 忽略入口。
	code, out := postJSON(t, client, base+"/api/handoff/ignore", map[string]any{
		"target_id": "er", "rel": "ER0000.sl2",
	})
	if code != http.StatusOK || out["ok"] != true {
		t.Fatalf("ignore = %d %v", code, out)
	}
	if n := ignores.Load(); n != 1 {
		t.Fatalf("ignore 分发次数 = %d, want 1", n)
	}

	// 非法 keep 拒绝分发且不 5xx。
	code, out = postJSON(t, client, base+"/api/handoff/choose", map[string]any{
		"target_id": "er", "rel": "ER0000.sl2", "keep": "overwrite",
	})
	if code != http.StatusOK || out["ok"] != false {
		t.Fatalf("非法 keep 应返回 ok=false: %d %v", code, out)
	}
	if n := chooses.Load(); n != 3 {
		t.Fatalf("非法 keep 不应分发，choose 次数 = %d", n)
	}
}

func TestHandoffPage_ChooseFailureSurfaces(t *testing.T) {
	// 处置失败时把错误原文带回页面（页面据此展示，卡片保留）。
	var fails atomic.Int32
	srv := New(Options{
		Platform:     "darwin",
		HandoffCards: func() []tray.HandoffCardView { return nil },
		HandoffChoose: func(context.Context, string, string, string) error {
			fails.Add(1)
			return errors.New("下载云端版本失败（本地文件未动）")
		},
	})
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	resp, err := client.Get(srv.HandoffURL())
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	code, out := postJSON(t, client, srv.baseURLForTest()+"/api/handoff/choose", map[string]any{
		"target_id": "er", "rel": "a.save", "keep": agent.KeepRemote,
	})
	if code != http.StatusOK || out["ok"] != false {
		t.Fatalf("失败应返回 ok=false: %d %v", code, out)
	}
	if msg, _ := out["message"].(string); !strings.Contains(msg, "下载云端版本失败") {
		t.Fatalf("错误原文应带回页面: %v", out)
	}
}

func TestHandoffPage_RequiresSession(t *testing.T) {
	srv := New(Options{Platform: "darwin"})
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	resp, err := http.Get(srv.baseURLForTest() + "/api/handoff")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("未登录访问应 403, got %d", resp.StatusCode)
	}
}

func TestHandoffURL_IsOneShot(t *testing.T) {
	srv := New(Options{Platform: "darwin"})
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	if srv.HandoffURL() == srv.HandoffURL() {
		t.Fatal("两次 HandoffURL 应生成不同的一次性 token")
	}
}
