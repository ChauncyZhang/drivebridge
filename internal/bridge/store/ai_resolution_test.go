package store

import (
	"errors"
	"os"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

func TestAIFailureResolutionDirectoryRequiresFreshCompleteObservation(t *testing.T) {
	s, _, scope := openTest(t)
	en, err := s.ObserveEntry(ctx, Observation{Remote: "original-folder", Kind: model.KindFolder, Token: "original-directory"})
	if err != nil {
		t.Fatal(err)
	}
	failure := directoryFailure("1061007")
	failure.At = time.Now().Add(-time.Hour)
	if err := s.RecordDirectoryOnline(ctx, en, &failure); err != nil {
		t.Fatal(err)
	}
	items, _ := allAIFailures(t, s, scope.MountID, 10)
	f := items[0]
	if f.SourceBinding == "" {
		t.Fatal("failure omitted private resource binding digest")
	}
	if _, err := s.AIFailureResolution(ctx, f); !errors.Is(err, model.ErrUnknownResult) {
		t.Fatal("unresolved directory was called repaired", err)
	}
	if err := s.RecordDirectoryOnline(ctx, en, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AIFailureResolution(ctx, f); !errors.Is(err, model.ErrUnknownResult) {
		t.Fatal("cleared error without complete observation was proof", err)
	}
	if err := s.AdoptDirectory(ctx, en, nil); err != nil {
		t.Fatal(err)
	}
	proof, err := s.AIFailureResolution(ctx, f)
	if err != nil || proof.Kind != "directory_observation" || proof.Failure.EpisodeID != f.EpisodeID || proof.IdentityHash != scope.IdentityHash || proof.AfterEvidenceHash == "" || proof.ProofHash == "" {
		t.Fatalf("fresh original directory did not produce bound proof: %+v %v", proof, err)
	}
	if err := s.update(ctx, func(tx *bolt.Tx) error { return tx.Bucket([]byte(aiFailureStates)).Delete([]byte(failureSourceKey(f))) }); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AIFailureResolution(ctx, f); err != nil {
		t.Fatal("loss of a rebuildable index hid authoritative completion", err)
	}
	if err := s.update(ctx, func(tx *bolt.Tx) error {
		latest, err := entryTx(tx, en.ID)
		if err != nil {
			return err
		}
		latest.Token = "different-resource"
		return saveEntry(tx, latest)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AIFailureResolution(ctx, f); !errors.Is(err, model.ErrIdentityChanged) {
		t.Fatal("resource rebind reused old completion proof", err)
	}
}

func TestAIFailureDirectoryEpisodeSurvivesDerivedIndexLoss(t *testing.T) {
	s, root, scope := openTest(t)
	en, err := s.ObserveEntry(ctx, Observation{Remote: "stable-folder", Kind: model.KindFolder, Token: "stable-resource"})
	if err != nil {
		t.Fatal(err)
	}
	failure := directoryFailure("1061007")
	if err := s.RecordDirectoryOnline(ctx, en, &failure); err != nil {
		t.Fatal(err)
	}
	metadata, err := s.Metadata(ctx, en.ID)
	if err != nil || metadata.DirectoryOnline == nil || metadata.DirectoryOnline.CycleID == "" {
		t.Fatal("directory episode only exists in a rebuildable index", err)
	}
	cycle := metadata.DirectoryOnline.CycleID
	items, _ := allAIFailures(t, s, scope.MountID, 10)
	if len(items) != 1 || items[0].EpisodeID != cycle {
		t.Fatal("inventory episode differs from authoritative directory cycle")
	}
	if err := s.update(ctx, func(tx *bolt.Tx) error {
		return tx.Bucket([]byte(aiFailureStates)).Delete([]byte("directory/" + string(en.ID)))
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if err := reopened.BindScope(ctx, scope); err != nil {
		t.Fatal(err)
	}
	items, _ = allAIFailures(t, reopened, scope.MountID, 10)
	if len(items) != 1 || items[0].EpisodeID != cycle {
		t.Fatal("index rebuild bought a different diagnostic/budget episode")
	}
	if err := reopened.update(ctx, func(tx *bolt.Tx) error {
		var legacy Metadata
		if err := get(tx, "metadata", string(en.ID), &legacy); err != nil {
			return err
		}
		legacy.DirectoryOnline.CycleID = ""
		return put(tx, "metadata", string(en.ID), legacy)
	}); err != nil {
		t.Fatal(err)
	}
	failure.ID = "retry"
	if err := reopened.RecordDirectoryOnline(ctx, en, &failure); err != nil {
		t.Fatal(err)
	}
	items, _ = allAIFailures(t, reopened, scope.MountID, 10)
	if len(items) != 1 || items[0].EpisodeID != cycle {
		t.Fatal("legacy source adoption discarded the existing budget episode")
	}
}

func TestAIFailureResolutionJobNeedsOriginalF3AndRejectsNewSaveOrCorruption(t *testing.T) {
	for _, scenario := range []string{"newer_save", "corrupt_body"} {
		t.Run(scenario, func(t *testing.T) {
			s, _, scope := openTest(t)
			en := bind(t, s, entry(t, s, "original.bin"), "resource")
			en, job := stage(t, s, en, "original body")
			if _, _, err := s.Prepare(ctx, job.ID); err != nil {
				t.Fatal(err)
			}
			if err := s.PauseJob(ctx, job.ID, model.StatusBlocked, "permission_denied"); err != nil {
				t.Fatal(err)
			}
			items, _ := allAIFailures(t, s, scope.MountID, 10)
			f := items[0]
			if _, err := s.AIFailureResolution(ctx, f); !errors.Is(err, model.ErrUnknownResult) {
				t.Fatal("blocked job was resolved", err)
			}
			if err := s.ResumeJob(ctx, job.ID); err != nil {
				t.Fatal(err)
			}
			if _, _, err := s.Prepare(ctx, job.ID); err != nil {
				t.Fatal(err)
			}
			sn := fileSnapshot(t, s, en.Token, "original body")
			candidate, err := s.Confirm(ctx, job.ID, sn)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.AIFailureResolution(ctx, f); !errors.Is(err, model.ErrUnknownResult) {
				t.Fatal("unpublished job was complete", err)
			}
			if _, err := s.CommitPublication(ctx, candidate); err != nil {
				t.Fatal(err)
			}
			proof, err := s.AIFailureResolution(ctx, f)
			if err != nil || proof.Kind != "job_f3" || proof.FinalSnapshot != sn.ID || proof.Failure.Target.JobID != job.ID {
				t.Fatalf("original F3 missing: %+v %v", proof, err)
			}
			if scenario == "newer_save" {
				stage(t, s, en, "new unsynchronized edit")
			} else if err := os.WriteFile(s.blobPath(sn.FileData), []byte("corrupt"), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := s.AIFailureResolution(ctx, f); err == nil {
				t.Fatal("newer input or corrupt confirmation was marked repaired")
			}
		})
	}
}

func TestAIFailureResolutionNamespaceRejectsLocalOrUnconfirmedCompletion(t *testing.T) {
	s, _, scope := openTest(t)
	en := deletionCleanEntry(t, s)
	op := deletionNamespace(t, s, en)
	failure := model.OnlineFailure{SchemaVersion: 1, ID: "namespace-failure", Cause: "connection_error", Outcome: "not_dispatched", At: time.Now().Add(-time.Hour)}
	if err := s.RecordNamespaceOnlineFailure(ctx, op.ID, failure); err != nil {
		t.Fatal(err)
	}
	items, _ := allAIFailures(t, s, scope.MountID, 10)
	if len(items) != 1 {
		t.Fatal("missing namespace failure")
	}
	f := items[0]
	if _, err := s.AIFailureResolution(ctx, f); !errors.Is(err, model.ErrUnknownResult) {
		t.Fatal("local namespace completion was proof of cloud completion", err)
	}
	if err := s.BeginNamespaceDispatch(ctx, op.ID, "delete"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AIFailureResolution(ctx, f); !errors.Is(err, model.ErrUnknownResult) {
		t.Fatal("unconfirmed namespace dispatch was marked repaired", err)
	}
	if err := s.ConfirmNamespaceStep(ctx, op.ID, "delete"); err != nil {
		t.Fatal(err)
	}
	if err := s.AcknowledgeNamespaceAction(ctx, op.ID); err != nil {
		t.Fatal(err)
	}
	proof, err := s.AIFailureResolution(ctx, f)
	if err != nil || proof.Kind != "namespace_confirmation" || proof.Failure.Target.NamespaceID != op.ID || proof.ProofHash == "" {
		t.Fatal("original namespace confirmation did not resolve its failure", err)
	}
	if err := s.update(ctx, func(tx *bolt.Tx) error {
		var work namespaceRecord
		if err := get(tx, "namespace", op.ID, &work); err != nil {
			return err
		}
		work.Op.Dst = "different-original-route"
		return put(tx, "namespace", op.ID, work)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AIFailureResolution(ctx, f); err == nil {
		t.Fatal("proof accepted an operation whose original route changed")
	}
}
