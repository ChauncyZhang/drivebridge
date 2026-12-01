package config

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/gofrs/flock"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
)

var ErrAISettingsInvalid = errors.New("invalid AI settings")
var ErrAISettingsChanged = errors.New("AI settings revision changed")

type AIBudgets struct {
	DailyCalls    int `json:"daily_calls"`
	CycleCalls    int `json:"cycle_calls"`
	LearningCalls int `json:"learning_calls"`
	ContextBytes  int `json:"context_bytes"`
	QueueSize     int `json:"queue_size"`
}

// AISettings deliberately has no credential value field.
type AISettings struct {
	SchemaVersion   int             `json:"schema_version"`
	Revision        uint64          `json:"revision"`
	PolicyRevision  uint64          `json:"policy_revision"`
	Endpoint        string          `json:"endpoint"`
	Model           string          `json:"model"`
	SecretRef       string          `json:"secret_ref"`
	Mode            string          `json:"mode"`
	AllowedMounts   []model.MountID `json:"allowed_mounts"`
	MergePolicy     string          `json:"merge_policy"`
	FormatPolicy    string          `json:"format_policy"`
	LearnRules      bool            `json:"learn_rules"`
	UseLearnedRules bool            `json:"use_learned_rules"`
	Budgets         AIBudgets       `json:"budgets"`
}

func DefaultAISettings() AISettings {
	return AISettings{SchemaVersion: 1, Mode: "off", AllowedMounts: []model.MountID{}, MergePolicy: "preserve_local_intent", FormatPolicy: "preserve_content", LearnRules: true, UseLearnedRules: true, Budgets: AIBudgets{100, 8, 2, 64 << 10, 20}}
}
func AISettingsPath(configFile string) string {
	canonical := filepath.Clean(configFile)
	if dir, err := filepath.EvalSymlinks(filepath.Dir(canonical)); err == nil {
		canonical = filepath.Join(dir, filepath.Base(canonical))
	}
	if resolved, err := filepath.EvalSymlinks(canonical); err == nil {
		canonical = resolved
	}
	if runtime.GOOS == "windows" {
		canonical = strings.ToLower(canonical)
	}
	if filepath.Base(canonical) == "config.json" {
		return filepath.Join(filepath.Dir(canonical), "ai-settings.json")
	}
	sum := sha256.Sum256([]byte(canonical))
	return filepath.Join(filepath.Dir(canonical), "ai-settings-"+hex.EncodeToString(sum[:])[:24]+".json")
}

// AILocalKeyDir locates the local credential directory for an AI settings file.
func AILocalKeyDir(settingsPath string) string {
	return strings.TrimSuffix(settingsPath, ".json") + "-keys"
}

func NormalizeAIEndpoint(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Host == "" {
		return "", ErrAISettingsInvalid
	}
	host := strings.ToLower(u.Hostname())
	ip := net.ParseIP(host)
	if host == "metadata.google.internal" || (ip != nil && ip.IsLinkLocalUnicast()) {
		return "", ErrAISettingsInvalid
	}
	if u.Scheme != "https" && (u.Scheme != "http" || ip == nil || !ip.IsLoopback()) {
		return "", ErrAISettingsInvalid
	}
	if strings.ContainsAny(raw, "\x00\r\n") || strings.Contains(u.EscapedPath(), "%2f") || strings.Contains(u.Path, "..") {
		return "", ErrAISettingsInvalid
	}
	u.Path = strings.TrimRight(u.Path, "/")
	if !strings.HasSuffix(u.Path, "/responses") {
		u.Path += "/responses"
	}
	return u.String(), nil
}

// ValidateAISettings checks a candidate without writing settings or touching a
// credential store. Callers must validate before creating a secret reference.
func ValidateAISettings(s AISettings) error {
	return validateAISettings(s)
}

