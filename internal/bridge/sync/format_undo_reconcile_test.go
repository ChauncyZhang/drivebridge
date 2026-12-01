package syncer

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
)

func TestUndoFormatPreservesRemoteBeforeAndAfterRepair(t *testing.T) {
	for _, stale := range []bool{false, true} {
		name := "fresh compensation preserves both histories"
		if stale {
			name = "new draft after capture prevents admission"
		}
		t.Run(name, func(t *testing.T) {
			verifyFormatUndoReconciliation(t, stale)
		})
	}
}

func verifyFormatUndoReconciliation(t *testing.T, stale bool) {
	t.Helper()
	s, e, source, entry := setup(t, model.KindFile)
	settings := config.DefaultAISettings()
	settings.Mode = "auto"
	settings.PolicyRevision = 1
	settings.AllowedMounts = []model.MountID{entry.MountID}
	e.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }
	const plain = "alpha one\n\nsection two\n\nsection three\n"
	const original = "alpha <mark>one</mark>\n\nsection two\n\nsection three\n"
	const originalRemote = "alpha one\n\nremote before repair\n\nsection three\n"
	if _, _, err := s.Stage(bg, entry.ID, nil, strings.NewReader(plain)); err != nil {
		t.Fatalf("stage original baseline: %v", err)
	}
	if err := e.SyncEntry(bg, entry.ID); err != nil || !bytes.Equal(source.file, []byte(plain)) {
		t.Fatalf("publish original baseline: %q, %v", source.file, err)
	}
	_, job, err := s.Stage(bg, entry.ID, nil, strings.NewReader(original))
	if err != nil {
		t.Fatal(err)
	}
	source.file = []byte(originalRemote)

	capture, err := e.CaptureAI(bg, model.AITarget{MountID: entry.MountID, EntryID: entry.ID, JobID: job.ID})
	if err != nil {
		t.Fatal(err)
	}
	var local model.AISource
	for _, item := range capture.Sources {
		if item.Ref == "local" {
			local = item
		}
	}
	response := model.AIResponse{SchemaVersion: "1", Kind: "convert", Assessment: "repairable", Patches: []model.AIPatch{{
		Range: model.AISourceRange{SourceRef: "local", End: len(local.Body)}, BeforeSHA256: local.SHA256, Replacement: plain,
	}}}
	v, err := e.ValidateAIPlan(bg, model.AIPlanRequest{Expected: capture.Expected, Response: response})
	if err != nil {
		t.Fatal(err)
	}
	accepted, err := e.ApplyAIPlan(bg, model.AIApplyRequest{RequestID: uuid.NewString(), ValidationID: v.ID, CandidateHash: v.CandidateHash, Expected: v.Expected})
	if err != nil {
		t.Fatal(err)
	}
	if err = e.SyncEntry(bg, entry.ID); err != nil {
		t.Fatal(err)
	}
	proof, err := e.CompletedAIRepair(bg, accepted.RequestID)
	if err != nil || !bytes.Equal(source.file, []byte(originalRemote)) {
		t.Fatalf("repair failed to preserve captured remote edit: %q %+v %v", source.file, proof, err)
	}
	formatOnly, err := s.AIFormatOutput(bg, accepted.RequestID)
	if err != nil || string(formatOnly) == proof.OutputHash || formatOnly != v.Converted {
		t.Fatalf("fixture lacks distinct format delta and reconciled output: %+v %v", proof, err)
	}

	const localNew = "alpha one\n\nremote before repair\n\nsection three\n\nlatest local edit\n"
	const remoteNew = "alpha one\n\nremote before repair\n\nlatest cloud change\n"
	const wanted = "alpha <mark>one</mark>\n\nremote before repair\n\nlatest cloud change\n\nlatest local edit\n"
	_, _, err = s.Stage(bg, entry.ID, nil, strings.NewReader(localNew))
	if err != nil {
		t.Fatal(err)
	}
	source.file = []byte(remoteNew)
	capture, err = e.CaptureAI(bg, model.AITarget{MountID: entry.MountID, EntryID: entry.ID})
	if err != nil {
		t.Fatal(err)
	}
	req := model.AIUndoRequest{RequestID: uuid.NewString(), OriginalRequestID: accepted.RequestID, Expected: capture.Expected}
	writes := source.writes
	if stale {
		newer, _, err := s.Stage(bg, entry.ID, nil, strings.NewReader(localNew+"unsynchronized newer save\n"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.UndoAIPlan(bg, req); !errors.Is(err, model.ErrVersionChanged) {
			t.Fatalf("stale capture accepted: %v", err)
		}
		still, err := s.Entry(bg, entry.ID)
		if err != nil || still.Local != newer.Local || source.writes != writes {
			t.Fatalf("stale compensation touched draft or cloud: %+v %v", still, err)
		}
		return
	}
	reversal, err := e.UndoAIPlan(bg, req)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.SyncEntry(bg, entry.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.CompletedAIRepair(bg, reversal.RequestID); err != nil || !bytes.Equal(source.file, []byte(wanted)) {
		t.Fatalf("compensation must reverse format only and preserve all three edits: got %q want %q, %v", source.file, wanted, err)
	}
	if again, err := e.UndoAIPlan(bg, req); err != nil || again != reversal {
		t.Fatalf("original compensation retry was not idempotent: %+v %v", again, err)
	}
}
