package ai

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
)

type pipelineWorker struct {
	validateErr error
	applies     int
	complete    bool
}

func (w *pipelineWorker) CaptureAI(context.Context, model.AITarget) (model.AICapture, error) {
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
