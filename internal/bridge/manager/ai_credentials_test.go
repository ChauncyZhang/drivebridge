package manager

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/rclone/rclone/internal/bridge/config"
)

func TestAICredentialEpochChangesOnlyOnVerifiedBindAndContainsNoCredential(t *testing.T) {
	m, _, _, stop := fixture(t, nil)
	defer stop()
	ctx := context.Background()
	core, err := m.LoadConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	p := core.Profiles[0]
	before, err := m.aiCredentialEpoch(ctx, p)
	if err != nil || before != "unobserved" {
		t.Fatal("missing recovery signal was treated as authenticated", before, err)
	}
	if err := (profileStore{m}).Bind(ctx, p.ID, p.AuthRef, p.IdentityHash); err != nil {
		t.Fatal(err)
	}
	after, err := m.aiCredentialEpoch(ctx, p)
	if err != nil || after == before {
		t.Fatal("verified bind did not publish a recovery epoch", err)
	}
	path, err := m.aiCredentialEpochPath(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(raw), p.AuthRef) || strings.Contains(string(raw), "sk-") {
		t.Fatal("credential material entered recovery metadata", err)
	}
	core.Profiles[0].Name = "ordinary display setting"
	if err := config.Save(m.options.ConfigFile, core); err != nil {
		t.Fatal(err)
	}
	if same, err := m.aiCredentialEpoch(ctx, p); err != nil || same != after {
		t.Fatal("ordinary config save bought a new credential epoch", err)
	}
	if err := (profileStore{m}).Bind(ctx, p.ID, "", ""); err != nil {
		t.Fatal(err)
	}
	if same, err := m.aiCredentialEpoch(ctx, p); err != nil || same != after {
		t.Fatal("logout was interpreted as restored credentials", err)
	}
	if err := os.WriteFile(path, []byte(`{"schema_version":999}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := m.aiCredentialEpoch(ctx, p); err == nil {
		t.Fatal("unknown credential signal schema was trusted")
	}
}
