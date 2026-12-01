package manager

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
)

func TestAISettingsAutomaticallyBindUniqueAccountMount(t *testing.T) {
	m, account, _, stop := fixture(t, nil)
	defer stop()
	ctx := context.Background()
	folder := model.MountID(uuid.NewString())
	otherAccount := model.MountID(uuid.NewString())
	err := m.admittedConfigUpdate(ctx, func(c *config.Config) error {
		remote := &c.Remotes[0]
		remote.AccountRoot, remote.FolderToken = true, accountToken(remote.ProfileID)
		manual := model.Remote{ID: model.RemoteID(uuid.NewString()), Name: "extra folder", ProfileID: remote.ProfileID, FolderToken: "extra_folder", NewMDPolicy: "docx"}
		c.Remotes = append(c.Remotes, manual)
		mount := c.Mounts[0]
		mount.ID, mount.RemoteID, mount.Name = folder, manual.ID, "extra folder"
		mount.Mountpoint += "-folder"
		c.Mounts = append(c.Mounts, mount)
		profile := model.Profile{ID: model.ProfileID(uuid.NewString()), Name: "archived account", Brand: "feishu"}
		c.Profiles = append(c.Profiles, profile)
		archived := model.Remote{ID: model.RemoteID(uuid.NewString()), Name: "archived drive", ProfileID: profile.ID, FolderToken: accountToken(profile.ID), AccountRoot: true, NewMDPolicy: "docx"}
		c.Remotes = append(c.Remotes, archived)
		mount.ID, mount.RemoteID, mount.Name = otherAccount, archived.ID, "archived drive"
		mount.Mountpoint += "-archive"
		mount.Archived = true
		c.Mounts = append(c.Mounts, mount)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- m.RunAIRunner(runCtx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("coordinated runner: %v", err)
		}
	}()
	until := time.Now().Add(5 * time.Second)
	for {
		probe, stop := context.WithTimeout(runCtx, 200*time.Millisecond)
		err := m.callAI(probe, "/status", nil, nil)
		stop()
		if err == nil {
			break
		}
		if time.Now().After(until) {
			t.Fatal("coordinated settings runner did not become ready", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	s := config.DefaultAISettings()
	s.Mode, s.Endpoint, s.Model = "auto", "https://example.invalid/v1/responses", "model"
	view, err := m.SaveAISettings(ctx, AISetupRequest{Settings: s})
	if err != nil {
		t.Fatal("enabling AI on the unique account drive required a manual range:", err)
	}
	if got := view.Settings.AllowedMounts; len(got) != 1 || got[0] != account {
		t.Fatalf("saved scope must cover just the account drive: %v", got)
	}
	current, err := m.AISettings(ctx)
	if err != nil || current.AutomaticMount != account {
		t.Fatalf("settings view did not advertise the sole eligible account drive: %v, %v", current.AutomaticMount, err)
	}
	// An old client resubmitting a folder-only selection still binds the
	// account drive through the user-facing settings save path.
	s = view.Settings
	s.AllowedMounts = []model.MountID{folder}
	if _, err = m.SaveAISettings(ctx, AISetupRequest{Revision: s.Revision, Settings: s}); err != nil {
		t.Fatal(err)
	}
	persisted, err := config.LoadAISettings(config.AISettingsPath(m.ConfigFile()))
	if err != nil || len(persisted.AllowedMounts) != 1 || persisted.AllowedMounts[0] != account {
		t.Fatalf("persisted settings do not cover the account drive: %v, %v", persisted.AllowedMounts, err)
	}
	if err = m.admittedConfigUpdate(ctx, func(c *config.Config) error {
		c.Mounts[2].Archived = false
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	persisted.AllowedMounts = nil
	if _, err = m.SaveAISettings(ctx, AISetupRequest{Revision: persisted.Revision, Settings: persisted}); err == nil {
		t.Fatal("settings silently chose one of two account drives")
	}
	current, err = m.AISettings(ctx)
	if err != nil || current.AutomaticMount != "" {
		t.Fatalf("settings view chose an ambiguous account drive: %v, %v", current.AutomaticMount, err)
	}
}

func TestAISettingsValidateBeforeStartingSecretRunner(t *testing.T) {
	for _, missingScope := range []bool{true, false} {
		m, mount, _, stop := fixture(t, nil)
		func() {
			defer stop()
			spawned := false
			m.spawn = func(context.Context, []string, string) (int, error) {
				spawned = true
				return 0, errors.New("runner must not start for invalid settings")
			}
			s := config.DefaultAISettings()
			s.Endpoint = "https://example.invalid/v1"
			s.Model = "model"
			s.Mode = "auto"
			if !missingScope {
				s.AllowedMounts = append(s.AllowedMounts, mount)
				s.Budgets.DailyCalls = 0
			}
			secret := "synthetic-session-secret"
			_, err := m.SaveAISettings(context.Background(), AISetupRequest{Settings: s, Secret: &secret, SessionOnly: true})
			var info *Error
			if !errors.As(err, &info) || info.Code != "invalid_request" {
				t.Fatalf("wrong validation error: %v", err)
			}
			if missingScope && !strings.Contains(info.Message, "挂载") {
				t.Fatalf("missing mount guidance: %s", info.Message)
			}
			if spawned {
				t.Fatal("invalid settings started secret runner")
			}
			if _, err := os.Stat(config.AISettingsPath(m.options.ConfigFile)); !os.IsNotExist(err) {
				t.Fatalf("invalid settings were persisted: %v", err)
			}
		}()
	}
}

func TestAISettingsPersistentKeyIsLocalAndPrivate(t *testing.T) {
	m, _, _, stop := fixture(t, nil)
	defer stop()
	ctx := context.Background()
	s := config.DefaultAISettings()
	s.Endpoint = "https://example.invalid/v1/responses"
	s.Model = "model"
	key := "synthetic-local-key-value"
	view, err := m.SaveAISettings(ctx, AISetupRequest{Settings: s, Secret: &key})
	if err != nil {
		t.Fatal(err)
	}
	if view.SecretState != "local_file" || view.Settings.SecretRef != "" {
		t.Fatal("local key state not public and redacted")
	}
	saved, err := config.LoadAISettings(config.AISettingsPath(m.options.ConfigFile))
	if err != nil {
		t.Fatal(err)
	}
	provider := platform.NewAISecretsWithLocalDir(m.aiLocalKeyDir())
	defer provider.Close()
	got, err := provider.Load(ctx, saved.SecretRef)
	if err != nil || string(got) != key {
		t.Fatalf("cannot reload file key: %v", err)
	}
	raw, _ := os.ReadFile(config.AISettingsPath(m.options.ConfigFile))
	if strings.Contains(string(raw), key) {
		t.Fatal("settings exposed key value")
	}
	other := "synthetic-replacement"
	if _, err = m.SaveAISettings(ctx, AISetupRequest{Revision: 0, Settings: s, Secret: &other}); err == nil {
		t.Fatal("stale revision accepted")
	}
	got, err = provider.Load(ctx, saved.SecretRef)
	if err != nil || string(got) != key {
		t.Fatal("conflict destroyed current key")
	}
	next, err := m.SaveAISettings(ctx, AISetupRequest{Revision: saved.Revision, Settings: saved, Secret: &other})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = provider.Load(ctx, saved.SecretRef); err == nil {
		t.Fatal("replaced key retained")
	}
	current, _ := config.LoadAISettings(config.AISettingsPath(m.options.ConfigFile))
	if current.SecretRef == saved.SecretRef || ai.ModelConfigurationEpoch(current) == ai.ModelConfigurationEpoch(saved) {
		t.Fatal("saving a new key did not produce a distinct nonsecret configuration signal")
	}
	_, err = m.SaveAISettings(ctx, AISetupRequest{Revision: next.Settings.Revision, Settings: current, DeleteSecret: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = provider.Load(ctx, current.SecretRef); err == nil {
		t.Fatal("deleted key retained")
	}
}

func TestAIInvalidMigrationHasNoFileSideEffects(t *testing.T) {
	m, _, _, stop := fixture(t, nil)
	defer stop()
	s := config.DefaultAISettings()
	s.Endpoint = "https://example.invalid/v1/responses"
	s.Model = "model"
	key := "synthetic-rejected-migration"
	_, err := m.SaveAISettings(context.Background(), AISetupRequest{Settings: s, Secret: &key, MigrateToLocal: true})
	if err == nil {
		t.Fatal("conflicting migration accepted")
	}
	entries, readErr := os.ReadDir(m.aiLocalKeyDir())
	if readErr != nil && !os.IsNotExist(readErr) {
		t.Fatal(readErr)
	}
	if len(entries) != 0 {
		t.Fatal("invalid migration wrote key files")
	}
}
func TestAIMigrationOriginMustMatch(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"https://example.test/v1/responses", "https://EXAMPLE.test/other/responses", true},
		{"https://example.test/v1/responses", "https://different.test/v1/responses", false},
		{"http://127.0.0.1:8080/responses", "http://127.0.0.1:8081/responses", false},
		{"", "", false},
	} {
		if got := sameAIOrigin(tc.a, tc.b); got != tc.want {
			t.Fatal("migration origin mismatch")
		}
	}
}
