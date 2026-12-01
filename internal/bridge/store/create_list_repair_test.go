package store

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/markdown"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/stretchr/testify/require"
)

func createListRepairFixture(t *testing.T, s *Store) (model.Entry, model.CreateOp, model.Snapshot, model.BlobID) {
	t.Helper()
	codec, err := markdown.NewCodec(markdown.StartupRuleBundle())
	require.NoError(t, err)
	_, err = s.PutBlob(ctx, strings.NewReader(string(codec.Artifact())))
	require.NoError(t, err)
	require.NoError(t, s.PinAIBundle(ctx, "creation-repair-fixture", codec.Ref()))
	en, err := s.EnsureEntry(ctx, "repair.md", model.KindDocx)
	require.NoError(t, err)
	en, job := stage(t, s, en, "immutable original")
	require.NoError(t, s.BindAIJobBundle(ctx, job.ID, codec.Ref()))
	_, _, err = s.Prepare(ctx, job.ID)
	require.NoError(t, err)
	require.NoError(t, s.RecordPlan(ctx, job.ID, nil, job.Local))
	op, err := s.PrepareCreate(ctx, job.ID, "root-resource", "repair")
	require.NoError(t, err)
	op, err = s.BindCreated(ctx, op.ID, "created-resource", "17")
	require.NoError(t, err)
	op, err = s.RecordCreateObservation(ctx, op.ID, "content_mismatch", testOnlineFailure("content_mismatch", "readback", time.Now()), true)
	require.NoError(t, err)
	before := createListRepairSnapshot(t, s, op, "17", "baseline")
	desired, err := s.PutBlob(ctx, strings.NewReader("complete verified content"))
	require.NoError(t, err)
	require.NoError(t, s.SetAIPolicy(ctx, 1, true))
	return en, op, before, desired
}

func createListRepairSnapshot(t *testing.T, s *Store, op model.CreateOp, revision, data string) model.Snapshot {
	t.Helper()
	body, err := s.PutBlob(ctx, strings.NewReader(data))
	require.NoError(t, err)
	snap, err := s.SaveSnapshot(ctx, model.Snapshot{Bundle: op.Bundle, Token: op.Token, Revision: revision, Markdown: body, XML: body, BlockMap: body})
	require.NoError(t, err)
	return snap
}

func createListRepairStep(t *testing.T, before model.SnapshotID, anchor string) model.Operation {
	t.Helper()
	body, err := json.Marshal(struct {
		model.OperationPayload
		BeforeSnapshot model.SnapshotID `json:"before_snapshot"`
	}{
		OperationPayload: model.OperationPayload{XML: "<p>paragraph</p>", ContextHash: "bound-proof", CreateListLoss: &model.CreateListLossBoundary{NextID: "next"}},
		BeforeSnapshot:   before,
	})
	require.NoError(t, err)
	return model.Operation{ID: uuid.NewString(), Kind: model.OperationBlockInsertAfter, Route: "docs_shortcut_xml", CapabilityID: "verified", AfterBlockID: anchor, Payload: body}
}

