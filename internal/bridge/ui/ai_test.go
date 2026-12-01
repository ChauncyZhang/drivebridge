package ui

import (
	"context"
	"encoding/json"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/manager"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
)

type aiBackend struct {
	*fakeBackend
	saves int
	err   error
}

func (b *aiBackend) AISettings(context.Context) (manager.AISettingsView, error) {
	return manager.AISettingsView{Settings: config.DefaultAISettings()}, nil
}
func (b *aiBackend) SaveAISettings(context.Context, manager.AISetupRequest) (manager.AISettingsView, error) {
	b.saves++
	if b.err != nil {
		return manager.AISettingsView{}, b.err
	}
	return b.AISettings(context.Background())
}

func TestAISettingsErrorsKeepTheirOwnMeaning(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	b := &aiBackend{fakeBackend: &fakeBackend{}}
	h, err := Start(ctx, Options{Backend: b, RuntimeDir: filepath.Join(root, "ui"), ConfigKey: "ai-errors"})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close(ctx)
	c, csrf := bootstrap(t, h)
	for _, tc := range []struct {
		code, message string
		status        int
	}{
		{"invalid_request", "请先添加并选择允许处理的挂载。", 400},
		{"version_changed", "AI 设置已变化，请重新读取后保存。", 409},
		{"credential_unavailable", "系统安全存储暂不可用，可选择仅本次运行保存密钥。", 503},
	} {
		b.err = &manager.Error{Code: tc.code, Message: tc.message}
		res := request(t, c, h, "PUT", "/api/ai/settings", map[string]any{}, csrf, h.URL())
		var got manager.Error
		err := json.NewDecoder(res.Body).Decode(&got)
		res.Body.Close()
		if err != nil || res.StatusCode != tc.status || got.Code != tc.code || got.Message != tc.message {
			t.Fatalf("AI error became conflict/cloud error: status=%d response=%+v err=%v", res.StatusCode, got, err)
		}
	}
}
func (b *aiBackend) AIControl(context.Context, string, json.RawMessage) (any, error) {
	return map[string]string{"state": "queued"}, nil
}
func TestAIAutonomousUIHasNoApprovalDependency(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	b := &aiBackend{fakeBackend: &fakeBackend{}}
	h, err := Start(ctx, Options{Backend: b, RuntimeDir: filepath.Join(root, "ui"), ConfigKey: "ai"})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close(ctx)
	c, csrf := bootstrap(t, h)
	res := request(t, c, h, "GET", "/api/ai/settings", nil, "", "")
	raw, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || strings.Contains(string(raw), "sk-") {
		t.Fatal(res.StatusCode, string(raw))
	}
	for _, route := range []string{"/api/ai/settings", "/api/ai/probe", "/api/ai/cancel", "/api/ai/undo", "/api/ai/quarantine"} {
		method := "POST"
		if strings.HasSuffix(route, "settings") {
			method = "PUT"
		}
		res = request(t, c, h, method, route, map[string]string{}, "", h.URL())
		res.Body.Close()
		if res.StatusCode != http.StatusForbidden {
			t.Fatal(route, res.StatusCode)
		}
	}
	res = request(t, c, h, "POST", "/api/ai/probe", map[string]string{}, csrf, h.URL())
	res.Body.Close()
	if res.StatusCode != 202 {
		t.Fatal(res.StatusCode)
	}
	if b.saves != 0 {
		t.Fatal("probe required settings approval")
	}
}

func TestAIBudgetUsageIsReadOnlyUIRoute(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	b := &aiBackend{fakeBackend: &fakeBackend{}}
	h, err := Start(ctx, Options{Backend: b, RuntimeDir: filepath.Join(root, "ui"), ConfigKey: "ai-budget-usage"})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close(ctx)
	client, csrf := bootstrap(t, h)
	for _, route := range []string{"/api/ai/budget-usage", "/api/ai/overview"} {
		res := request(t, client, h, "GET", route, nil, "", "")
		res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status: %d", route, res.StatusCode)
		}
		res = request(t, client, h, "POST", route, map[string]string{}, csrf, h.URL())
		res.Body.Close()
		if res.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("POST %s status: %d", route, res.StatusCode)
		}
	}
}
