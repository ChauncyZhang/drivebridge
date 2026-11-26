package manager

import (
	"context"
	"errors"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/model"
	"strings"
	"testing"
)

func TestAIQuarantineManifestProtectsOfflineWorkerAndDerivedRecipe(t *testing.T) {
	m, mount, _, stop := fixture(t, nil)
	defer stop()
	ctx := context.Background()
	root, err := m.aiRoot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	repo, err := ai.OpenRepository(root)
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	parent := strings.Repeat("a", 64)
	child := strings.Repeat("b", 64)
	records := []model.AIRuleRecord{{Rule: model.AILearnedRule{ID: parent, Kind: "recovery", MountID: mount}, Evidence: model.AILearningEvidence{Kind: "recovery"}}, {Rule: model.AILearnedRule{ID: child, Kind: "recovery", MountID: mount}, Parents: []string{parent}, Evidence: model.AILearningEvidence{Kind: "recovery"}}}
	if err = repo.PublishRules(ctx, records); err != nil {
		t.Fatal(err)
	}
	if err = m.quarantineAI(ctx, repo, parent); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{parent, child} {
		if err = m.allowedAIRules(ctx, []string{id}); !errors.Is(err, model.ErrUnsupportedContent) {
			t.Fatal("offline manifest failed to deny", id, err)
		}
	}
	if err = m.allowedAIRules(ctx, []string{strings.Repeat("c", 64)}); err != nil {
		t.Fatal("unrelated rule revoked", err)
	}
}
