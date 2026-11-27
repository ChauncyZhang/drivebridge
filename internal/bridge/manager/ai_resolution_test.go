package manager

import (
	"context"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
)

func TestAIFailureResolutionUsesAuthenticatedOriginalOwnerProof(t *testing.T) {
	m, mount, _, stop := fixture(t, nil)
	defer stop()
	ctx := context.Background()
	stores := make(chan *store.Store, 1)
	original := m.factory
	m.factory = func(ctx context.Context, spec mountSpec) (*workerServices, error) {
		services, err := original(ctx, spec)
		if err == nil {
			stores <- services.store
		}
		return services, err
	}
	if _, err := m.Start(ctx, mount, true); err != nil {
		t.Fatal(err)
	}
	s := <-stores
	folder, err := s.ObserveEntry(ctx, store.Observation{Remote: "proof-controlled-folder", Kind: model.KindFolder, Token: "private-proof-token"})
	if err != nil {
		t.Fatal(err)
	}
	failure := model.OnlineFailure{SchemaVersion: 1, ID: "original", Cause: "api_error_unknown", At: time.Now().Add(-time.Hour), Outcome: "not_dispatched"}
	if err := s.RecordDirectoryOnline(ctx, folder, &failure); err != nil {
		t.Fatal(err)
	}
	root, err := m.aiRoot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	repo, err := ai.OpenRepository(root)
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	spec, err := m.spec(ctx, mount)
	if err != nil {
		t.Fatal(err)
	}
	scope := ai.FailureScope{ConfigID: hashConfig(m.options.ConfigFile), MountID: mount, ProfileID: spec.Profile.ID, IdentityHash: spec.Profile.IdentityHash}
	if err := m.discoverAIMountFailures(ctx, repo, scope, 20, nil); err != nil {
		t.Fatal(err)
	}
	tasks, err := repo.Tasks(ctx)
	if err != nil || len(tasks) != 1 || tasks[0].OriginalFailure == nil {
		t.Fatal("original evidence not retained", err)
	}
	task := tasks[0]
	task.State, task.LastError = "waiting_recheck", "original_diagnostic"
	if _, err := repo.SaveTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	bad := *task.OriginalFailure
	bad.Target.ProfileID = "different-account"
	if _, err := m.AIFailureResolution(ctx, bad); err == nil {
		t.Fatal("proof API accepted another profile")
	}
	if err := s.RecordDirectoryOnline(ctx, folder, nil); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := m.reconcileAIFailureProofs(ctx, repo, scope, now, nil); err != nil {
		t.Fatal(err)
	}
	got, err := repo.Task(ctx, task.ID)
	if err != nil || got.State != "waiting_recheck" {
		t.Fatal("clearing a diagnostic falsely completed the old task", err)
	}
	if err := s.AdoptDirectory(ctx, folder, nil); err != nil {
		t.Fatal(err)
	}
	if err := m.reconcileAIFailureProofs(ctx, repo, scope, now.Add(31*time.Second), nil); err != nil {
		t.Fatal(err)
	}
	got, err = repo.Task(ctx, task.ID)
	if err != nil || got.State != "resolved_by_followup" || got.Resolution == nil || got.LastError != "original_diagnostic" || got.CycleID != task.CycleID {
		t.Fatalf("original worker proof did not close the exact old task: %+v %v", got, err)
	}
}
