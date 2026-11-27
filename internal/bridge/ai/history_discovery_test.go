package ai

import (
	"context"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
)

func TestHistoryFailureProducerRestartBeforeIntakePreservesEpisode(t *testing.T) {
	ctx := context.Background()
	dir := pipelineDir(t)
	r, err := OpenRepository(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	scope := FailureScope{ConfigID: "config", ProfileID: "profile", IdentityHash: "identity", RepositoryID: "account-history"}
	status := model.HistoryStatus{State: "synced", MaintenanceError: "history_timeout", Bytes: 6 << 30, BudgetBytes: 5 << 30, OverBudget: true, UsageAt: time.Now()}
	first, err := r.ObserveHistoryFailure(ctx, scope, status)
	if err != nil || len(first.Items) != 1 {
		t.Fatalf("missing history source: %+v, %v", first, err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	r, err = OpenRepository(dir)
	if err != nil {
		t.Fatal(err)
	}
	status.UsageAt = time.Now()
	page, err := r.ObserveHistoryFailure(ctx, scope, status)
	if err != nil || len(page.Items) != 1 || page.Items[0].EpisodeID != first.Items[0].EpisodeID || page.Through != first.Through {
		t.Fatalf("producer restart/time measurement reset episode: %+v, %v", page, err)
	}
	if _, err := r.AcceptFailurePage(ctx, scope, page, 20); err != nil {
		t.Fatal(err)
	}
	status.Bytes++
	page, err = r.ObserveHistoryFailure(ctx, scope, status)
	if err != nil || page.Items[0].EpisodeID != first.Items[0].EpisodeID {
		t.Fatal("maintenance progress reset budget episode", err)
	}
	if _, err := r.AcceptFailurePage(ctx, scope, page, 20); err != nil {
		t.Fatal(err)
	}
	tasks, err := r.Tasks(ctx)
	if err != nil || len(tasks) != 1 {
		t.Fatalf("producer changes duplicated maintenance: %d, %v", len(tasks), err)
	}
}
