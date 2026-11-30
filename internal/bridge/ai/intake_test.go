package ai

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
)

func intakeFixturePage(scope FailureScope, n int) model.AIFailurePage {
	p := model.AIFailurePage{SchemaVersion: 1, MountID: scope.MountID, ProfileID: scope.ProfileID, IdentityHash: scope.IdentityHash, Through: uint64(n), Next: uint64(n), Done: true}
	for i := 1; i <= n; i++ {
		p.Items = append(p.Items, model.AIFailure{SchemaVersion: 1, Seq: uint64(i), Domain: "file", Generation: 1, EpisodeID: fmt.Sprintf("episode-%d", i), EvidenceHash: fmt.Sprintf("evidence-%d", i), Failure: model.OnlineFailure{Cause: "unsupported_content"}, Target: model.AITarget{Type: "file_entry", MountID: scope.MountID, ProfileID: scope.ProfileID, EntryID: model.EntryID(fmt.Sprintf("entry-%d", i)), JobID: model.JobID(fmt.Sprintf("job-%d", i))}})
		p.Items[len(p.Items)-1].SourceBinding = fmt.Sprintf("binding-%d", i)
	}
	return p
}

func intakeTask(t *testing.T, r *Repository, entry model.EntryID) Task {
	t.Helper()
	tasks, err := r.Tasks(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, task := range tasks {
		if task.Target.EntryID == entry {
			return task
		}
	}
	t.Fatalf("missing task for %s", entry)
	return Task{}
}

func TestFailureIntakeKeepsRevokedMountWaitingWhenCapacityOpens(t *testing.T) {
	ctx := context.Background()
	r, err := OpenRepository(pipelineDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for _, mount := range []model.MountID{"revoked", "allowed"} {
		scope := FailureScope{ConfigID: "config", IdentityHash: "identity", ProfileID: "profile", MountID: mount}
		if _, err := r.AcceptFailurePage(ctx, scope, intakeFixturePage(scope, 1), 0); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.PromoteFailureWaiting(ctx, 2, []FailureScope{{ConfigID: "config", IdentityHash: "identity", ProfileID: "profile", MountID: "allowed"}}); err != nil {
		t.Fatal(err)
	}
	tasks, err := r.Tasks(ctx)
	if err != nil || len(tasks) != 2 {
		t.Fatalf("lost failure evidence: %d tasks, %v", len(tasks), err)
	}
	want := map[model.MountID]string{"allowed": "queued", "revoked": "waiting_slot"}
	for _, q := range tasks {
		if q.State != want[q.Target.MountID] || q.OriginalFailure == nil {
			t.Fatalf("unexpected admission for %s: %s", q.Target.MountID, q.State)
		}
	}
}

func TestFailurePromotionDoesNotCrossIdentityOnSameMount(t *testing.T) {
	ctx := context.Background()
	r, err := OpenRepository(pipelineDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	old := FailureScope{ConfigID: "config", IdentityHash: "old-identity", ProfileID: "profile", MountID: "mount"}
	current := old
	current.IdentityHash = "current-identity"
	for _, scope := range []FailureScope{old, current} {
		page := intakeFixturePage(scope, 1)
		page.Items[0].Target.EntryID = model.EntryID(scope.IdentityHash)
		if _, err := r.AcceptFailurePage(ctx, scope, page, 0); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.PromoteFailureWaiting(ctx, 2, []FailureScope{current}); err != nil {
		t.Fatal(err)
	}
	if oldTask, currentTask := intakeTask(t, r, "old-identity"), intakeTask(t, r, "current-identity"); oldTask.State != "waiting_slot" || currentTask.State != "queued" {
		t.Fatalf("old and current scope dispositions: %q, %q", oldTask.State, currentTask.State)
	}
}

func TestFailurePromotionRotatesDomainsAcrossRestart(t *testing.T) {
	ctx := context.Background()
	dir := pipelineDir(t)
	r, err := OpenRepository(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	scope := FailureScope{ConfigID: "config", IdentityHash: "identity", ProfileID: "profile", MountID: "mount"}
	if _, err := r.AcceptFailurePage(ctx, scope, intakeFixturePage(scope, 100), 0); err != nil {
		t.Fatal(err)
	}
	p := intakeFixturePage(scope, 4)
	p.After, p.Through, p.Next = 100, 104, 104
	for i := range p.Items {
		f := &p.Items[i]
		f.Seq += 100
		f.Target.JobID = ""
		f.Target.EntryID = model.EntryID(fmt.Sprintf("second-%d", i))
		f.Domain, f.Target.Type = "directory", "directory_entry"
		if i >= 2 {
			f.Domain, f.Target.Type, f.Target.NamespaceID = "namespace", "namespace_op", fmt.Sprintf("operation-%d", i)
		}
	}
	p.Items[0].NotBefore = time.Now().Add(time.Hour)
	if _, err := r.AcceptFailurePage(ctx, scope, p, 0); err != nil {
		t.Fatal(err)
	}
	updated := p.Items[0]
	updated.Seq, updated.EvidenceHash = 105, "updated-deadline"
	updated.NotBefore = p.Items[0].NotBefore.Add(time.Hour)
	update := model.AIFailurePage{SchemaVersion: 1, MountID: scope.MountID, ProfileID: scope.ProfileID, IdentityHash: scope.IdentityHash, After: 104, Through: 105, Next: 105, Done: true, Items: []model.AIFailure{updated}}
	if _, err := r.AcceptFailurePage(ctx, scope, update, 0); err != nil {
		t.Fatal(err)
	}
	for i, domain := range []string{"file", "directory", "namespace", "file", "namespace"} {
		if i > 0 {
			if err := r.Close(); err != nil {
				t.Fatal(err)
			}
			r, err = OpenRepository(dir)
			if err != nil {
				t.Fatal(err)
			}
		}
		if err := r.PromoteFailureWaiting(ctx, 1, []FailureScope{scope}); err != nil {
			t.Fatal(err)
		}
		due, err := r.DueTasks(ctx, time.Now(), 2)
		if err != nil || len(due) != 1 || due[0].OriginalFailure.Domain != domain {
			var got string
			if len(due) == 1 {
				got = due[0].OriginalFailure.Domain
			}
			t.Fatalf("slot %d: got %q (%d due), want %q: %v", i, got, len(due), domain, err)
		}
		if _, err := r.Cancel(ctx, due[0].ID); err != nil {
			t.Fatal(err)
		}
	}
	if got := intakeTask(t, r, "second-0"); got.State != "waiting_slot" || !got.NextAt.Equal(updated.NotBefore) {
		t.Fatal("cooldown consumed a slot or lost its updated deadline")
	}
}

func TestFailurePromotionReleasesLegacyCoolingQueueSlot(t *testing.T) {
	ctx := context.Background()
	dir := pipelineDir(t)
	r, err := OpenRepository(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	scope := FailureScope{ConfigID: "config", IdentityHash: "identity", ProfileID: "profile", MountID: "mount"}
	page := intakeFixturePage(scope, 1)
	page.Items[0].NotBefore = time.Now().Add(time.Hour)
	if _, err := r.AcceptFailurePage(ctx, scope, page, 1); err != nil {
		t.Fatal(err)
	}
	original := intakeTask(t, r, page.Items[0].Target.EntryID)
	if original.State != "queued" {
		t.Fatal("fixture must have a legacy active slot")
	}
	later := intakeFixturePage(scope, 1)
	later.After, later.Through, later.Next = 1, 2, 2
	later.Items[0].Seq, later.Items[0].Target.EntryID = 2, "ready"
	if _, err := r.AcceptFailurePage(ctx, scope, later, 0); err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	r, err = OpenRepository(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.PromoteFailureWaiting(ctx, 1, []FailureScope{scope}); err != nil {
		t.Fatal(err)
	}
	cooled := intakeTask(t, r, page.Items[0].Target.EntryID)
	ready := intakeTask(t, r, "ready")
	if cooled.State != "waiting_slot" || !cooled.NextAt.Equal(original.NextAt) || cooled.ID != original.ID || cooled.CycleID != original.CycleID || ready.State != "queued" {
		t.Fatalf("legacy slot did not move to the ready task: cooling=%s, ready=%s", cooled.State, ready.State)
	}
}

// Every source receives a durable disposition even with only20 active slots.
// Replaying a delivered page after restart must preserve cancellation and all
// prior model usage; no temporary repository or new episode is a retry.
func TestFailureIntakeOverflowReplayRestartAndBudget(t *testing.T) {
	ctx := context.Background()
	dir := pipelineDir(t)
	r, err := OpenRepository(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	scope := FailureScope{ConfigID: "config", MountID: "mount", ProfileID: "profile", IdentityHash: "identity"}
	page := intakeFixturePage(scope, 100)
	if _, err := r.AcceptFailurePage(ctx, scope, page, 20); err != nil {
		t.Fatal(err)
	}
	assertIntakeCounts(t, r, 100, 20, 80)
	original := intakeTask(t, r, "entry-1")
	if original.OwnerKey == "" || original.EpisodeID != "episode-1" {
		t.Fatal("missing canonical budget identity")
	}
	now := time.Now()
	limits := config.DefaultAISettings().Budgets
	if _, err := r.ReserveCall(ctx, original.CycleID, "merge", limits, now); err != nil {
		t.Fatal(err)
	}
	canceled := intakeTask(t, r, "entry-2")
	if _, err := r.Cancel(ctx, canceled.ID); err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	r, err = OpenRepository(dir)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate an acknowledgment lost after the intake/cursor transaction.
	if _, err := r.AcceptFailurePage(ctx, scope, page, 20); err != nil {
		t.Fatal(err)
	}
	if err := r.PromoteFailureWaiting(ctx, 20, []FailureScope{scope}); err != nil {
		t.Fatal(err)
	}
	assertIntakeCounts(t, r, 100, 20, 79)
	if got := intakeTask(t, r, "entry-2"); got.ID != canceled.ID || got.State != "canceled" {
		t.Fatal("replay revived cancellation")
	}
	cursor, err := r.FailureCursor(ctx, scope)
	if err != nil || cursor.After != 100 || !cursor.Complete {
		t.Fatalf("lost durable cursor: %+v, %v", cursor, err)
	}
	changed := page.Items[0]
	changed.Seq, changed.EvidenceHash = 101, "new-evidence"
	update := model.AIFailurePage{SchemaVersion: 1, MountID: scope.MountID, ProfileID: scope.ProfileID, IdentityHash: scope.IdentityHash, After: 100, Through: 101, Next: 101, Done: true, Items: []model.AIFailure{changed}}
	if _, err := r.AcceptFailurePage(ctx, scope, update, 20); err != nil {
		t.Fatal(err)
	}
	current := intakeTask(t, r, "entry-1")
	if current.ID != original.ID || current.CycleID != original.CycleID {
		t.Fatal("evidence change bought another cycle")
	}
	for i := 1; i < 8; i++ {
		if _, err := r.ReserveCall(ctx, current.CycleID, "merge", limits, now); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.ReserveCall(ctx, current.CycleID, "merge", limits, now); !errors.Is(err, ErrBudget) {
		t.Fatalf("reopen/intake reset prior usage: %v", err)
	}
}

func assertIntakeCounts(t *testing.T, r *Repository, total, queued, waiting int) {
	t.Helper()
	tasks, err := r.Tasks(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	q, w := 0, 0
	for _, task := range tasks {
		if task.State == "queued" {
			q++
		}
		if task.State == "waiting_slot" {
			w++
		}
	}
	if len(tasks) != total || q != queued || w != waiting {
		t.Fatalf("dispositions: total=%d queued=%d waiting=%d, want %d/%d/%d", len(tasks), q, w, total, queued, waiting)
	}
	due, err := r.DueTasks(context.Background(), time.Now().Add(time.Hour), 200)
	if err != nil || len(due) != queued {
		t.Fatalf("waiting slots became executable: %d, %v", len(due), err)
	}
}

func TestFailureIntakeRejectsPageGapsAndCrossAccountAtomically(t *testing.T) {
	r, err := OpenRepository(pipelineDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	ctx := context.Background()
	scope := FailureScope{ConfigID: "config", MountID: "mount", ProfileID: "profile", IdentityHash: "identity"}
	for _, scenario := range []string{"gap", "last_item_wrong_profile", "wrong_identity", "unknown_target", "wrong_domain"} {
		p := intakeFixturePage(scope, 10)
		switch scenario {
		case "gap":
			p.After = 5
		case "last_item_wrong_profile":
			p.Items[9].Target.ProfileID = "other"
		case "wrong_identity":
			p.IdentityHash = "other"
		case "unknown_target":
			p.Items[9].Target.Type = "invented"
		case "wrong_domain":
			p.Items[9].Domain = "history"
		}
		if _, err := r.AcceptFailurePage(ctx, scope, p, 20); err == nil {
			t.Fatalf("accepted %s", scenario)
		}
		tasks, err := r.Tasks(ctx)
		if err != nil || len(tasks) != 0 {
			t.Fatalf("partial intake after %s: %d, %v", scenario, len(tasks), err)
		}
		cursor, err := r.FailureCursor(ctx, scope)
		if err != nil || cursor.After != 0 {
			t.Fatalf("advanced cursor after %s: %+v, %v", scenario, cursor, err)
		}
	}
}

func TestFailureIntakeRemovalIsNotCompletion(t *testing.T) {
	r, err := OpenRepository(pipelineDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	ctx := context.Background()
	scope := FailureScope{ConfigID: "config", MountID: "mount", ProfileID: "profile", IdentityHash: "identity"}
	p := intakeFixturePage(scope, 1)
	if _, err := r.AcceptFailurePage(ctx, scope, p, 20); err != nil {
		t.Fatal(err)
	}
	original := intakeTask(t, r, "entry-1")
	f := p.Items[0]
	f.Seq = 2
	p.After, p.Through, p.Next, p.Items, p.Removed = 1, 2, 2, nil, []model.AIFailure{f}
	if _, err := r.AcceptFailurePage(ctx, scope, p, 20); err != nil {
		t.Fatal(err)
	}
	got := intakeTask(t, r, "entry-1")
	if got.ID != original.ID || got.CycleID != original.CycleID || got.State != "waiting_recheck" || got.Completed != nil || got.CompletedRecovery != nil {
		t.Fatalf("absence fabricated a successful repair or fresh cycle: %+v", got)
	}
	rows, err := r.FailureInventory(ctx, scope)
	if err != nil || len(rows) != 1 || rows[0].Current {
		t.Fatalf("stale inventory: %+v, %v", rows, err)
	}
}

func TestFailureIntakeEmptyScopeCannotReportHealthyScan(t *testing.T) {
	r, err := OpenRepository(pipelineDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := r.AcceptFailurePage(context.Background(), FailureScope{}, model.AIFailurePage{SchemaVersion: 1, Done: true}, 20); err == nil {
		t.Fatal("empty scope accepted as a completed healthy scan")
	}
}

func TestFailureIntakeNewEpisodeParksPriorSourceWithoutCompletion(t *testing.T) {
	r, err := OpenRepository(pipelineDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	ctx := context.Background()
	scope := FailureScope{ConfigID: "config", MountID: "mount", ProfileID: "profile", IdentityHash: "identity"}
	p := intakeFixturePage(scope, 1)
	p.Items[0].Domain, p.Items[0].Target.Type, p.Items[0].Target.JobID = "directory", "directory_entry", ""
	if _, err := r.AcceptFailurePage(ctx, scope, p, 1); err != nil {
		t.Fatal(err)
	}
	original := intakeTask(t, r, "entry-1")
	// The source resolved and failed again between polls. Only its latest
	// episode remains in the source index, so no separate removal is delivered.
	p.After, p.Through, p.Next = 1, 2, 2
	p.Items[0].Seq, p.Items[0].EpisodeID, p.Items[0].EvidenceHash = 2, "new-episode", "new-evidence"
	if _, err := r.AcceptFailurePage(ctx, scope, p, 1); err != nil {
		t.Fatal(err)
	}
	old, err := r.Task(ctx, original.ID)
	if err != nil || old.State != "waiting_recheck" || old.Completed != nil {
		t.Fatalf("stale episode still executable or falsely completed: %+v, %v", old, err)
	}
	assertIntakeCounts(t, r, 2, 1, 0)
	rows, err := r.FailureInventory(ctx, scope)
	if err != nil {
		t.Fatal(err)
	}
	current := 0
	for _, row := range rows {
		if row.Current {
			current++
		}
	}
	if current != 1 {
		t.Fatalf("expected one current source, got %d", current)
	}
}

func TestFailureIntakeHistoryUsesProfileOwnerWithoutFakeEntry(t *testing.T) {
	r, err := OpenRepository(pipelineDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	ctx := context.Background()
	for _, profile := range []model.ProfileID{"profile-a", "profile-b"} {
		scope := FailureScope{ConfigID: "config", ProfileID: profile, IdentityHash: "identity", RepositoryID: "account-history"}
		p := intakeFixturePage(scope, 1)
		p.Items[0].Domain = "history"
		p.Items[0].Target = model.AITarget{Type: "profile_history", ProfileID: profile, RepositoryID: "account-history"}
		if _, err := r.AcceptFailurePage(ctx, scope, p, 20); err != nil {
			t.Fatal(err)
		}
	}
	tasks, err := r.Tasks(ctx)
	if err != nil || len(tasks) != 2 {
		t.Fatalf("history owners conflated: %+v, %v", tasks, err)
	}
	if tasks[0].OwnerKey == tasks[1].OwnerKey || tasks[0].CycleID == tasks[1].CycleID {
		t.Fatal("empty EntryID conflated profile maintenance budgets")
	}
	for _, task := range tasks {
		if task.Target.EntryID != "" || task.State != "waiting_maintenance" {
			t.Fatalf("history routed to file executor: %+v", task)
		}
	}
	due, err := r.DueTasks(ctx, time.Now().Add(time.Hour), 20)
	if err != nil || len(due) != 0 {
		t.Fatal("history entered file/model pipeline before maintenance capability", err)
	}
}

func TestFailureIntakePruningPreservesCancellationAndDurableReferences(t *testing.T) {
	r, err := OpenRepository(pipelineDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	ctx := context.Background()
	scope := FailureScope{ConfigID: "config", MountID: "mount", ProfileID: "profile", IdentityHash: "identity"}
	p := intakeFixturePage(scope, 1)
	if _, err := r.AcceptFailurePage(ctx, scope, p, 20); err != nil {
		t.Fatal(err)
	}
	task := intakeTask(t, r, "entry-1")
	task.Capture = &model.AICapture{Sources: []model.AISource{{Body: []byte("private fixture body")}}}
	if task, err = r.SaveTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Cancel(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	if err := r.Prune(ctx, time.Now().Add(8*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	got, err := r.Task(ctx, task.ID)
	if err != nil || got.State != "canceled" || got.Capture != nil {
		t.Fatalf("pruning lost cancellation reference or retained full body: %+v, %v", got, err)
	}
	p.After, p.Through, p.Next = 1, 2, 2
	p.Items[0].Seq, p.Items[0].EvidenceHash = 2, "new-evidence"
	if _, err := r.AcceptFailurePage(ctx, scope, p, 20); err != nil {
		t.Fatalf("prune broke later discovery: %v", err)
	}
	if got, err := r.Task(ctx, task.ID); err != nil || got.State != "canceled" {
		t.Fatalf("later source fact revived cancellation: %+v, %v", got, err)
	}
}

func TestFailureIntakeConflictClassificationPreservesDiagnosticCause(t *testing.T) {
	r, err := OpenRepository(pipelineDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	scope := FailureScope{ConfigID: "config", MountID: "mount", ProfileID: "profile", IdentityHash: "identity"}
	p := intakeFixturePage(scope, 1)
	p.Items[0].Target.JobID, p.Items[0].Target.ConflictID = "", "conflict"
	p.Items[0].Failure.Cause = "overlapping_edits"
	if _, err := r.AcceptFailurePage(context.Background(), scope, p, 20); err != nil {
		t.Fatal(err)
	}
	task := intakeTask(t, r, "entry-1")
	rows, err := r.FailureInventory(context.Background(), scope)
	if err != nil || task.Failure != "conflict" || len(rows) != 1 || rows[0].Failure.Failure.Cause != "overlapping_edits" {
		t.Fatalf("lost merge routing or detailed cause: task=%s rows=%+v, %v", task.Failure, rows, err)
	}
}

type intakeCaptureWorker struct {
	pipelineWorker
	capture model.AICapture
}

func (w *intakeCaptureWorker) CaptureAI(context.Context, model.AITarget) (model.AICapture, error) {
	return w.capture, nil
}

func TestFailureIntakePipelineCaptureCannotReplaceCanonicalBudgetCycle(t *testing.T) {
	r, err := OpenRepository(pipelineDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	ctx := context.Background()
	scope := FailureScope{ConfigID: "config", MountID: "mount", ProfileID: "profile", IdentityHash: "identity"}
	if _, err := r.AcceptFailurePage(ctx, scope, intakeFixturePage(scope, 1), 20); err != nil {
		t.Fatal(err)
	}
	task := intakeTask(t, r, "entry-1")
	w := &intakeCaptureWorker{capture: model.AICapture{RemoteFresh: true, Expected: model.AIExpected{Target: task.Target}}}
	w.capture.Expected.Target.DiagnosticCycle = "worker-journal-cycle"
	s := config.DefaultAISettings()
	s.Mode, s.AllowedMounts = "auto", []model.MountID{"mount"}
	if _, err := r.ReserveCall(ctx, task.CycleID, "merge", s.Budgets, time.Now()); err != nil {
		t.Fatal(err)
	}
	p := Pipeline{Repository: r, Worker: w, Settings: func(context.Context) (config.AISettings, error) { return s, nil }}
	next, err := p.Process(ctx, task)
	if err != nil || next.CycleID != task.CycleID || next.State != "diagnosing" {
		t.Fatalf("worker capture replaced canonical budget identity: %s -> %s, %s, %v", task.CycleID, next.CycleID, next.State, err)
	}
}
