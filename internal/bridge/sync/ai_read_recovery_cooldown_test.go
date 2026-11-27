package syncer

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
	"github.com/rclone/rclone/lib/larkcli"
)

type aiReadRateLimitSource struct {
	*fixtureCloud
	reads   int
	limited bool
}

func (s *aiReadRateLimitSource) ObserveFile(ctx context.Context, token string) (ObservedFile, error) {
	s.reads++
	if s.limited {
		return ObservedFile{}, &larkcli.Error{Code: "rate_limited", RetryAfter: 10 * time.Minute}
	}
	return s.fixtureCloud.ObserveFile(ctx, token)
}

func TestAIReadRecoveryPersistsReadRetryAfterAcrossRestart(t *testing.T) {
	s, e, base, original := setup(t, model.KindFile)
	en, err := s.ObserveEntry(bg, store.Observation{Remote: "controlled-cooldown.bin", Kind: model.KindFile, Token: "controlled-read-token"})
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := e.observeFile(bg, en.Token)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.AdoptFileSnapshot(bg, en.ID, en.Generation, snapshot.ID); err != nil {
		t.Fatal(err)
	}
	_, job, err := s.Stage(bg, en.ID, nil, strings.NewReader("desired original bytes"))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.Prepare(bg, job.ID); err != nil {
		t.Fatal(err)
	}
	if err = s.PauseJob(bg, job.ID, model.StatusBlocked, "permission_denied"); err != nil {
		t.Fatal(err)
	}
	settings := directoryRecoverySettings(original.MountID)
	e.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }
	capture, err := e.CaptureAI(bg, model.AITarget{MountID: en.MountID, EntryID: en.ID, JobID: job.ID})
	if err != nil {
		t.Fatal(err)
	}
	source := &aiReadRateLimitSource{fixtureCloud: base, limited: true}
	e.source = phasedSource{source}
	now := time.Now().UTC()
	e.opt.Now = func() time.Time { return now }
	r := model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: capture.Expected, FailureCause: capture.Failure.Cause, Action: model.AIRecoveryAction{DescriptorID: "refresh_metadata", DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: en.ID}}}
	r.ActionHash = ai.RecoveryHash(r)
	_, _ = e.ExecuteAIRecovery(bg, r)
	if source.reads != 1 {
		t.Fatal("first original read attempt missing", source.reads)
	}
	for range 3 {
		if _, err = e.AIRecoveryReceipt(bg, r.ActionID); err == nil {
			t.Fatal("failed read became a receipt")
		}
	}
	if source.reads != 1 {
		t.Fatal("receipt polling bypassed source read Retry-After", source.reads)
	}
	scope, err := s.Scope(bg)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.Open(base.directory)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if err = reopened.BindScope(bg, scope); err != nil {
		t.Fatal(err)
	}
	e.store, e.deps.Store = reopened, reopened
	if _, err = e.AIRecoveryReceipt(bg, r.ActionID); err == nil || source.reads != 1 {
		t.Fatal("restart reset original read cooldown", err, source.reads)
	}
	now = now.Add(10*time.Minute + time.Second)
	source.limited = false
	proof, err := e.AIRecoveryReceipt(bg, r.ActionID)
	if err != nil || !ai.RecoveryReceiptMatches(r, proof) || source.reads != 2 || base.writes != 0 {
		t.Fatal("due original read did not resume once", err, source.reads, base.writes)
	}
}
