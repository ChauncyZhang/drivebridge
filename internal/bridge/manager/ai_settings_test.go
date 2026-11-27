package manager

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/rclone/rclone/internal/bridge/config"
)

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
