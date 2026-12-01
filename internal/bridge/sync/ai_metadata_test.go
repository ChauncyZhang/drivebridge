package syncer

import (
	"bytes"
	"context"
	"errors"
	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
	"testing"
)

func TestAINamespaceUnknownIsDiagnosedWithoutReplay(t *testing.T) {
	s, e, c, en := setup(t, model.KindFile)
	defer s.Close()
	settings := config.DefaultAISettings()
	settings.Mode = "auto"
	settings.PolicyRevision = 1
	settings.AllowedMounts = []model.MountID{en.MountID}
	e.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }
	source := &namespaceRecoveryCloud{fixtureCloud: c, keepDeleted: true}
	e.source = phasedSource{source}
	op, _ := finishRecoveryNamespace(t, s, model.NamespaceOp{Kind: "delete", Src: en.Remote})
	if err := e.syncNamespace(bg); !errors.Is(err, model.ErrUnknownResult) {
		t.Fatal(err)
	}
	capture, err := e.CaptureAI(bg, model.AITarget{MountID: en.MountID, EntryID: en.ID, NamespaceID: op.ID})
	if err != nil {
		t.Fatal(err)
	}
	if capture.RecoveryDomain != "namespace" || capture.Failure.Outcome != "dispatched_unconfirmed" || c.deletes != 1 {
		t.Fatal(capture, c.deletes)
	}
	req := model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: capture.Expected, FailureCause: capture.Failure.Cause, Action: model.AIRecoveryAction{DescriptorID: "retry_not_dispatched", DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: en.ID}}}
	req.ActionHash = ai.RecoveryHash(req)
	if _, err = e.ExecuteAIRecovery(bg, req); err == nil || c.deletes != 1 {
		t.Fatal("namespace unknown was replayed", err, c.deletes)
	}
}
func TestAIBinaryUnknownObservationUsesWholeFileHashWithoutModelBody(t *testing.T) {
	s, e, source, original := setup(t, model.KindFile)
	defer s.Close()
	entry, err := s.ObserveEntry(bg, store.Observation{Remote: "data.bin", Kind: model.KindFile, Token: "binary-resource"})
	if err != nil {
		t.Fatal(err)
	}
	source.file = []byte{0, 255, 1}
	snapshot, err := e.observeFile(bg, entry.Token)
	if err != nil {
		t.Fatal(err)
	}
	entry, err = s.AdoptFileSnapshot(bg, entry.ID, entry.Generation, snapshot.ID)
	if err != nil {
		t.Fatal(err)
	}
	desired := []byte{0, 255, 2}
	_, job, err := s.Stage(bg, entry.ID, nil, bytes.NewReader(desired))
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = s.Prepare(bg, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.RecordPlan(bg, job.ID, nil, job.Local); err != nil {
		t.Fatal(err)
	}
	if err = s.MarkUnknown(bg, job.ID); err != nil {
		t.Fatal(err)
	}
	settings := config.DefaultAISettings()
	settings.Mode = "auto"
	settings.PolicyRevision = 1
	settings.AllowedMounts = []model.MountID{original.MountID}
	e.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }
	capture, err := e.CaptureAI(bg, model.AITarget{MountID: entry.MountID, EntryID: entry.ID, JobID: job.ID})
	if err != nil {
		t.Fatal(err)
	}
	if capture.RecoveryDomain != "binary" || len(capture.Sources) != 1 || capture.Sources[0].Ref != "metadata" {
		t.Fatal("binary body entered model context", capture)
	}
	source.file = bytes.Clone(desired)
	req := model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: capture.Expected, FailureCause: capture.Failure.Cause, Action: model.AIRecoveryAction{DescriptorID: "observe_pending_operation", DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: entry.ID}}}
	req.ActionHash = ai.RecoveryHash(req)
	result, err := e.ExecuteAIRecovery(bg, req)
	if err != nil || result.Outcome != "completed" || source.writes != 0 {
		t.Fatal(result, err, source.writes)
	}
}
