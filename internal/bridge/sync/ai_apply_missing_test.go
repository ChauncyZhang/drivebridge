package syncer

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
)

func TestUndeliveredApplyRevalidatesCurrentPolicyWithoutNewModelOrBudget(t *testing.T) {
	for _, changed := range []bool{false, true} {
		t.Run(map[bool]string{false: "same_policy", true: "changed_policy"}[changed], func(t *testing.T) {
			e, en, original, source, settings := aiPlanFixture(t)
			defer e.store.Close()
			settings.LearnRules = false
			settings.Budgets.DailyCalls, settings.Budgets.CycleCalls = 1, 1
			capture, err := e.CaptureAI(bg, original.Expected.Target)
			if err != nil || capture.Expected != original.Expected {
				t.Fatal("original capture changed", err)
			}
			var local, remote model.AISource
			for _, s := range capture.Sources {
				if s.Ref == "local" {
					local = s
				}
				if s.Ref == "remote" {
					remote = s
				}
			}
			response := model.AIResponse{SchemaVersion: "1", Kind: "merge", Assessment: "repairable", Patches: []model.AIPatch{{Range: model.AISourceRange{SourceRef: "local", End: len(local.Body)}, BeforeSHA256: local.SHA256, Replacement: "alpha local and remote\n\nbeta two\n"}}, Decisions: []model.AIDecision{{HunkID: "paragraph-a", Choice: "combined", Reason: "preserve complementary edits", Sources: []model.AISourceRange{{SourceRef: "local", End: len(local.Body)}, {SourceRef: "remote", End: len(remote.Body)}}}}}
			repo, err := ai.OpenRepository(filepath.Join(source.directory, "controlled-missing-apply-manager"))
			if err != nil {
				t.Fatal(err)
			}
			defer repo.Close()
			task, err := repo.Enqueue(bg, capture.Expected.Target, "conflict", capture.Expected.InputHash)
			if err != nil {
				t.Fatal(err)
			}
			task.State, task.Capture, task.Apply, task.Response, task.CycleID = "verifying", &capture, &original, &response, "controlled-original-apply-cycle"
			if changed {
				task.State = "executing"
			}
			task, err = repo.SaveTask(bg, task)
			if err != nil {
				t.Fatal(err)
			}
			call, err := repo.ReserveCall(bg, task.CycleID, "merge", settings.Budgets, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			if err = repo.FinishCall(bg, call, ai.Usage{}, time.Now()); err != nil {
				t.Fatal(err)
			}
			if changed {
				settings.PolicyRevision++
			}
			p := ai.Pipeline{Repository: repo, Worker: admissionPipelineWorker{e}, Settings: func(context.Context) (config.AISettings, error) { return *settings, nil }}
			if changed {
				normalized, err := p.Process(bg, task)
				if err != nil || normalized.State != "verifying" || normalized.Apply == nil || *normalized.Apply != original || source.writes != 0 {
					t.Fatal("saved intent discarded before observation", normalized.State, err)
				}
				task, err = repo.SaveTask(bg, normalized)
				if err != nil {
					t.Fatal(err)
				}
			}
			next, err := p.Process(bg, task)
			if err != nil || next.State != "validating" || next.Apply != nil || next.Capture == nil || next.Capture.Expected.PolicyRevision != settings.PolicyRevision || next.Response == nil || len(next.Previous) != 1 || source.writes != 0 {
				t.Fatal("undelivered apply stranded instead of revalidated", next.State, err)
			}
			raw, err := repo.Artifact(bg, next.Previous[0].EvidenceRefs[0])
			var archived model.AIApplyRequest
			if err != nil || json.Unmarshal(raw, &archived) != nil || archived != original || next.Previous[0].ActionID != original.RequestID || next.Previous[0].Outcome != "not_admitted" {
				t.Fatal("full original apply audit lost", err)
			}
			for _, phase := range []string{"executing", "verifying"} {
				next, err = repo.SaveTask(bg, next)
				if err != nil {
					t.Fatal(err)
				}
				next, err = p.Process(bg, next)
				if err != nil || next.State != phase || source.writes != 0 {
					t.Fatal("candidate revalidation/admission failed", phase, next.State, err)
				}
			}
			if err = e.SyncEntry(bg, en.ID); err != nil {
				t.Fatal(err)
			}
			next, err = p.Process(bg, next)
			if err != nil || next.State != "learning" || next.Completed == nil || next.Apply.RequestID == original.RequestID || source.writes != 1 || next.OwnerKey != task.OwnerKey || next.CycleID != task.CycleID {
				t.Fatal("original repair did not finish once with original budget", next.State, err, source.writes)
			}
			if _, err := e.store.AIReceipt(bg, original.RequestID); !errors.Is(err, store.ErrNotFound) {
				t.Fatal("old undelivered apply was retrospectively admitted", err)
			}
			if _, err = repo.ReserveCall(bg, task.CycleID, "merge", settings.Budgets, time.Now()); !errors.Is(err, ai.ErrBudget) {
				t.Fatal("apply continuation reset exhausted original budget", err)
			}
		})
	}
}
