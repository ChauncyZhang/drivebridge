package ai

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
)

type observedCreationMismatch struct {
	*pipelineWorker
	capture model.AICapture
}

func (w observedCreationMismatch) CaptureAI(context.Context, model.AITarget) (model.AICapture, error) {
	return w.capture, nil
}

func TestUnprovenCreationContentMismatchWaitsWithoutChargingModel(t *testing.T) {
	for _, phase := range []string{"queued", "diagnosing", "recovering"} {
		t.Run(phase, func(t *testing.T) {
			ctx := t.Context()
			repo, err := OpenRepository(pipelineDir(t))
			if err != nil {
				t.Fatal(err)
			}
			defer repo.Close()
			tgt := model.AITarget{Type: "file_entry", MountID: "mount", ProfileID: "profile", EntryID: "entry", JobID: "original-create"}
			worker := observedCreationMismatch{pipelineWorker: &pipelineWorker{}, capture: model.AICapture{
				Expected: model.AIExpected{Target: tgt, InputHash: "original", Generation: 1}, Kind: model.KindFile,
				Failure: model.OnlineFailure{Cause: "content_mismatch", Operation: "create", Phase: "readback", Outcome: "dispatched_unconfirmed"},
			}}
			s := config.DefaultAISettings()
			s.Mode, s.AllowedMounts = "auto", []model.MountID{tgt.MountID}
			modelClient := &pipelineModel{}
			probes := 0
			p := Pipeline{Repository: repo, Worker: worker, Model: modelClient, Settings: func(context.Context) (config.AISettings, error) { return s, nil },
				Ready: func(context.Context, config.AISettings, string) error { probes++; return nil }}
			task := Task{ID: "task", Target: tgt, State: phase, CycleID: "cycle", OwnerKey: "owner", EpisodeID: "episode", Capture: &worker.capture}
			got, err := p.Process(ctx, task)
			if err != nil || got.State != "waiting_condition" || got.Wait == nil || got.Wait.Reason != WaitObservation ||
				got.Wait.Condition.Event != "capture_changed" || got.Wait.Condition.Epoch != CaptureEpoch(worker.capture) ||
				got.CycleID != task.CycleID || got.Recovery != nil || got.Apply != nil || got.Summary == "" {
				t.Fatal("known mismatch did not wait for different evidence", got.State, got.Wait, err)
			}
			usage, err := repo.BudgetUsage(ctx, s.Budgets.DailyCalls, time.Now())
			if err != nil || modelClient.calls != 0 || probes != 0 || usage.Used != 0 {
				t.Fatal("known mismatch spent a model call or probe", modelClient.calls, probes, usage.Used, err)
			}
		})
	}
}

type pipelineWorker struct {
	captureErr  error
	validateErr error
	applies     int
	complete    bool
}

func (w *pipelineWorker) CaptureAI(context.Context, model.AITarget) (model.AICapture, error) {
	if w.captureErr != nil {
		return model.AICapture{}, w.captureErr
	}
	return model.AICapture{RemoteFresh: true}, nil
}
func (w *pipelineWorker) ValidateAI(_ context.Context, r model.AIPlanRequest) (model.AIValidation, error) {
	if w.validateErr != nil {
		err := w.validateErr
		w.validateErr = nil
		return model.AIValidation{}, err
	}
	return model.AIValidation{ID: "validation", CandidateHash: "candidate", Expected: r.Expected, Valid: true}, nil
}

func TestAIPipelineAutomaticallyReplansStaleAndRejectedCandidates(t *testing.T) {
	for _, problem := range []error{model.ErrVersionChanged, ErrInvalidProposal} {
		t.Run(problem.Error(), func(t *testing.T) {
			ctx := context.Background()
			r, err := OpenRepository(pipelineDir(t))
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			settings := config.DefaultAISettings()
			settings.Mode = "auto"
			settings.AllowedMounts = []model.MountID{"mount"}
			worker := &pipelineWorker{validateErr: problem}
			p := Pipeline{Repository: r, Worker: worker, Model: &pipelineModel{}, Settings: func(context.Context) (config.AISettings, error) { return settings, nil }}
			task := Task{State: "validating", Target: model.AITarget{MountID: "mount"}, CycleID: "fixed-cycle", Capture: &model.AICapture{}, Response: &model.AIResponse{Kind: "merge"}}
			next, err := p.Process(ctx, task)
			if err != nil || terminal(next.State) || next.CycleID != task.CycleID || worker.applies != 0 {
				t.Fatal("routine refresh/rebuild required human interaction", next.State, err)
			}
		})
	}
}
func (w *pipelineWorker) ApplyAI(_ context.Context, r model.AIApplyRequest) (model.AIApplyReceipt, error) {
	w.applies++
	return model.AIApplyReceipt{RequestID: r.RequestID}, nil
}
func (w *pipelineWorker) CompletedAI(context.Context, model.MountID, string) (model.AICompletedRepair, error) {
	if !w.complete {
		return model.AICompletedRepair{}, model.ErrUnknownResult
	}
	return model.AICompletedRepair{FinalSnapshot: "confirmed"}, nil
}

