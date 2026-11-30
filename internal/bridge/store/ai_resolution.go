package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

func failureSourceKey(f model.AIFailure) string {
	switch f.Target.Type {
	case "directory_entry":
		return "directory/" + string(f.Target.EntryID)
	case "file_entry":
		if f.Target.ConflictID != "" {
			return "conflict/" + string(f.Target.ConflictID)
		}
		if f.Target.JobID != "" {
			return "job/" + string(f.Target.JobID)
		}
	case "namespace_op":
		return "namespace/" + f.Target.NamespaceID
	}
	return ""
}

// This reads original executor facts, not disappearance from the failure index.
// Blob verification occurs outside the database read transaction, followed by
// a second state check so a concurrent save cannot inherit the old proof.
func (s *Store) AIFailureResolution(ctx context.Context, f model.AIFailure) (out model.AIFailureResolution, err error) {
	var blobs []model.BlobID
	err = s.view(ctx, func(tx *bolt.Tx) error {
		var e error
		out, blobs, e = resolveAIFailureTx(ctx, tx, f)
		return e
	})
	if err != nil {
		return
	}
	seen := map[model.BlobID]bool{}
	for _, id := range blobs {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		if err = s.verifyResolutionBlob(ctx, id); err != nil {
			return model.AIFailureResolution{}, err
		}
	}
	err = s.view(ctx, func(tx *bolt.Tx) error {
		latest, _, err := resolveAIFailureTx(ctx, tx, f)
		if err != nil {
			return err
		}
		if latest.AfterEvidenceHash != out.AfterEvidenceHash || latest.Kind != out.Kind || latest.FinalSnapshot != out.FinalSnapshot {
			return model.ErrVersionChanged
		}
		return nil
	})
	if err == nil {
		out.ProofHash = out.Digest()
	}
	return
}

