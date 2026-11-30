package syncer

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
)

func TestAIRecoveryObservesPartialWriteThenContinuesOriginalJob(t *testing.T) {
	for _, scenario := range []string{"complete", "corrupt_readback", "repaired_cache", "permission_revoked", "ai_disabled", "human_edit", "request_canceled"} {
		t.Run(scenario, func(t *testing.T) {
			s, e, cloud, en := setup(t, model.KindDocx)
			cloud.xml += `<p id="c">gamma three</p>`
			cloud.revision++
			if err := e.RefreshEntry(bg, en.ID); err != nil {
				t.Fatal(err)
			}
			en, _ = s.Entry(bg, en.ID)
			en = stageContent(t, s, en, "alpha changed\n\nbeta two\n\ngamma changed\n")
			jobs, err := s.Pending(bg)
			if err != nil || len(jobs) != 1 {
				t.Fatal(jobs, err)
			}
			job := jobs[0]
			settings := directoryRecoverySettings(en.MountID)
			e.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }
			cloud.loseResponse = true
			cloud.applyHook = func() { cloud.readErr = errors.New("controlled readback disconnected") }
			if err = e.SyncEntry(bg, en.ID); err == nil || cloud.writes != 1 {
				t.Fatal("fixture did not interrupt after original first mutation", err, cloud.writes)
			}
			cloud.readErr = nil
			capture, err := e.CaptureAI(bg, model.AITarget{MountID: en.MountID, EntryID: en.ID, JobID: job.ID})
			if err != nil {
				t.Fatal(err)
			}
			makeRequest := func(action string, expected model.AIExpected, cause string) model.AIRecoveryRequest {
				r := model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: expected, FailureCause: cause, Action: model.AIRecoveryAction{DescriptorID: action, DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: en.ID}}}
				r.ActionHash = ai.RecoveryHash(r)
				return r
			}
			unsafe := makeRequest("retry_not_dispatched", capture.Expected, capture.Failure.Cause)
			if result, err := e.ExecuteAIRecovery(bg, unsafe); result.Outcome == "pending" || result.Outcome == "completed" || cloud.writes != 1 {
				t.Fatal("unknown operation admitted another mutation", result, err, cloud.writes)
			}
			observe := makeRequest("observe_pending_operation", capture.Expected, capture.Failure.Cause)
			if result, err := e.ExecuteAIRecovery(bg, observe); err != nil || result.Outcome != "completed" || cloud.writes != 1 {
				t.Fatal("readonly observation failed or wrote", result, err, cloud.writes)
			}
			var corruptedSnapshot model.SnapshotID
			switch scenario {
			case "corrupt_readback", "repaired_cache":
				j, err := s.Journal(bg, job.ID)
				if err != nil {
					t.Fatal(err)
				}
				var result stepResult
				if json.Unmarshal(j.Results[0], &result) != nil || result.AfterSnapshot == "" {
					t.Fatal("missing controlled readback")
				}
				snapshot, err := s.Snapshot(bg, result.AfterSnapshot)
				if err != nil {
					t.Fatal(err)
				}
				if err = os.WriteFile(filepath.Join(cloud.directory, "blobs", string(snapshot.Markdown)), []byte("corrupt partial observation"), 0600); err != nil {
					t.Fatal(err)
				}
				corruptedSnapshot = snapshot.ID
				if _, err := s.VerifiedSnapshot(bg, corruptedSnapshot); err == nil {
					t.Fatal("fixture did not corrupt the actual snapshot bytes")
				}
				if scenario == "corrupt_readback" {
					cloud.readErr = errors.New("controlled remote unavailable during cache repair")
				}
			case "permission_revoked":
				cloud.deny = true
			case "ai_disabled":
				settings.Mode = "off"
			case "human_edit":
				if _, _, err = s.Stage(bg, en.ID, nil, strings.NewReader("new human version\n")); err != nil {
					t.Fatal(err)
				}
			}
			progress, err := e.AIRecoveryProgress(bg, observe.Expected)
			if scenario == "repaired_cache" {
				if _, err := s.VerifiedSnapshot(bg, corruptedSnapshot); err != nil {
					t.Fatal("fresh source read did not actually restore original immutable bytes", err)
				}
			}
			if scenario == "corrupt_readback" || scenario == "permission_revoked" || scenario == "ai_disabled" || scenario == "human_edit" {
				if progress.Done || progress.NextAction == "resume_dependency" || progress.NextAction == "retry_not_dispatched" || cloud.writes != 1 {
					t.Fatal("changed conditions authorized remaining mutation", progress, err, cloud.writes)
				}
				if scenario == "human_edit" && !progress.Stale {
					t.Fatal("new human generation was not protected", progress, err)
				}
				return
			}
			if err != nil || progress.Done || progress.Capture == nil {
				t.Fatal("partial observation replaced original F3", progress, err)
			}
			if progress.NextAction != "resume_dependency" && progress.NextAction != "retry_not_dispatched" {
				t.Fatal("verified original step still loops in observation", progress.NextAction)
			}
			resume := makeRequest(progress.NextAction, progress.Capture.Expected, progress.Capture.Failure.Cause)
			if scenario == "request_canceled" {
				if err = s.CancelAIRequest(bg, resume.ActionID); err != nil {
					t.Fatal(err)
				}
				if result, err := e.ExecuteAIRecovery(bg, resume); err == nil || result.Outcome == "pending" || result.Outcome == "completed" || cloud.writes != 1 {
					t.Fatal("canceled continuation was admitted", result, err, cloud.writes)
				}
				return
			}
			if result, err := e.ExecuteAIRecovery(bg, resume); err != nil || result.Outcome != "pending" {
				t.Fatal("verified partial job cannot automatically continue", result, err)
			}
			if _, err = e.AIRecoveryReceipt(bg, resume.ActionID); err == nil {
				t.Fatal("admission replaced final original readback")
			}
			if err = e.SyncEntry(bg, en.ID); err != nil {
				t.Fatal(err)
			}
			proof, err := e.AIRecoveryReceipt(bg, resume.ActionID)
			if err != nil || !ai.RecoveryReceiptMatches(resume, proof) {
				t.Fatal("original job did not acquire final proof", err)
			}
			progress, err = e.AIRecoveryProgress(bg, resume.Expected)
			if err != nil || !progress.Done {
				t.Fatal(progress, err)
			}
			if cloud.writes != 2 || !strings.Contains(cloud.xml, "gamma changed") {
				t.Fatal("first mutation replayed or remaining change lost", cloud.writes, cloud.xml)
			}
			finalJobs, err := s.Pending(bg)
			if err != nil || len(finalJobs) != 0 {
				t.Fatal("recovery created a second job", finalJobs, err)
			}
		})
	}

}
