package manager

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/platform"
	"net/url"
	"strings"
	"time"
)

type AISettingsView struct {
	Settings    config.AISettings `json:"settings"`
	SecretState string            `json:"secret_state"`
	RunnerReady bool              `json:"runner_ready"`
}
type AISetupRequest struct {
	Revision     uint64            `json:"revision"`
	Settings     config.AISettings `json:"settings"`
	Secret       *string           `json:"secret"`
	SessionOnly  bool              `json:"session_only"`
	DeleteSecret bool              `json:"delete_secret"`
}

func publicAISettings(s config.AISettings) AISettingsView {
	state := "missing"
	if strings.HasPrefix(s.SecretRef, "session:") {
		state = "session"
	} else if s.SecretRef != "" {
		state = "persistent"
	}
	s.SecretRef = ""
	return AISettingsView{Settings: s, SecretState: state}
}
func (m *Manager) AISettings(ctx context.Context) (AISettingsView, error) {
	s, err := config.LoadAISettings(config.AISettingsPath(m.options.ConfigFile))
	if err != nil {
		return AISettingsView{}, err
	}
	view := publicAISettings(s)
	check, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	view.RunnerReady = m.callAI(check, "/status", nil, nil) == nil
	return view, nil
}
func (m *Manager) SaveAISettings(ctx context.Context, in AISetupRequest) (view AISettingsView, err error) {
	defer func() {
		if err != nil {
			err = aiSettingsError(err)
		}
	}()
	path := config.AISettingsPath(m.options.ConfigFile)
	old, err := config.LoadAISettings(path)
	if err != nil {
		return view, err
	}
	if old.Revision != in.Revision {
		return view, config.ErrAISettingsChanged
	}
	s := in.Settings
	s.SecretRef = old.SecretRef
	if s.Endpoint != "" {
		s.Endpoint, err = config.NormalizeAIEndpoint(s.Endpoint)
		if err != nil {
			return view, err
		}
	}
	c, err := m.LoadConfig(ctx)
	if err != nil {
		return view, err
	}
	for _, id := range s.AllowedMounts {
		known := false
		for _, mount := range c.Mounts {
			known = known || mount.ID == id
		}
		if !known {
			return view, ErrConfig
		}
	}
	if (s.Mode == "auto" || s.Mode == "diagnose") && len(s.AllowedMounts) == 0 {
		return view, &Error{Code: "invalid_request", Message: "启用 AI 前请先添加并选择允许处理的挂载；也可先关闭 AI 保存接口设置。"}
	}
	if err = config.ValidateAISettings(s); err != nil {
		return view, err
	}
	if in.DeleteSecret {
		s.SecretRef = ""
	}
	created := ""
	if in.Secret != nil && *in.Secret != "" {
		key := []byte(*in.Secret)
		defer clear(key)
		if in.SessionOnly {
			if err = m.EnsureAIRunner(ctx); err != nil {
				return view, err
			}
			var out struct {
				Ref string `json:"ref"`
			}
			err = m.callAI(ctx, "/secret", struct {
				Value   []byte `json:"value"`
				Session bool   `json:"session"`
			}{key, true}, &out)
			if err != nil {
				return view, err
			}
			created = out.Ref
		} else {
			u, er := url.Parse(s.Endpoint)
			if er != nil || u.Host == "" {
				return view, ErrConfig
			}
			created = "ai/" + hashConfig(m.options.ConfigFile) + "/" + hashConfig(u.Scheme + "://" + u.Host)[:16] + "/" + uuid.NewString()
			if err = platform.SaveAISecret(ctx, created, key); err != nil {
				return view, err
			}
		}
		s.SecretRef = created
	}
	saved, err := config.SaveAISettings(ctx, path, in.Revision, s)
	if err != nil {
		if created != "" {
			_ = m.deleteAISecret(ctx, created)
		}
		return view, err
	}
	if old.SecretRef != "" && saved.SecretRef != old.SecretRef {
		_ = m.deleteAISecret(ctx, old.SecretRef)
	}
	view = publicAISettings(saved)
	if saved.Mode != "off" {
		if err = m.EnsureAIRunner(ctx); err == nil {
			view.RunnerReady = true
		} else {
			return view, err
		}
	}
	return view, nil
}
func (m *Manager) deleteAISecret(ctx context.Context, ref string) error {
	if strings.HasPrefix(ref, "session:") {
		return m.callAI(ctx, "/secret-delete", struct {
			Ref string `json:"ref"`
		}{ref}, nil)
	}
	return platform.DeleteAISecret(ctx, ref)
}

// AIControl exposes only product operations; arbitrary IPC routes are rejected.
func (m *Manager) AIControl(ctx context.Context, route string, raw json.RawMessage) (any, error) {
	switch route {
	case "tasks", "rules", "status":
		var out any
		err := m.callAI(ctx, "/"+route, nil, &out)
		if err != nil {
			if route == "tasks" || route == "rules" {
				return []any{}, nil
			}
			return map[string]bool{"ready": false}, nil
		}
		return out, nil
	case "probe", "cancel", "undo", "quarantine", "task":
		if err := m.EnsureAIRunner(ctx); err != nil {
			return nil, err
		}
		var out any
		err := m.callAI(ctx, "/"+route, raw, &out)
		return out, err
	default:
		return nil, ErrConfig
	}
}

func aiSettingsError(err error) *Error {
	if errors.Is(err, config.ErrAISettingsChanged) {
		return &Error{Code: "version_changed", Message: "AI 设置已变化，请重新读取后保存。"}
	}
	if errors.Is(err, config.ErrAISettingsInvalid) {
		return &Error{Code: "invalid_request", Message: "请检查 Responses 地址、模型和自动处理范围。"}
	}
	if errors.Is(err, platform.ErrAISecretUnavailable) {
		return &Error{Code: "credential_unavailable", Message: "系统安全存储暂不可用，可选择仅本次运行保存密钥。"}
	}
	return aiErrorInfo(err)
}