func validateAISettings(s AISettings) error {
	if s.SchemaVersion != 1 || s.Revision == ^uint64(0) || s.PolicyRevision == ^uint64(0) {
		return ErrAISettingsInvalid
	}
	if s.Mode != "off" && s.Mode != "auto" && s.Mode != "diagnose" {
		return ErrAISettingsInvalid
	}
	if s.Endpoint != "" {
		if _, err := NormalizeAIEndpoint(s.Endpoint); err != nil {
			return err
		}
	}
	if s.Mode != "off" && (s.Endpoint == "" || strings.TrimSpace(s.Model) == "" || len(s.AllowedMounts) == 0) {
		return ErrAISettingsInvalid
	}
	if len(s.Model) > 200 || strings.ContainsAny(s.Model, "\x00\r\n") || len(s.SecretRef) > 512 || strings.ContainsAny(s.SecretRef, "\x00\r\n") {
		return ErrAISettingsInvalid
	}
	if s.SecretRef != "" && !strings.HasPrefix(s.SecretRef, "ai/") && !strings.HasPrefix(s.SecretRef, "session:") && !strings.HasPrefix(s.SecretRef, "local:") {
		return ErrAISettingsInvalid
	}
	if s.MergePolicy != "preserve_local_intent" || s.FormatPolicy != "preserve_content" {
		return ErrAISettingsInvalid
	}
	seen := map[model.MountID]bool{}
	for _, id := range s.AllowedMounts {
		if !validUUID(string(id)) || seen[id] {
			return ErrAISettingsInvalid
		}
		seen[id] = true
	}
	if s.Budgets.DailyCalls < 1 || s.Budgets.DailyCalls > 10000 || s.Budgets.CycleCalls < 1 || s.Budgets.CycleCalls > 32 || s.Budgets.LearningCalls < 0 || s.Budgets.LearningCalls > 8 || s.Budgets.ContextBytes < 1024 || s.Budgets.ContextBytes > 1<<20 || s.Budgets.QueueSize < 1 || s.Budgets.QueueSize > 1000 {
		return ErrAISettingsInvalid
	}
	return nil
}
func LoadAISettings(path string) (AISettings, error) {
	s := DefaultAISettings()
	if !filepath.IsAbs(path) {
		return s, ErrAISettingsInvalid
	}
	if err := platform.CheckNoSymlinks(path); err != nil {
		return s, ErrAISettingsInvalid
	}
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, (64<<10)+1))
	if err != nil {
		return s, err
	}
	if len(raw) > 64<<10 {
		return s, ErrAISettingsInvalid
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(&s) != nil || d.Decode(new(any)) != io.EOF {
		return DefaultAISettings(), ErrAISettingsInvalid
	}
	if err = validateAISettings(s); err != nil {
		return DefaultAISettings(), ErrAISettingsInvalid
	}
	return s, nil
}
func SaveAISettings(ctx context.Context, path string, expectedRevision uint64, s AISettings) (AISettings, error) {
	if !filepath.IsAbs(path) {
		return AISettings{}, ErrAISettingsInvalid
	}
	if s.Endpoint != "" {
		endpoint, err := NormalizeAIEndpoint(s.Endpoint)
		if err != nil {
			return AISettings{}, err
		}
		s.Endpoint = endpoint
	}
	if err := validateAISettings(s); err != nil {
		return AISettings{}, err
	}
	if err := platform.EnsurePrivateDir(filepath.Dir(path)); err != nil {
		return AISettings{}, err
	}
	if err := platform.CheckNoSymlinks(path + ".lock"); err != nil {
		return AISettings{}, err
	}
	l := flock.New(path + ".lock")
	ok, err := l.TryLockContext(ctx, 10*time.Millisecond)
	if err != nil {
		return AISettings{}, err
	}
	if !ok {
		return AISettings{}, ctx.Err()
	}
	defer l.Unlock()
	if err = platform.SecurePrivate(path+".lock", false); err != nil {
		return AISettings{}, err
	}
	old, err := LoadAISettings(path)
	if err != nil {
		return AISettings{}, err
	}
	if old.Revision != expectedRevision {
		return AISettings{}, ErrAISettingsChanged
	}
	if old.Endpoint != "" && s.SecretRef == old.SecretRef {
		a, _ := url.Parse(old.Endpoint)
		b, _ := url.Parse(s.Endpoint)
		if b == nil || a.Scheme != b.Scheme || !strings.EqualFold(a.Host, b.Host) {
			s.SecretRef = ""
		}
	}
	s.Revision = old.Revision + 1
	s.PolicyRevision = old.PolicyRevision + 1
	raw, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return AISettings{}, ErrAISettingsInvalid
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".ai-settings-*")
	if err != nil {
		return AISettings{}, err
	}
	defer os.Remove(f.Name())
	if err = platform.SecurePrivate(f.Name(), false); err == nil {
		_, err = f.Write(raw)
	}
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		return AISettings{}, err
	}
	if err = platform.ReplaceSharedFile(f.Name(), path); err != nil {
		return AISettings{}, err
	}
	if err = platform.SyncDir(filepath.Dir(path)); err != nil {
		return s, err
	}
	return s, nil
}
