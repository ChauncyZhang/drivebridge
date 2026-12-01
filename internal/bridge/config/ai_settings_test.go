package config

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
)

func TestAISettingsNeverPersistSecret(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "ai-settings.json")
	s, err := LoadAISettings(path)
	if err != nil {
		t.Fatal(err)
	}
	if s.Mode != "off" || s.Revision != 0 {
		t.Fatalf("unsafe fresh settings: %+v", s)
	}
	s.Endpoint = "https://provider.example/v1"
	s.Model = "configured-model"
	s.Mode = "auto"
	s.SecretRef = "ai/config/service/1"
	s.AllowedMounts = []model.MountID{model.MountID(uuid.NewString())}
	s, err = SaveAISettings(context.Background(), path, 0, s)
	if err != nil {
		t.Fatal(err)
	}
	if s.Endpoint != "https://provider.example/v1/responses" || s.Revision != 1 {
		t.Fatalf("saved settings: %+v", s)
	}
	s.Endpoint = "https://other.example/responses"
	s, err = SaveAISettings(context.Background(), path, 1, s)
	if err != nil {
		t.Fatal(err)
	}
	if s.SecretRef != "" {
		t.Fatal("changed origin retained old key")
	}
	if _, err = SaveAISettings(context.Background(), path, 1, s); !errors.Is(err, ErrAISettingsChanged) {
		t.Fatalf("revision conflict: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "sk-") {
		t.Fatal("unexpected secret")
	}
	// A future/malicious document must not get normalized into an accepted key.
	if err = os.WriteFile(path, []byte(`{"schema_version":1,"sk":"sk-must-not-be-accepted"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = LoadAISettings(path); !errors.Is(err, ErrAISettingsInvalid) {
		t.Fatalf("secret field accepted: %v", err)
	}
	if strings.Contains(err.Error(), "sk-must-not-be-accepted") {
		t.Fatal("error exposed secret")
	}
}

func TestAIEndpointRejectsUnsafeTargets(t *testing.T) {
	for _, raw := range []string{"http://provider.example/v1", "https://user:secret@provider.example/v1", "https://host/v1?key=secret", "https://169.254.169.254/responses", "file:///tmp/api", "https://host/#fragment"} {
		if _, err := NormalizeAIEndpoint(raw); err == nil {
			t.Errorf("accepted %q", raw)
		}
	}
	for _, raw := range []string{"http://127.0.0.1:8080/v1", "http://[::1]:8080/responses", "https://internal.example/custom"} {
		if _, err := NormalizeAIEndpoint(raw); err != nil {
			t.Errorf("rejected allowed target %q: %v", raw, err)
		}
	}
}

func TestAISettingsRejectsUnimplementedReviewMode(t *testing.T) {
	s := DefaultAISettings()
	s.Mode = "review"
	s.Endpoint = "https://provider.example/v1/responses"
	s.Model = "model"
	s.AllowedMounts = []model.MountID{model.MountID(uuid.NewString())}
	if err := validateAISettings(s); err == nil {
		t.Fatal("accepted mode without an approval executor")
	}
}

func TestAISiblingConfigurationsHaveIndependentSettings(t *testing.T) {
	dir := t.TempDir()
	a, b := AISettingsPath(filepath.Join(dir, "a.json")), AISettingsPath(filepath.Join(dir, "b.json"))
	if a == b {
		t.Fatal("sibling configs share settings")
	}
	s := DefaultAISettings()
	s.Endpoint = "https://a.example/v1"
	s.SecretRef = "ai/a/key"
	if _, err := SaveAISettings(context.Background(), a, 0, s); err != nil {
		t.Fatal(err)
	}
	s.Endpoint = "https://b.example/v1"
	s.SecretRef = "ai/b/key"
	if _, err := SaveAISettings(context.Background(), b, 0, s); err != nil {
		t.Fatal(err)
	}
	first, err := LoadAISettings(a)
	if err != nil || first.SecretRef != "ai/a/key" || !strings.Contains(first.Endpoint, "a.example") {
		t.Fatal("second configuration overwrote first", first, err)
	}
}

func TestAILocalKeyDirectoryFollowsSelectedSettings(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	first := AISettingsPath(filepath.Join(dir, "config.json"))
	second := AISettingsPath(filepath.Join(dir, "isolated.json"))
	if got := AILocalKeyDir(first); got != filepath.Join(filepath.Dir(first), "ai-settings-keys") {
		t.Fatal("default settings changed their existing key directory")
	}
	ref := "local:" + uuid.NewString()
	key := []byte("synthetic-local-key")
	if err := platform.SaveLocalAISecret(ctx, AILocalKeyDir(second), ref, key); err != nil {
		t.Fatal("save isolated synthetic key", err)
	}
	isolated := platform.NewAISecretsWithLocalDir(AILocalKeyDir(second))
	defer isolated.Close()
	value, err := isolated.Load(ctx, ref)
	if err != nil || string(value) != string(key) {
		t.Fatal("selected settings did not locate their local key", err)
	}
	defaultSecrets := platform.NewAISecretsWithLocalDir(AILocalKeyDir(first))
	defer defaultSecrets.Close()
	if _, err := defaultSecrets.Load(ctx, ref); !errors.Is(err, platform.ErrAISecretMissing) {
		t.Fatal("default settings accessed an isolated credential", err)
	}
}
