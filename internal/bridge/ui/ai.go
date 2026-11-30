package ui

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/rclone/rclone/internal/bridge/manager"
	"net/http"
	"strings"
)

// AI operations have no merge draft. Preserve the manager's safe, typed AI
// errors instead of translating them through the conflict editor's fallback.
func aiAPIError(w http.ResponseWriter, err error) {
	var info *manager.Error
	if !errors.As(err, &info) {
		info = manager.ErrorInfo(err)
	}
	status := http.StatusServiceUnavailable
	switch info.Code {
	case "invalid_request", "config":
		status = http.StatusBadRequest
	case "version_changed", "identity_changed":
		status = http.StatusConflict
	case "ai_not_found", "not_found":
		status = http.StatusNotFound
	case "ai_budget", "rate_limited":
		status = http.StatusTooManyRequests
	}
	message := info.Message
	if message == "" || message == info.Code {
		message = "AI 操作未完成，请检查设置或稍后重试。"
	}
	respond(w, status, map[string]any{"code": info.Code, "message": message, "retryable": info.Retryable})
}

type AIBackend interface {
	AISettings(context.Context) (manager.AISettingsView, error)
	SaveAISettings(context.Context, manager.AISetupRequest) (manager.AISettingsView, error)
	AIControl(context.Context, string, json.RawMessage) (any, error)
}

func (b *ManagerBackend) AISettings(ctx context.Context) (manager.AISettingsView, error) {
	return b.manager.AISettings(ctx)
}
func (b *ManagerBackend) SaveAISettings(ctx context.Context, in manager.AISetupRequest) (manager.AISettingsView, error) {
	return b.manager.SaveAISettings(ctx, in)
}
func (b *ManagerBackend) AIControl(ctx context.Context, route string, raw json.RawMessage) (any, error) {
	return b.manager.AIControl(ctx, route, raw)
}
func (h *Host) aiRoutes(w http.ResponseWriter, r *http.Request) {
	backend, ok := h.backend.(AIBackend)
	if !ok {
		respondError(w, 503, "unavailable")
		return
	}
	route := strings.TrimPrefix(r.URL.Path, "/api/ai/")
	if route == "settings" {
		var view manager.AISettingsView
		var err error
		switch r.Method {
		case "GET":
			view, err = backend.AISettings(r.Context())
		case "PUT":
			var in manager.AISetupRequest
			if decode(w, r, &in) != nil {
				respondError(w, 400, "invalid_request")
				return
			}
			view, err = backend.SaveAISettings(r.Context(), in)
			if in.Secret != nil {
				*in.Secret = ""
			}
		default:
			method(w, "GET, PUT")
			return
		}
		if err != nil {
			aiAPIError(w, err)
			return
		}
		respond(w, 200, view)
		return
	}
	read := route == "tasks" || route == "rules" || route == "status" || route == "overview" || route == "budget-usage"
	if read && r.Method != "GET" {
		method(w, "GET")
		return
	}
	if !read && r.Method != "POST" {
		method(w, "POST")
		return
	}
	var raw json.RawMessage
	if !read {
		if decode(w, r, &raw) != nil {
			respondError(w, 400, "invalid_request")
			return
		}
	}
	out, err := backend.AIControl(r.Context(), route, raw)
	if err != nil {
		aiAPIError(w, err)
		return
	}
	status := 200
	if route == "probe" {
		status = 202
	}
	respond(w, status, out)
}
