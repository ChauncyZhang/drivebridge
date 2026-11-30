package manager

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
)

type AISettingsView struct {
	Settings       config.AISettings `json:"settings"`
	SecretState    string            `json:"secret_state"`
	RunnerReady    bool              `json:"runner_ready"`
	AutomaticMount model.MountID     `json:"automatic_mount,omitempty"`
}
type AISetupRequest struct {
	Revision       uint64            `json:"revision"`
	Settings       config.AISettings `json:"settings"`
	Secret         *string           `json:"secret"`
	SessionOnly    bool              `json:"session_only"`
	DeleteSecret   bool              `json:"delete_secret"`
	MigrateToLocal bool              `json:"migrate_to_local"`
}

func publicAISettings(s config.AISettings) AISettingsView {
	state := "missing"
	if strings.HasPrefix(s.SecretRef, "session:") {
		state = "session"
	} else if strings.HasPrefix(s.SecretRef, "local:") {
		state = "local_file"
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
	core, err := m.LoadConfig(ctx)
	if err != nil {
		return AISettingsView{}, err
	}
	s, account := effectiveAISettings(s, core)
	view := publicAISettings(s)
	view.AutomaticMount = account
	check, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	view.RunnerReady = m.callAI(check, "/status", nil, nil) == nil
	return view, nil
}

func uniqueAIAccountMount(c config.Config) model.MountID {
	accountRemotes := make(map[model.RemoteID]bool)
	for _, remote := range c.Remotes {
		if remote.AccountRoot && !remote.MountRemoved {
			accountRemotes[remote.ID] = true
		}
	}
	var account model.MountID
	for _, mount := range c.Mounts {
		if mount.Archived || !accountRemotes[mount.RemoteID] {
			continue
		}
		if account != "" {
			return ""
		}
		account = mount.ID
	}
	return account
}

// Existing folder settings can follow the sole account drive for the same
// profile. A stored mount on a different or unknown profile keeps its scope.
func effectiveAISettings(s config.AISettings, c config.Config) (config.AISettings, model.MountID) {
	account := uniqueAIAccountMount(c)
	if account == "" || s.Mode == "off" {
		return s, account
	}
	profiles := make(map[model.RemoteID]model.ProfileID, len(c.Remotes))
	for _, remote := range c.Remotes {
		profiles[remote.ID] = remote.ProfileID
	}
	mountProfiles := make(map[model.MountID]model.ProfileID, len(c.Mounts))
	for _, mount := range c.Mounts {
		mountProfiles[mount.ID] = profiles[mount.RemoteID]
	}
	for _, id := range s.AllowedMounts {
		if mountProfiles[id] == "" || mountProfiles[id] != mountProfiles[account] {
			return s, ""
		}
	}
	s.AllowedMounts = []model.MountID{account}
	return s, account
}

func (m *Manager) loadAISettings(ctx context.Context) (config.AISettings, error) {
	s, err := config.LoadAISettings(config.AISettingsPath(m.ConfigFile()))
	if err != nil || s.Mode == "off" {
		return s, err
	}
	core, err := m.LoadConfig(ctx)
	if err != nil {
		return s, err
	}
	s, _ = effectiveAISettings(s, core)
	return s, nil
}

func (m *Manager) SaveAISettings(ctx context.Context, in AISetupRequest) (view AISettingsView, err error) {
	defer func() {
		if err != nil {
			err = aiSettingsError(err)
		}
	}()
	release, err := m.startLease(ctx)
	if err != nil {
		return view, err
	}
	defer release()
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
	s, automaticMount := effectiveAISettings(s, c)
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
	if in.MigrateToLocal && (in.Secret != nil || in.SessionOnly || in.DeleteSecret || !strings.HasPrefix(old.SecretRef, "ai/") || !sameAIOrigin(old.Endpoint, s.Endpoint)) {
		return view, config.ErrAISettingsInvalid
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
			created = "local:" + uuid.NewString()
			if err = platform.SaveLocalAISecret(ctx, m.aiLocalKeyDir(), created, key); err != nil {
				return view, err
			}
		}
		s.SecretRef = created
	}
	if in.MigrateToLocal {

		provider := platform.NewAISecrets()
		key, loadErr := provider.Load(ctx, old.SecretRef)
		provider.Close()
		if loadErr != nil {
			return view, loadErr
		}
		defer clear(key)
		created = "local:" + uuid.NewString()
		if err = platform.SaveLocalAISecret(ctx, m.aiLocalKeyDir(), created, key); err != nil {
			return view, err
		}
		s.SecretRef = created
	}
	saved, err := config.SaveAISettings(ctx, path, in.Revision, s)
	if err != nil {
		if created != "" {
			// A failed directory fsync can follow a committed settings rename.
			// Remove only a key that a readable current config does not use.
			current, checkErr := config.LoadAISettings(path)
			if checkErr == nil && current.SecretRef != created {
				_ = m.deleteAISecret(context.WithoutCancel(ctx), created)
			}
		}
		return view, err
	}
	if old.SecretRef != "" && saved.SecretRef != old.SecretRef {
		_ = m.deleteAISecret(ctx, old.SecretRef)
	}
	view = publicAISettings(saved)
	view.AutomaticMount = automaticMount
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
	if strings.HasPrefix(ref, "local:") {
		return platform.DeleteLocalAISecret(ctx, m.aiLocalKeyDir(), ref)
	}
	return platform.DeleteAISecret(ctx, ref)
}

// AIControl exposes only product operations; arbitrary IPC routes are rejected.
func (m *Manager) AIControl(ctx context.Context, route string, raw json.RawMessage) (any, error) {
	switch route {
	case "budget-usage":
		readCtx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		var out ai.BudgetUsage
		if err := m.callAI(readCtx, "/budget-usage", nil, &out); err != nil {
			return nil, err
		}
		return out, nil
	case "tasks", "rules", "status", "overview":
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
		return &Error{Code: "credential_unavailable", Message: "密钥存储不可用，请检查本地密钥文件或重新输入密钥。"}
	}
	return aiErrorInfo(err)
}

func (m *Manager) aiLocalKeyDir() string {
	return strings.TrimSuffix(config.AISettingsPath(m.options.ConfigFile), ".json") + "-keys"
}
func sameAIOrigin(a, b string) bool {
	first, e1 := url.Parse(a)
	second, e2 := url.Parse(b)
	return e1 == nil && e2 == nil && first.Host != "" && first.Scheme == second.Scheme && strings.EqualFold(first.Host, second.Host)
}