func TestCreateListRepairPreservesOriginalAndWaitsForReadbackAcrossRestart(t *testing.T) {
	s, dir, scope := openTest(t)
	_, op, before, desired := createListRepairFixture(t, s)
	plan, err := s.BeginCreateListRepair(ctx, op, before.ID, desired, 2, 1)
	require.NoError(t, err)
	again, err := s.BeginCreateListRepair(ctx, op, before.ID, desired, 2, 1)
	require.NoError(t, err)
	require.Equal(t, plan, again)
	first := createListRepairStep(t, before.ID, "first")
	require.ErrorIs(t, s.AppendOperation(ctx, op.JobID, first, desired), ErrInvalidState)
	require.NoError(t, s.AppendCreateListRepairStep(ctx, op.JobID, plan, first))
	require.NoError(t, s.Close())
	s, err = Open(dir)
	require.NoError(t, err)
	defer s.Close()
	require.NoError(t, s.BindScope(ctx, scope))
	// Reopening must retain the launched-or-unknown step and the original job.
	journal, err := s.Journal(ctx, op.JobID)
	require.NoError(t, err)
	require.Equal(t, &plan, journal.CreateListRepair)
	require.Equal(t, op.Input, journal.Job.Local)
	require.Equal(t, desired, journal.Desired)
	require.Equal(t, first.ID, journal.Operations[0].ID)
	require.Empty(t, journal.Results)
	require.ErrorIs(t, s.AppendCreateListRepairStep(ctx, op.JobID, plan, createListRepairStep(t, before.ID, "second")), model.ErrUnknownResult)
	require.ErrorIs(t, s.SealCreateListRepair(ctx, op.JobID, plan, before.ID), model.ErrUnknownResult)
	require.ErrorIs(t, s.FinishCreate(ctx, op.ID), model.ErrUnknownResult)
	_, err = s.Confirm(ctx, op.JobID, before)
	require.ErrorIs(t, err, model.ErrUnknownResult)
	require.NoError(t, s.SetAIPolicy(ctx, 2, false))
	after := createListRepairSnapshot(t, s, op, "18", "first exact effect")
	require.NoError(t, s.ProtectBackup(ctx, op.JobID, after.ID))
	record, _ := json.Marshal(map[string]any{"after_snapshot": after.ID})
	require.NoError(t, s.RecordOperation(ctx, op.JobID, 0, record))
	require.ErrorIs(t, s.AppendCreateListRepairStep(ctx, op.JobID, plan, createListRepairStep(t, after.ID, "second")), model.ErrVersionChanged)
	require.NoError(t, s.SetAIPolicy(ctx, 2, true))
	// A changed policy revision must receive fresh admission before another write.
	require.ErrorIs(t, s.AppendCreateListRepairStep(ctx, op.JobID, plan, createListRepairStep(t, after.ID, "second")), model.ErrVersionChanged)
	latest, err := s.CreateForJob(ctx, op.JobID)
	require.NoError(t, err)
	require.Equal(t, op, latest)
	j, err := s.Journal(ctx, op.JobID)
	require.NoError(t, err)
	require.Equal(t, "content_mismatch", j.Online.Last.Cause)
	require.Len(t, j.Operations, 1)
}

func TestCreateListRepairFencesNewLocalGeneration(t *testing.T) {
	s, _, _ := openTest(t)
	en, op, before, desired := createListRepairFixture(t, s)
	plan, err := s.BeginCreateListRepair(ctx, op, before.ID, desired, 1, 1)
	require.NoError(t, err)
	newer, successor := stage(t, s, en, "newer local edit")
	require.NotEqual(t, op.Input, newer.Local)
	require.ErrorIs(t, s.AppendCreateListRepairStep(ctx, op.JobID, plan, createListRepairStep(t, before.ID, "first")), model.ErrVersionChanged)
	j, err := s.Journal(ctx, op.JobID)
	require.NoError(t, err)
	require.Empty(t, j.Operations)
	require.Equal(t, op.Input, j.Job.Local)
	require.Equal(t, model.StatusQueued, successor.State)
}

func TestCreateListRepairCanSealOnlyAllBoundReadbacks(t *testing.T) {
	s, _, _ := openTest(t)
	_, op, before, desired := createListRepairFixture(t, s)
	plan, err := s.BeginCreateListRepair(ctx, op, before.ID, desired, 2, 1)
	require.NoError(t, err)
	require.NoError(t, s.AppendCreateListRepairStep(ctx, op.JobID, plan, createListRepairStep(t, before.ID, "first")))
	refused, _ := json.Marshal(map[string]any{"after_snapshot": before.ID, "not_dispatched": true})
	require.NoError(t, s.RecordOperation(ctx, op.JobID, 0, refused))
	require.NoError(t, s.AppendCreateListRepairStep(ctx, op.JobID, plan, createListRepairStep(t, before.ID, "first")))
	after := createListRepairSnapshot(t, s, op, "18", "first confirmed")
	require.NoError(t, s.ProtectBackup(ctx, op.JobID, after.ID))
	record, _ := json.Marshal(map[string]any{"after_snapshot": after.ID})
	require.NoError(t, s.RecordOperation(ctx, op.JobID, 1, record))
	require.Error(t, s.SealCreateListRepair(ctx, op.JobID, plan, after.ID))
	require.ErrorIs(t, s.AppendCreateListRepairStep(ctx, op.JobID, plan, createListRepairStep(t, before.ID, "wrong")), model.ErrVersionChanged)
	require.NoError(t, s.AppendCreateListRepairStep(ctx, op.JobID, plan, createListRepairStep(t, after.ID, "second")))
	final := createListRepairSnapshot(t, s, op, "19", "both confirmed")
	require.NoError(t, s.ProtectBackup(ctx, op.JobID, final.ID))
	record, _ = json.Marshal(map[string]any{"after_snapshot": final.ID})
	require.NoError(t, s.RecordOperation(ctx, op.JobID, 2, record))
	require.NoError(t, s.SealCreateListRepair(ctx, op.JobID, plan, final.ID))
	require.NoError(t, s.SealCreateListRepair(ctx, op.JobID, plan, final.ID))
	j, err := s.Journal(ctx, op.JobID)
	require.NoError(t, err)
	require.Equal(t, final.ID, j.CreateListRepair.FinalSnapshot)
	require.Equal(t, op.Input, j.Job.Local)
	require.NotEqual(t, model.StatusSynced, j.Job.State)
}

