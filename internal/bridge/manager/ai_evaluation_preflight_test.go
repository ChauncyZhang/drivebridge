package manager

import (
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/stretchr/testify/require"
)

func TestAIEvaluationPreflightReportsAuthenticatedRuntimeReadiness(t *testing.T) {
	for _, test := range []struct{ mode, state string }{
		{"matching", "ready_for_fixture"},
		{"old_runner", "runner_build_unavailable"},
		{"different_source", "runner_source_mismatch"},
		{"no_budget", "waiting_daily_budget"},
		{"invalid_budget", "budget_unverified"},
		{"wrong_volume", "native_mount_unverified"},
		{"ai_off", "ai_auto_disabled"},
		{"diagnose_only", "ai_auto_disabled"},
		{"wrong_scope", "ai_scope_unavailable"},
		{"missing_key_reference", "ai_key_unavailable"},
		{"missing_local_key", "ai_key_unavailable"},
		{"settings_changed", "ai_settings_changed"},
	} {
		t.Run(test.mode, func(t *testing.T) {
			ctx := t.Context()
			m, mount, _, stop := fixture(t, nil)
			defer stop()
			core, err := m.LoadConfig(ctx)
			require.NoError(t, err)
			core.Remotes[0].AccountRoot = true
			core.Remotes[0].FolderToken = accountToken(core.Profiles[0].ID)
			require.NoError(t, config.Save(m.ConfigFile(), core))
			settings := config.DefaultAISettings()
			settings.Mode, settings.Endpoint, settings.Model = "auto", "https://example.invalid/v1/responses", "evaluation-test-model"
			settings.AllowedMounts, settings.SecretRef = []model.MountID{mount}, "local:"+uuid.NewString()
			switch test.mode {
			case "ai_off":
				settings.Mode = "off"
			case "diagnose_only":
				settings.Mode = "diagnose"
			case "wrong_scope":
				settings.AllowedMounts = []model.MountID{model.MountID(uuid.NewString())}
			case "missing_key_reference":
				settings.SecretRef = ""
			}
			if settings.SecretRef != "" && test.mode != "missing_local_key" {
				require.NoError(t, platform.SaveLocalAISecret(ctx, m.aiLocalKeyDir(), settings.SecretRef, []byte("synthetic-preflight-key")))
			}
			settingsPath := config.AISettingsPath(m.ConfigFile())
			settings, err = config.SaveAISettings(ctx, settingsPath, 0, settings)
			require.NoError(t, err)
			spec, err := m.evaluationAccount(ctx)
			require.NoError(t, err)
			source := strings.Repeat("a", 40)
			day := time.Now().UTC().Truncate(24 * time.Hour)
			budget := ai.BudgetUsage{SchemaVersion: 1, DayUTC: day.Format(time.DateOnly), ResetAt: day.Add(24 * time.Hour), Used: 3, Limit: 5, Remaining: 2}
			if test.mode == "no_budget" {
				budget.Used, budget.Remaining = 5, 0
			}
			if test.mode == "invalid_budget" {
				budget.ResetAt = budget.ResetAt.Add(time.Hour)
			}
			root, err := m.aiRoot(ctx)
			require.NoError(t, err)
			writeEvaluationPreflightEndpoint(t, m, root, "", func(r *http.Request) (any, bool) {
				if r.Method != http.MethodGet {
					t.Errorf("preflight issued a mutation against the runner")
					return nil, false
				}
				switch r.URL.Path {
				case "/evaluation-build":
					if test.mode == "old_runner" {
						return nil, false
					}
					if test.mode == "different_source" {
						return strings.Repeat("b", 40), true
					}
					return source, true
				case "/budget-usage":
					return budget, true
				default:
					t.Errorf("unexpected runner request %s", r.URL.Path)
					return nil, false
				}
			})
			writeEvaluationPreflightEndpoint(t, m, spec.Paths.Root, mount, func(r *http.Request) (any, bool) {
				if test.mode != "matching" && test.mode != "wrong_volume" && test.mode != "settings_changed" {
					t.Error("preflight contacted the mount before verifying runner, budget and AI settings")
				}
				if r.URL.Path != "/ai/evaluation-mount" || r.Method != http.MethodPost {
					t.Errorf("unexpected Worker request %s %s", r.Method, r.URL.Path)
					return nil, false
				}
				volume := strings.Repeat("f", 64)
				if test.mode == "wrong_volume" {
					volume = "unverified-volume"
				}
				if test.mode == "settings_changed" {
					changed := settings
					changed.Mode = "off"
					if _, err := config.SaveAISettings(r.Context(), settingsPath, settings.Revision, changed); err != nil {
						t.Error(err)
						return nil, false
					}
				}
				return model.AIEvaluationNativeMount{
					SourceCommit: source, AccountSHA256: evaluationAccountSHA256(spec), MountID: mount, InstanceID: r.Header.Get("X-DriveBridge-Instance"),
					Platform: runtime.GOOS, Arch: runtime.GOARCH, VolumeSHA256: volume, MountedAt: time.Now(),
				}, true
			})
			manifestPath, err := filepath.Abs("../integration/testdata/ai-autonomy/manifest.json")
			require.NoError(t, err)
			out, err := m.PreflightAIEvaluation(ctx, manifestPath, source)
			require.NoError(t, err)
			require.Equal(t, 352, out.RequiredRuns)
			if runtime.GOOS != "darwin" && runtime.GOOS != "windows" && (test.mode == "matching" || test.mode == "settings_changed") {
				test.state = "native_mount_unverified"
			}
			require.Equal(t, test.state, out.State)
			require.Equal(t, test.state == "ready_for_fixture", out.Ready)
			if out.Ready {
				require.Equal(t, &budget, out.Budget)
			}
		})
	}
}

func writeEvaluationPreflightEndpoint(t *testing.T, m *Manager, root string, mount model.MountID, handler func(*http.Request) (any, bool)) {
	t.Helper()
	url, instance, pid := serveEvaluationTestEndpoint(t, m, mount, handler)
	file, keyRef := "endpoint.json", "control.key"
	if mount != "" {
		file, keyRef = "ipc.json", "ipc.key"
	}
	require.NoError(t, atomicJSON(filepath.Join(root, file), endpoint{SchemaVersion: 1, ConfigFile: m.ConfigFile(),
		MountID: mount, InstanceID: instance, PID: pid, Address: url, KeyRef: keyRef}))
	key := filepath.Join(root, keyRef)
	require.NoError(t, os.WriteFile(key, []byte(strings.Repeat("e", 64)), 0600))
	require.NoError(t, platform.SecurePrivate(key, false))
}
