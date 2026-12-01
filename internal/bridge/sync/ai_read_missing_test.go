package syncer

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
	"github.com/rclone/rclone/lib/larkcli"
)

func TestUndeliveredReadUsesCurrentOriginalJobProgressAndPreservesFullRequestAudit(t *testing.T) {
	for _, scenario := range []string{"document", "binary", "policy_changed"} {
		t.Run(scenario, func(t *testing.T) {
			f := newAIReadRecheckFixtureAdmission(t, scenario == "binary", false)
			f.source.readErr, f.source.failBinary = nil, false
			if scenario == "policy_changed" {
				f.settings.PolicyRevision++
			}
			if _, err := f.s.AIRecoveryIntent(bg, f.request.ActionID); !errors.Is(err, store.ErrNotFound) {
				t.Fatal("fixture delivered old read", err)
			}
			p := f.pipeline()
			next, err := p.Process(bg, f.task)
			if err != nil || next.State != "executing_recovery" || next.Recovery == nil || next.Recovery.Action.DescriptorID != "retry_not_dispatched" {
				t.Fatal("never-delivered read still stranded", next.State, err)
			}
			if next.OwnerKey != f.task.OwnerKey || next.CycleID != f.task.CycleID || next.EpisodeID != f.task.EpisodeID || next.CompletedRecovery != nil || len(next.Previous) != 1 || next.Previous[0].ActionID != f.request.ActionID || next.Previous[0].Outcome != "not_admitted" || len(next.Previous[0].EvidenceRefs) != 1 || f.source.writes != 0 {
				t.Fatal("missing-read transition lost original budget/audit or invented a write")
			}
			raw, err := f.repo.Artifact(bg, next.Previous[0].EvidenceRefs[0])
			if err != nil {
				t.Fatal("original request audit is not recoverable", err)
			}
			var archived model.AIRecoveryRequest
			if json.Unmarshal(raw, &archived) != nil || archived != f.request {
				t.Fatal("archived undelivered request was replaced")
			}
			next, err = f.repo.SaveTask(bg, next)
			if err != nil {
				t.Fatal(err)
			}
			next, err = p.Process(bg, next)
			if err != nil || next.State != "verifying_recovery" || f.source.writes != 0 {
				t.Fatal("original job not admitted once", next.State, err)
			}
			if err = f.e.SyncEntry(bg, f.task.Target.EntryID); err != nil {
				t.Fatal(err)
			}
			next, err = p.Process(bg, next)
			if err != nil || next.State != "completed" || next.CompletedRecovery == nil || f.source.writes != 1 {
				t.Fatal("missing original final F3 or repeated mutation", next.State, err, f.source.writes)
			}
			if _, err = f.s.AIRecoveryIntent(bg, f.request.ActionID); !errors.Is(err, store.ErrNotFound) {
				t.Fatal("old never-delivered read was retrospectively admitted", err)
			}
			if _, err = f.repo.ReserveCall(bg, f.task.CycleID, "diagnose", f.settings.Budgets, time.Now()); !errors.Is(err, ai.ErrBudget) {
				t.Fatal("missing-read recovery reset original model budget", err)
			}
		})
	}
}

func TestUndeliveredReadDoesNotBypassJobOrNewSourceCooldown(t *testing.T) {
	for _, scenario := range []string{"job_cooldown", "source_cooldown"} {
		t.Run(scenario, func(t *testing.T) {
			f := newAIReadRecheckFixtureAdmission(t, false, false)
			f.source.readErr = nil
			start := time.Now().UTC()
			deadline := start.Add(10 * time.Minute)
			if scenario == "job_cooldown" {
				if err := f.s.RecordJobOnlineFailure(bg, f.request.Expected.Target.JobID, model.OnlineFailure{SchemaVersion: 1, ID: uuid.NewString(), Cause: "rate_limited", Outcome: "not_dispatched", At: start, RetryAfterSeconds: 600}); err != nil {
					t.Fatal(err)
				}
				j, err := f.s.Journal(bg, f.request.Expected.Target.JobID)
				if err != nil || j.Online == nil {
					t.Fatal(err)
				}
				deadline = j.Online.NotBefore
			} else {
				f.source.readErr = &larkcli.Error{Code: "rate_limited", RetryAfter: 10 * time.Minute}
			}
			before := f.source.reads
			p := f.pipeline()
			next, err := p.Process(bg, f.task)
			if err != nil || next.Recovery == nil || *next.Recovery != f.request || next.NextAt.Before(deadline) || len(next.Previous) != 0 || next.CompletedRecovery != nil || f.source.writes != 0 {
				t.Fatal("missing read bypassed source Retry-After or dropped request", scenario, next.State, next.NextAt, deadline, err)
			}
			reads := f.source.reads - before
			if scenario == "job_cooldown" && reads != 0 || scenario == "source_cooldown" && reads != 1 {
				t.Fatal("unexpected source capture during original cooldown", scenario, reads)
			}
			next, err = f.repo.SaveTask(bg, next)
			if err != nil {
				t.Fatal(err)
			}
			if due, err := f.repo.DueTasks(bg, start.Add(time.Minute), 20); err != nil || len(due) != 0 {
				t.Fatal("stored original read deadline became early work", len(due), err)
			}
		})
	}
}

func TestAcceptedDocumentReadPersistsNewCooldownBeforeInputVersionRejection(t *testing.T) {
	f := newAIReadRecheckFixture(t)
	f.source.readErr = &larkcli.Error{Code: "rate_limited", RetryAfter: 10 * time.Minute}
	before := f.source.reads
	for range 3 {
		if _, err := f.e.AIRecoveryReceipt(bg, f.request.ActionID); err == nil {
			t.Fatal("rate-limited read invented completion")
		}
	}
	if f.source.reads-before != 1 {
		t.Fatal("read input rejection discarded new server backoff", f.source.reads-before)
	}
	scope, err := f.s.Scope(bg)
	if err != nil {
		t.Fatal(err)
	}
	if err = f.s.Close(); err != nil {
		t.Fatal(err)
	}
	f.s, err = store.Open(f.source.directory)
	if err != nil {
		t.Fatal(err)
	}
	defer f.s.Close()
	if err = f.s.BindScope(bg, scope); err != nil {
		t.Fatal(err)
	}
	f.e.store, f.e.deps.Store = f.s, f.s
	if _, err = f.e.AIRecoveryReceipt(bg, f.request.ActionID); err == nil || f.source.reads-before != 1 {
		t.Fatal("worker restart lost document read server deadline", err, f.source.reads-before)
	}
}
