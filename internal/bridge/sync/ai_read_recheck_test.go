package syncer

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
)

type aiReadRecheckFixture struct {
	s        *store.Store
	e        *Engine
	source   *aiReadRecheckSource
	repo     *ai.Repository
	task     ai.Task
	request  model.AIRecoveryRequest
	settings config.AISettings
	scope    ai.FailureScope
}

type aiReadRecheckSource struct {
	*aiReadCrashSource
	failBinary bool
}

func (s *aiReadRecheckSource) ObserveFile(ctx context.Context, token string) (ObservedFile, error) {
	if s.failBinary {
		s.reads++
		return ObservedFile{}, errors.New("controlled original file temporarily unreadable")
	}
	return s.aiReadCrashSource.ObserveFile(ctx, token)
}

func newAIReadRecheckFixture(t *testing.T) *aiReadRecheckFixture {
	return newAIReadRecheckFixtureKind(t, false)
}

func newAIReadRecheckFixtureKind(t *testing.T, binary bool) *aiReadRecheckFixture {
	return newAIReadRecheckFixtureAdmission(t, binary, true)
}

func newAIReadRecheckFixtureAdmission(t *testing.T, binary, accepted bool) *aiReadRecheckFixture {
	t.Helper()
	s, e, base, en := setup(t, model.KindDocx)
	if binary {
		var err error
		en, err = s.ObserveEntry(bg, store.Observation{Remote: "controlled-recheck.bin", Kind: model.KindFile, Token: "controlled-binary"})
		if err != nil {
			t.Fatal(err)
		}
		sn, err := e.observeFile(bg, en.Token)
		if err != nil {
			t.Fatal(err)
		}
		en, err = s.AdoptFileSnapshot(bg, en.ID, en.Generation, sn.ID)
		if err != nil {
			t.Fatal(err)
		}
	}
	_, job, err := s.Stage(bg, en.ID, nil, strings.NewReader("alpha recovered\n\nbeta two\n"))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.Prepare(bg, job.ID); err != nil {
		t.Fatal(err)
	}
	if err = s.PauseJob(bg, job.ID, model.StatusBlocked, "permission_denied"); err != nil {
		t.Fatal(err)
	}
	f := &aiReadRecheckFixture{s: s, e: e, settings: directoryRecoverySettings(en.MountID)}
	f.settings.LearnRules = false
	f.settings.Budgets.DailyCalls, f.settings.Budgets.CycleCalls = 1, 1
	e.deps.AISettings = func(context.Context) (config.AISettings, error) { return f.settings, nil }
	f.source = &aiReadRecheckSource{aiReadCrashSource: &aiReadCrashSource{fixtureCloud: base}, failBinary: binary}
	base.readErr = errors.New("controlled original document temporarily unreadable")
	e.source = phasedSource{f.source}
	// Keep the persisted fallback read deadline in the past for the positive
	// continuation fixtures. Explicit future-cooldown cases override this.
	e.opt.Now = func() time.Time { return time.Now().Add(-time.Minute) }
	page, err := s.AIFailuresPage(bg, model.AIFailurePageRequest{MountID: en.MountID, Limit: 100})
	if err != nil || len(page.Items) != 1 {
		t.Fatal("original failure fixture missing", err, len(page.Items))
	}
	capture, err := e.CaptureAI(bg, page.Items[0].Target)
	if err != nil || capture.RemoteFresh {
		t.Fatal("unreadable fixture not established", err)
	}
	r := model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: capture.Expected, FailureCause: capture.Failure.Cause, Action: model.AIRecoveryAction{DescriptorID: "refresh_document", DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: en.ID}}}
	if binary {
		r.Action.DescriptorID = "refresh_metadata"
	}
	r.ActionHash = ai.RecoveryHash(r)
	if accepted {
		if result, err := e.ExecuteAIRecovery(bg, r); err != nil && !binary || result.Outcome != "unknown" {
			t.Fatal("pending original read fixture missing", result, err)
		}
	}
	e.opt.Now = time.Now
	f.request = r
	f.repo, err = ai.OpenRepository(filepath.Join(base.directory, "controlled-read-manager"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.repo.Close() })
	page, err = s.AIFailuresPage(bg, model.AIFailurePageRequest{MountID: en.MountID, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	scope, err := s.Scope(bg)
	if err != nil {
		t.Fatal(err)
	}
	f.scope = ai.FailureScope{ConfigID: "controlled-read-config", MountID: scope.MountID, ProfileID: scope.ProfileID, IdentityHash: scope.IdentityHash}
	if _, err = f.repo.AcceptFailurePage(bg, f.scope, page, 20); err != nil {
		t.Fatal(err)
	}
	tasks, err := f.repo.Tasks(bg)
	if err != nil || len(tasks) != 1 {
		t.Fatal("canonical task missing", err, len(tasks))
	}
	f.task = tasks[0]
	f.task.State, f.task.Capture, f.task.Recovery = "verifying_recovery", &capture, &f.request
	f.task.VerifyUntil = time.Now().Add(-time.Minute)
	f.task, err = f.repo.SaveTask(bg, f.task)
	if err != nil {
		t.Fatal(err)
	}
	call, err := f.repo.ReserveCall(bg, f.task.CycleID, "diagnose", f.settings.Budgets, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err = f.repo.FinishCall(bg, call, ai.Usage{}, time.Now()); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *aiReadRecheckFixture) pipeline() ai.Pipeline {
	return ai.Pipeline{Repository: f.repo, Worker: admissionPipelineWorker{f.e}, Settings: func(context.Context) (config.AISettings, error) { return f.settings, nil }}
}

func TestPendingReadRevalidatesChangedConditionsWithoutLosingOriginalCycle(t *testing.T) {
	for _, scenario := range []string{"source_recovered", "policy_changed", "binary_policy_changed", "policy_changed_parked_restart"} {
		t.Run(scenario, func(t *testing.T) {
			f := newAIReadRecheckFixtureKind(t, scenario == "binary_policy_changed")
			f.source.readErr = nil
			f.source.failBinary = false
			if scenario != "source_recovered" {
				f.settings.PolicyRevision++
			}
			if scenario == "policy_changed_parked_restart" {
				f.task.State = "waiting_condition"
				f.task.Wait = &ai.WaitState{Reason: ai.WaitObservation, Condition: ai.ResumeCondition{Event: "receipt_observation"}, TaskID: f.task.ID, CycleID: f.task.CycleID, OwnerKey: f.task.OwnerKey, EpisodeID: f.task.EpisodeID, Target: f.task.Target, Expected: f.request.Expected, ResumeState: "verifying_recovery", Since: time.Now().Add(-time.Minute)}
				var err error
				f.task, err = f.repo.SaveTask(bg, f.task)
				if err != nil {
					t.Fatal(err)
				}
				if err = f.repo.Close(); err != nil {
					t.Fatal(err)
				}
				f.repo, err = ai.OpenRepository(filepath.Join(f.source.directory, "controlled-read-manager"))
				if err != nil {
					t.Fatal(err)
				}
				before := f.source.reads
				candidates, err := f.repo.ObservationCandidates(bg, f.scope, time.Now(), 8)
				if err != nil || len(candidates) != 1 {
					t.Fatal("parked original request lost across restart", err, len(candidates))
				}
				ids, err := f.repo.WakeEligible(bg, ai.WakeEvent{Scope: f.scope, TaskID: f.task.ID, TaskRevision: f.task.Revision, OwnerKey: f.task.OwnerKey, Kind: "receipt_observation", MountRunning: true, Mode: f.settings.Mode, PolicyRevision: f.settings.PolicyRevision, Budgets: f.settings.Budgets}, time.Now())
				if err != nil || len(ids) != 1 || f.source.reads != before {
					t.Fatal("passive wake required budget or performed content reads", ids, err)
				}
				f.task, err = f.repo.Task(bg, f.task.ID)
				if err != nil || f.task.State != "verifying_recovery" {
					t.Fatal("passive wake lost original phase", f.task.State, err)
				}
			}
			p := f.pipeline()
			next, err := p.Process(bg, f.task)
			if err != nil || next.State != "executing_recovery" || next.Recovery == nil || next.Recovery.Action.DescriptorID != "retry_not_dispatched" {
				observation, recheckErr := f.e.RecheckAIReadRecovery(bg, f.request)
				t.Logf("controlled recheck error=%v retry=%v oldTarget=%+v taskTarget=%+v", recheckErr, observation.RetryAt, f.request.Expected.Target, f.task.Target)
				if observation.Progress != nil {
					t.Logf("controlled progress done=%v stale=%v kind=%v next=%v capture=%v", observation.Progress.Done, observation.Progress.Stale, observation.Progress.PlanKind, observation.Progress.NextAction, observation.Progress.Capture != nil)
					if observation.Progress.Capture != nil {
						t.Logf("controlled fresh expected=%+v oldExpected=%+v", observation.Progress.Capture.Expected, f.request.Expected)
					}
				}
				t.Fatal("healed original read still requires manual intervention", next.State, err)
			}
			if next.CycleID != f.task.CycleID || next.OwnerKey != f.task.OwnerKey || next.EpisodeID != f.task.EpisodeID || next.CompletedRecovery != nil || len(next.RecoveryHistory) != 0 || len(next.Previous) != 1 || next.Previous[0].ActionID != f.request.ActionID || next.Previous[0].Outcome != "observation_superseded" || f.source.writes != 0 {
				t.Fatal("revalidation replaced original budget/history or invented read completion")
			}
			if next.Recovery.Expected.PolicyRevision != f.settings.PolicyRevision || next.Recovery.Expected.Target.JobID != f.request.Expected.Target.JobID {
				t.Fatal("fresh original-job authorization missing")
			}
			next, err = f.repo.SaveTask(bg, next)
			if err != nil {
				t.Fatal(err)
			}
			next, err = p.Process(bg, next)
			if err != nil || next.State != "verifying_recovery" || f.source.writes != 0 {
				t.Fatal("original job was not admitted", next.State, err)
			}
			if err = f.e.SyncEntry(bg, f.task.Target.EntryID); err != nil {
				t.Fatal(err)
			}
			next, err = p.Process(bg, next)
			content := f.source.xml
			if scenario == "binary_policy_changed" {
				content = string(f.source.file)
			}
			if err != nil || next.State != "completed" || next.CompletedRecovery == nil || f.source.writes != 1 || !strings.Contains(content, "alpha recovered") {
				t.Fatal("revalidated original job lacks independent final proof", next.State, err, f.source.writes)
			}
			if intent, err := f.s.AIRecoveryIntent(bg, f.request.ActionID); err != nil || intent != f.request {
				t.Fatal("old read intent overwritten", err)
			}
			if _, err = f.s.AIRecoveryReceipt(bg, f.request.ActionID); err == nil {
				t.Fatal("superseded read fabricated a completion receipt")
			}
			if _, err = f.repo.ReserveCall(bg, f.task.CycleID, "diagnose", f.settings.Budgets, time.Now()); !errors.Is(err, ai.ErrBudget) {
				t.Fatal("revalidation reset exhausted original budget", err)
			}
		})
	}
}

func TestPendingReadRecheckHonorsCurrentAuthorizationAndPersistedCooldown(t *testing.T) {
	for _, scenario := range []string{"off", "review", "revoked_mount", "worker_canceled", "manager_canceled", "new_save", "identity_changed", "read_cooldown", "longer_job_cooldown", "unchanged_source"} {
		t.Run(scenario, func(t *testing.T) {
			f := newAIReadRecheckFixture(t)
			f.source.readErr = nil
			deadline := time.Now().Add(10 * time.Minute).UTC()
			switch scenario {
			case "off":
				f.settings.Mode = "off"
			case "review":
				f.settings.Mode = "review"
			case "revoked_mount":
				f.settings.AllowedMounts = nil
			case "worker_canceled":
				if err := f.s.CancelAIRequest(bg, f.request.ActionID); err != nil {
					t.Fatal(err)
				}
			case "manager_canceled":
				f.e.deps.AIRequestAllowed = func(context.Context, string) error { return model.ErrVersionChanged }
			case "new_save":
				if _, _, err := f.s.Stage(bg, f.task.Target.EntryID, nil, strings.NewReader("new human save\n")); err != nil {
					t.Fatal(err)
				}
			case "identity_changed":
				f.e.deps.CheckIdentity = func(context.Context) error { return model.ErrIdentityChanged }
			case "read_cooldown", "longer_job_cooldown":
				f.settings.PolicyRevision++
				if err := f.s.FinishAIRecovery(bg, f.request.ActionID, model.AIActionResult{ActionID: f.request.ActionID, Outcome: "unknown", RetryAt: deadline}, nil); err != nil {
					t.Fatal(err)
				}
				if scenario == "longer_job_cooldown" {
					at := time.Now().UTC()
					if err := f.s.RecordJobOnlineFailure(bg, f.request.Expected.Target.JobID, model.OnlineFailure{SchemaVersion: 1, ID: uuid.NewString(), Cause: "rate_limited", Outcome: "not_dispatched", At: at, RetryAfterSeconds: 720}); err != nil {
						t.Fatal(err)
					}
					journal, err := f.s.Journal(bg, f.request.Expected.Target.JobID)
					if err != nil || journal.Online == nil || journal.Online.NotBefore.Before(at.Add(12*time.Minute)) {
						t.Fatal("persisted source backoff missing", err)
					}
					deadline = journal.Online.NotBefore
				}
			case "unchanged_source":
				f.source.readErr = errors.New("controlled original document temporarily unreadable")
			}
			before := f.source.reads
			p := f.pipeline()
			next, err := p.Process(bg, f.task)
			if err != nil || next.Recovery == nil || *next.Recovery != f.request || next.CycleID != f.task.CycleID || next.OwnerKey != f.task.OwnerKey || len(next.Previous) != 0 || next.CompletedRecovery != nil || f.source.writes != 0 {
				t.Fatal("unready recheck advanced or replaced original action", next.State, err)
			}
			if scenario == "new_save" {
				if next.State != "stale" {
					t.Fatal("new generation was not protected", next.State)
				}
			} else if next.State != "waiting_condition" && next.State != "verifying_recovery" {
				t.Fatal("unready observation started active work", scenario, next.State)
			}
			if scenario != "unchanged_source" && f.source.reads != before {
				t.Fatal("source read after disable/cancel/identity/cooldown", scenario, f.source.reads-before)
			}
			if scenario == "read_cooldown" || scenario == "longer_job_cooldown" {
				if !next.NextAt.Equal(deadline) {
					t.Fatal("recheck bypassed original persisted Retry-After", next.NextAt, deadline)
				}
			}
		})
	}
}