type pipelineModel struct{ calls int }

func (m *pipelineModel) Decide(_ context.Context, r DecisionRequest) (model.AIResponse, Usage, error) {
	m.calls++
	return model.AIResponse{Kind: r.Kind, Assessment: "repairable"}, Usage{}, nil
}

func TestAIPipelinePersistsIntentBeforeApply(t *testing.T) {
	ctx := context.Background()
	repo, err := OpenRepository(pipelineDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	target := model.AITarget{MountID: "mount", EntryID: "entry"}
	task, err := repo.Enqueue(ctx, target, "conflict", "input")
	if err != nil {
		t.Fatal(err)
	}
	s := config.DefaultAISettings()
	s.Mode = "auto"
	s.AllowedMounts = []model.MountID{"mount"}
	w := &pipelineWorker{}
	m := &pipelineModel{}
	p := Pipeline{Repository: repo, Worker: w, Model: m, Settings: func(context.Context) (config.AISettings, error) { return s, nil }}
	for i := 0; i < 12; i++ {
		task.NextAt = task.NextAt.Add(-1000000000000)
		next, err := p.Process(ctx, task)
		if err != nil {
			t.Fatal(err)
		}
		task, err = repo.SaveTask(ctx, next)
		if err != nil {
			t.Fatal(err)
		}
		if task.State == "executing" {
			break
		}
	}
	if task.Apply == nil || task.Apply.RequestID == "" || w.applies != 0 {
		t.Fatalf("intent not persisted before mutation: %+v calls=%d", task.Apply, w.applies)
	}
	next, err := p.Process(ctx, task)
	if err != nil {
		t.Fatal(err)
	}
	task, err = repo.SaveTask(ctx, next)
	if err != nil {
		t.Fatal(err)
	}
	if w.applies != 1 || task.State != "verifying" {
		t.Fatalf("apply=%d state=%s", w.applies, task.State)
	}
	next, err = p.Process(ctx, task)
	if err != nil || next.State == "completed" {
		t.Fatal("unknown readback completed", err)
	}
	w.complete = true
	next, err = p.Process(ctx, task)
	if err != nil || next.State != "learning" {
		t.Fatal(next.State, err)
	}
	if m.calls != 2 {
		t.Fatalf("model calls=%d", m.calls)
	}
}

func TestAIPipelineDiagnoseNeverMutates(t *testing.T) {
	ctx := context.Background()
	repo, err := OpenRepository(pipelineDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	s := config.DefaultAISettings()
	s.Mode = "diagnose"
	s.AllowedMounts = []model.MountID{"mount"}
	w := &pipelineWorker{}
	m := &pipelineModel{}
	p := Pipeline{Repository: repo, Worker: w, Model: m, Settings: func(context.Context) (config.AISettings, error) { return s, nil }}
	task, _ := repo.Enqueue(ctx, model.AITarget{MountID: "mount"}, "conflict", "x")
	for i := 0; i < 5 && !terminal(task.State); i++ {
		next, err := p.Process(ctx, task)
		if err != nil {
			t.Fatal(err)
		}
		task, err = repo.SaveTask(ctx, next)
		if err != nil {
			t.Fatal(err)
		}
	}
	if task.State != "completed" || w.applies != 0 || m.calls != 1 {
		t.Fatal(task.State, w.applies, m.calls)
	}
}

func pipelineDir(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(root, "ai")
}

func TestAIPolicyChangedDuringProbePreventsDocumentDispatch(t *testing.T) {
	repo, err := OpenRepository(pipelineDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	s := config.DefaultAISettings()
	s.Mode = "auto"
	s.AllowedMounts = []model.MountID{"mount"}
	m := &pipelineModel{}
	p := Pipeline{Repository: repo, Worker: &pipelineWorker{}, Model: m, Settings: func(context.Context) (config.AISettings, error) { return s, nil }, Ready: func(context.Context, config.AISettings, string) error { s.Mode = "off"; s.PolicyRevision++; return nil }}
	task := Task{State: "diagnosing", Target: model.AITarget{MountID: "mount"}, CycleID: "cycle", Capture: &model.AICapture{}}
	_, _ = p.Process(context.Background(), task)
	if m.calls != 0 {
		t.Fatal("document dispatched after probe-time revocation")
	}
}

func TestAIWorkerOutageRemainsResumableAndOffReconcilesReceipt(t *testing.T) {
	repo, err := OpenRepository(pipelineDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	s := config.DefaultAISettings()
	s.Mode = "auto"
	s.AllowedMounts = []model.MountID{"mount"}
	w := &pipelineWorker{captureErr: errors.New("worker offline")}
	p := Pipeline{Repository: repo, Worker: w, Model: &pipelineModel{}, Settings: func(context.Context) (config.AISettings, error) { return s, nil }}
	task := Task{State: "queued", Target: model.AITarget{MountID: "mount"}, CycleID: "cycle"}
	for i := 0; i < 4; i++ {
		task, err = p.Process(context.Background(), task)
		if err != nil || terminal(task.State) {
			t.Fatal("temporary worker outage terminal", task.State, err)
		}
	}
	w.captureErr = nil
	for i := 0; i < 3 && task.State != "diagnosing"; i++ {
		task, err = p.Process(context.Background(), task)
	}
	if task.State != "diagnosing" {
		t.Fatal("worker return did not resume", task.State, err)
	}
	s.Mode = "off"
	w.complete = true
	task = Task{State: "verifying", Target: model.AITarget{MountID: "mount"}, Apply: &model.AIApplyRequest{RequestID: "accepted"}, Receipt: &model.AIApplyReceipt{RequestID: "accepted"}}
	task, err = p.Process(context.Background(), task)
	if err != nil || task.Completed == nil {
		t.Fatal("off discarded accepted receipt", task.State, err)
	}
}

func TestAICancelAcceptedRequestStillReconcilesItsReceipt(t *testing.T) {
	ctx := context.Background()
	r, err := OpenRepository(pipelineDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	task, err := r.Enqueue(ctx, model.AITarget{MountID: "mount", EntryID: "entry"}, "conflict", "input")
	if err != nil {
		t.Fatal(err)
	}
	task.State = "executing"
	task.Apply = &model.AIApplyRequest{RequestID: "accepted"}
	task, err = r.SaveTask(ctx, task)
	if err != nil {
		t.Fatal(err)
	}
	task, err = r.Cancel(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	settings := config.DefaultAISettings()
	p := Pipeline{Repository: r, Worker: &pipelineWorker{complete: true}, Settings: func(context.Context) (config.AISettings, error) { return settings, nil }}
	task, err = p.Process(ctx, task)
	if err != nil || task.Completed == nil || task.State == "canceled" {
		t.Fatal("accepted request lost reconciliation after cancellation", task.State, err)
	}
}

func TestModelTimeoutRetriesOnceWithoutRetryingUserCancel(t *testing.T) {
	p := Pipeline{}
	first, err := p.modelError(Task{State: "diagnosing"}, &Error{Code: "request_timeout"})
	if err != nil || first.State != "diagnosing" || first.Failures != 1 || first.NextAt.IsZero() {
		t.Fatal("timeout did not retain one bounded retry", first, err)
	}
	second, err := p.modelError(first, &Error{Code: "request_timeout"})
	if err != nil || second.State != "stopped" {
		t.Fatal("timeout retried without bound", second, err)
	}
	canceled, err := p.modelError(Task{State: "diagnosing"}, &Error{Code: "canceled"})
	if err != nil || canceled.State != "stopped" {
		t.Fatal("explicit cancel was retried", canceled, err)
	}
}

type learnedCreatePipelineWorker struct {
	pipelineWorker
	capture model.AICapture
}

func (w *learnedCreatePipelineWorker) CaptureAI(context.Context, model.AITarget) (model.AICapture, error) {
	return w.capture, nil
}

func TestLearnedCreateFormatUsesNormalValidationWithoutModel(t *testing.T) {
	ctx := context.Background()
	repo, err := OpenRepository(pipelineDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	target := model.AITarget{MountID: "mount", EntryID: "entry"}
	s := config.DefaultAISettings()
	s.Mode, s.AllowedMounts = "auto", []model.MountID{target.MountID}
	const original = "3. First\n\n   ```text\n   exact\n   ```\n\n   Continued.\n3. Next\n"
	const repaired = "3. First\n\n   ```text\n   exact\n   ```\n\nContinued.\n\n4. Next\n"
	w := &learnedCreatePipelineWorker{capture: model.AICapture{
		PreCreate: true, CreateFormatRuleID: "published",
		Expected: model.AIExpected{Target: target},
		Failure:  model.OnlineFailure{Cause: "unsupported_content", Outcome: "not_dispatched"},
		Sources:  []model.AISource{{Ref: "local", Complete: true, Body: []byte(original), SHA256: hashBytes([]byte(original))}},
	}}
	m := &pipelineModel{}
	p := Pipeline{Repository: repo, Worker: w, Model: m, Settings: func(context.Context) (config.AISettings, error) { return s, nil }}
	task, err := repo.Enqueue(ctx, target, "unsupported_content", "input")
	if err != nil {
		t.Fatal(err)
	}
	next, err := p.Process(ctx, task)
	if err != nil || next.State != "validating" || next.Response == nil || len(next.Response.Patches) != 1 ||
		next.Response.Patches[0].Replacement != repaired || m.calls != 0 || w.applies != 0 {
		t.Fatal("confirmed creation rule did not produce a bounded local plan", next.State, m.calls, w.applies, err)
	}
	checked, err := p.Process(ctx, next)
	if err != nil || checked.State != "executing" || checked.Apply == nil || m.calls != 0 || w.applies != 0 {
		t.Fatal("creation rule bypassed normal validation or invoked a model", checked.State, m.calls, w.applies, err)
	}
	w.capture.PreCreate = false
	existing, err := p.Process(ctx, task)
	if err != nil || existing.State != "diagnosing" || existing.Response != nil || m.calls != 0 || w.applies != 0 {
		t.Fatal("creation rule reached an existing document", existing.State, err)
	}
}