func resolveAIFailureTx(ctx context.Context, tx *bolt.Tx, f model.AIFailure) (out model.AIFailureResolution, blobs []model.BlobID, err error) {
	if err = ctx.Err(); err != nil {
		return
	}
	var scope Scope
	if err = get(tx, "meta", "scope", &scope); err != nil {
		return
	}
	if f.SchemaVersion != 1 || f.EpisodeID == "" || f.SourceBinding == "" || f.EvidenceHash == "" || failureSourceKey(f) == "" {
		return out, nil, model.ErrUnknownResult
	}
	if f.Target.MountID != scope.MountID || f.Target.ProfileID != scope.ProfileID {
		return out, nil, model.ErrIdentityChanged
	}
	// Membership and completion derive from authoritative journals. Losing a
	// rebuildable index cannot invent a new cycle or erase a confirmed result.
	out = model.AIFailureResolution{SchemaVersion: 1, Failure: f, IdentityHash: scope.IdentityHash, VerifiedAt: time.Now().UTC()}
	switch f.Target.Type {
	case "directory_entry":
		en, metadata, live, er := aiFailureEntryTx(tx, f.Target.EntryID)
		if er != nil {
			return out, nil, er
		}
		if !live || aiFailureBinding(scope, f.Target, en) != f.SourceBinding {
			return out, nil, model.ErrIdentityChanged
		}
		if en.Generation != f.Generation {
			return out, nil, model.ErrGenerationChanged
		}
		if metadata.DirectoryOnline == nil || metadata.DirectoryOnline.CycleID == "" || metadata.DirectoryOnline.CycleID != f.EpisodeID {
			return out, nil, model.ErrVersionChanged
		}
		if metadata.DirectoryOnline == nil || !metadata.DirectoryOnline.Resolved || !metadata.DirectoryVerifiedAt.After(f.Failure.At) || metadata.DirectoryOnline.Last == nil || !metadata.DirectoryVerifiedAt.After(metadata.DirectoryOnline.Last.At) {
			return out, nil, model.ErrUnknownResult
		}
		out.Kind = "directory_observation"
		out.AfterEvidenceHash = hashAIFailure([]any{en, metadata.DirectoryVerifiedAt, metadata.DirectoryOnline})
	case "file_entry":
		if f.EpisodeID != hashAIFailure([]any{"file", f.Target.MountID, f.Target.EntryID, f.Generation}) {
			return out, nil, model.ErrVersionChanged
		}
		en, _, live, er := aiFailureEntryTx(tx, f.Target.EntryID)
		if er != nil {
			return out, nil, er
		}
		if !live {
			return out, nil, model.ErrIdentityChanged
		}
		if en.Generation == f.Generation && f.Target.JobID != "" {
			if aiFailureBinding(scope, f.Target, en) != f.SourceBinding {
				return out, nil, model.ErrIdentityChanged
			}
			j, er := jobTx(tx, f.Target.JobID)
			if er != nil {
				return out, nil, er
			}
			sn, er := confirmedResolutionSnapshotTx(tx, en, j)
			if er != nil {
				return out, nil, er
			}
			out.Kind, out.FinalSnapshot = "job_f3", sn.ID
			out.AfterEvidenceHash = hashAIFailure([]any{en, j, sn})
			blobs = sn.Blobs()
		} else {
			return resolveAIFollowupTx(ctx, tx, scope, en, f, out)
		}
	case "namespace_op":
		if f.EpisodeID != hashAIFailure([]any{"namespace", f.Target.MountID, f.Target.NamespaceID}) {
			return out, nil, model.ErrVersionChanged
		}
		var work namespaceRecord
		if err = get(tx, "namespace", f.Target.NamespaceID, &work); err != nil {
			return
		}
		if aiNamespaceFailureBinding(scope, work) != f.SourceBinding {
			return out, nil, model.ErrIdentityChanged
		}
		if work.Op.Kind == "mkdir" {
			if (f.Target.EntryID == "") != (f.Generation == 0) {
				return out, nil, model.ErrUnknownResult
			}
			resultID := f.Target.EntryID
			if resultID == "" {
				resultID = work.Op.ResultID
			}
			entry, er := namespaceAIEntryTx(tx, scope, work, resultID)
			if er != nil {
				return out, nil, er
			}
			if f.Generation != 0 && entry.Generation != f.Generation {
				return out, nil, model.ErrGenerationChanged
			}
		}
		if work.LocalReceipt || work.LocalCancel || work.FuseSoftRemove || work.SafeSaveBackup || work.ActionPending || work.Dispatched || work.Op.State != "finished" || len(work.CompletedSteps) == 0 || work.Op.Online == nil || !work.Op.Online.Resolved {
			return out, nil, model.ErrUnknownResult
		}
		out.Kind, out.AfterEvidenceHash = "namespace_confirmation", hashAIFailure(work)
	default:
		return out, nil, model.ErrUnsupportedContent
	}
	return
}

func confirmedResolutionSnapshotTx(tx *bolt.Tx, en model.Entry, j jobRecord) (sn model.Snapshot, err error) {
	if j.Superseded || j.LocalReceipt || j.Job.State != model.StatusSynced || j.ConfirmedSnapshot == "" || j.Job.EntryID != en.ID || j.Job.Generation != en.Generation || en.Status != model.StatusSynced || en.RemoteCheckpoint != j.ConfirmedSnapshot {
		return sn, model.ErrUnknownResult
	}
	var record snapshotRecord
	if err = get(tx, "snapshots", string(j.ConfirmedSnapshot), &record); err != nil {
		return
	}
	sn = record.Snapshot
	if sn.Token != en.Token || sn.ContentBlob() == "" {
		return sn, model.ErrIdentityChanged
	}
	return
}

