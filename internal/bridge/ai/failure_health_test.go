package ai

import (
	"context"
	"testing"

	"github.com/rclone/rclone/internal/bridge/model"
)

func TestFailureCoverageCannotCallUnsupportedWorkerHealthy(t *testing.T) {
	r, err := OpenRepository(pipelineDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	ctx := context.Background()
	scope := FailureScope{ConfigID: "config", MountID: "mount", ProfileID: "profile", IdentityHash: "identity"}
	if err := r.NoteFailureScan(ctx, scope, "waiting_upgrade", "unsupported_protocol"); err != nil {
		t.Fatal(err)
	}
	health, err := r.FailureHealth(ctx)
	if err != nil || health.State != "incomplete" || len(health.Scans) != 1 || health.Scans[0].Complete {
		t.Fatalf("unsupported worker became healthy: %+v, %v", health, err)
	}
	if err := r.NoteFailureScan(ctx, scope, "ready", ""); err == nil {
		t.Fatal("scan note forged successful coverage without a page")
	}
	p := intakeFixturePage(scope, 1)
	if _, err := r.AcceptFailurePage(ctx, scope, p, 20); err != nil {
		t.Fatal(err)
	}
	health, err = r.FailureHealth(ctx)
	if err != nil || health.State != "issues" || health.Domains["file"] != 1 || health.Active != 1 {
		t.Fatalf("current failure hidden: %+v, %v", health, err)
	}
	f := p.Items[0]
	f.Seq = 2
	p.After, p.Through, p.Next, p.Items, p.Removed = 1, 2, 2, nil, []model.AIFailure{f}
	if _, err := r.AcceptFailurePage(ctx, scope, p, 20); err != nil {
		t.Fatal(err)
	}
	health, err = r.FailureHealth(ctx)
	if err != nil || health.State != "verifying" || health.Domains["file"] != 0 || health.Pending != 1 {
		t.Fatalf("inventory disappearance fabricated final health: %+v, %v", health, err)
	}
}