func TestCreateListRepairPolicyRefreshRequiresIndependentReadback(t *testing.T) {
	s, _, _ := openTest(t)
	_, op, before, desired := createListRepairFixture(t, s)
	plan, err := s.BeginCreateListRepair(ctx, op, before.ID, desired, 2, 1)
	require.NoError(t, err)
	first := createListRepairStep(t, before.ID, "first")
	require.NoError(t, s.AppendCreateListRepairStep(ctx, op.JobID, plan, first))
	require.NoError(t, s.SetAIPolicy(ctx, 2, true))
	seen := createListRepairSnapshot(t, s, op, "17", "baseline")
	require.ErrorIs(t, s.ReauthorizeCreateListRepair(ctx, op.JobID, plan, seen.ID, 2), model.ErrUnknownResult)

	after := createListRepairSnapshot(t, s, op, "18", "verified first effect")
	require.NoError(t, s.ProtectBackup(ctx, op.JobID, after.ID))
	record, _ := json.Marshal(map[string]any{"after_snapshot": after.ID})
	require.NoError(t, s.RecordOperation(ctx, op.JobID, 0, record))
	require.ErrorIs(t, s.ReauthorizeCreateListRepair(ctx, op.JobID, plan, seen.ID, 2), model.ErrVersionChanged)
	require.ErrorIs(t, s.ReauthorizeCreateListRepair(ctx, op.JobID, plan, after.ID, 2), model.ErrVersionChanged)
	drift := createListRepairSnapshot(t, s, op, "18", "foreign edit")
	require.ErrorIs(t, s.ReauthorizeCreateListRepair(ctx, op.JobID, plan, drift.ID, 2), model.ErrVersionChanged)
	exact := createListRepairSnapshot(t, s, op, "18", "verified first effect")
	require.NoError(t, s.SetAIPolicy(ctx, 2, false))
	require.ErrorIs(t, s.ReauthorizeCreateListRepair(ctx, op.JobID, plan, exact.ID, 2), model.ErrVersionChanged)
	require.NoError(t, s.PauseJob(ctx, op.JobID, model.StatusBlocked, "ai_policy_changed"))
	require.NoError(t, s.SetAIPolicy(ctx, 2, true))
	require.NoError(t, s.ReauthorizeCreateListRepair(ctx, op.JobID, plan, exact.ID, 2))
	require.ErrorIs(t, s.ReauthorizeCreateListRepair(ctx, op.JobID, plan, exact.ID, 2), model.ErrVersionChanged)
	journal, err := s.Journal(ctx, op.JobID)
	require.NoError(t, err)
	require.Len(t, journal.Operations, 1)
	require.Equal(t, record, []byte(journal.Results[0]))
	require.Equal(t, first.ID, journal.Operations[0].ID)
	require.Equal(t, plan.Baseline, journal.CreateListRepair.Baseline)
	require.Equal(t, plan.Original, journal.CreateListRepair.Original)
	require.Equal(t, uint64(1), journal.CreateListRepair.InitialPolicy)
	require.Equal(t, uint64(2), journal.CreateListRepair.Policy)
	require.Equal(t, model.StatusAwaitingVerification, journal.Job.State)
	require.NoError(t, s.AppendCreateListRepairStep(ctx, op.JobID, *journal.CreateListRepair, createListRepairStep(t, after.ID, "second")))
}