// Existing per-generation AI traces and immutable validations form the explicit
// original-input -> accepted-job chain. Names or a later synced status alone
// cannot associate a repair, and a human save without such a link breaks it.
func resolveAIFollowupTx(ctx context.Context, tx *bolt.Tx, scope Scope, en model.Entry, f model.AIFailure, out model.AIFailureResolution) (model.AIFailureResolution, []model.BlobID, error) {
	if en.Generation <= f.Generation {
		return out, nil, model.ErrUnknownResult
	}
	generation := en.Generation
	var final model.Snapshot
	var chain []any
	var parentJob model.JobID
	for generation > f.Generation {
		if err := ctx.Err(); err != nil {
			return out, nil, err
		}
		var trace model.AIHistoryTrace
		if err := get(tx, "meta", fmt.Sprintf("ai_trace:%s:%d", en.ID, generation), &trace); err != nil {
			return out, nil, model.ErrUnknownResult
		}
		var receipt model.AIApplyReceipt
		if err := get(tx, "ai_receipts", trace.RequestID, &receipt); err != nil {
			return out, nil, err
		}
		var validation model.AIValidation
		if err := get(tx, "ai_validations", receipt.ValidationID, &validation); err != nil {
			return out, nil, err
		}
		var original recoveryRecord
		if err := get(tx, "recovery", "ai:"+trace.RequestID, &original); err != nil {
			return out, nil, err
		}
		if !validation.Valid || validation.UndoOf != "" || receipt.Origin != "ai" || receipt.Generation != generation || receipt.EntryID != en.ID || parentJob != "" && receipt.JobID != parentJob || validation.Expected.Generation >= generation || validation.Expected.Target.EntryID != en.ID || validation.Expected.IdentityDigest != scope.IdentityHash || len(original.Entries) != 1 || original.Entries[0].Generation != validation.Expected.Generation {
			return out, nil, model.ErrVersionChanged
		}
		if final.ID == "" {
			j, err := jobTx(tx, receipt.JobID)
			if err != nil {
				return out, nil, err
			}
			final, err = confirmedResolutionSnapshotTx(tx, en, j)
			if err != nil {
				return out, nil, err
			}
		}
		chain = append(chain, []any{receipt, validation, original.Entries[0]})
		if validation.Expected.Generation == f.Generation {
			target := validation.Expected.Target
			jobMatches := target.JobID == f.Target.JobID
			// Conflict inventory rows identify the conflict, before capture
			// fills in its original pending job. Verify that exact job rather
			// than requiring the discovery row to have already known its ID.
			if !jobMatches && f.Target.JobID == "" && f.Target.ConflictID != "" && target.ConflictID == f.Target.ConflictID {
				parent, err := jobTx(tx, target.JobID)
				jobMatches = err == nil && !parent.LocalReceipt && parent.Job.EntryID == f.Target.EntryID && parent.Job.Generation == f.Generation && parent.Job.Local == original.Entries[0].Local
			}
			if !jobMatches || target.ConflictID != f.Target.ConflictID || target.MountID != f.Target.MountID || aiFailureBinding(scope, f.Target, original.Entries[0]) != f.SourceBinding {
				return out, nil, model.ErrVersionChanged
			}
			out.Kind, out.FinalSnapshot = "ai_followup_f3", final.ID
			out.AfterEvidenceHash = hashAIFailure([]any{en, final, chain})
			return out, final.Blobs(), nil
		}
		parentJob, generation = validation.Expected.Target.JobID, validation.Expected.Generation
	}
	return out, nil, model.ErrUnknownResult
}

func (s *Store) verifyResolutionBlob(ctx context.Context, id model.BlobID) error {
	r, err := s.ReadBlob(ctx, id)
	if err != nil {
		return err
	}
	defer r.Close()
	return verifyResolutionBytes(ctx, id, r)
}

func verifyResolutionBytes(ctx context.Context, id model.BlobID, r io.Reader) error {
	h := sha256.New()
	buf := make([]byte, 64<<10)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := r.Read(buf)
		if n > 0 {
			_, _ = h.Write(buf[:n])
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
	}
	if hex.EncodeToString(h.Sum(nil)) != string(id) {
		return ErrIntegrity
	}
	return nil
}
