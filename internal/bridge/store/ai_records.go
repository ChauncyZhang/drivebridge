package store

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

var ErrAIUpgradeBackupRequired = errors.New("AI upgrade requires a prepared lifecycle backup")

func validBundle(ref model.AIBundleRef) bool {
	return blobName.MatchString(ref.ID) && ref.CodecVersion == 1 && ref.ProjectionVersion >= 1 && ref.ProjectionVersion <= 3
}
func validAIOwner(owner string) bool {
	return owner != "" && len(owner) <= 512 && !strings.ContainsAny(owner, "\x00\r\n")
}

func (s *Store) pinAIBundleTx(tx *bolt.Tx, owner string, ref model.AIBundleRef) error {
	if !validAIOwner(owner) || !validBundle(ref) {
		return ErrIntegrity
	}
	if err := s.checkBlob(model.BlobID(ref.ID)); err != nil {
		return err
	}
	if tx.Bucket([]byte("meta")).Get([]byte("ai_upgrade_backup")) == nil {
		return ErrAIUpgradeBackupRequired
	}
	var old model.AIBundleRef
	err := get(tx, "ai_pins", owner, &old)
	if err == nil && old != ref {
		return model.ErrVersionChanged
	}
	if err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	if err = raiseReaderFloorTx(tx, 5); err != nil {
		return err
	}
	return put(tx, "ai_pins", owner, ref)
}
func (s *Store) PinAIBundle(ctx context.Context, owner string, ref model.AIBundleRef) error {
	if !validBundle(ref) || !validAIOwner(owner) {
		return ErrIntegrity
	}
	if err := s.checkBlob(model.BlobID(ref.ID)); err != nil {
		return err
	}
	if err := s.EnsureAIUpgradeBackup(ctx); err != nil {
		return err
	}
	return s.update(ctx, func(tx *bolt.Tx) error { return s.pinAIBundleTx(tx, owner, ref) })
}
func (s *Store) AIBundle(ctx context.Context, owner string) (ref model.AIBundleRef, err error) {
	err = s.view(ctx, func(tx *bolt.Tx) error { return get(tx, "ai_pins", owner, &ref) })
	return
}
func (s *Store) ReleaseAIBundle(ctx context.Context, owner string) error {
	if !validAIOwner(owner) {
		return ErrIntegrity
	}
	return s.update(ctx, func(tx *bolt.Tx) error {
		if strings.HasPrefix(owner, "job:") {
			r, err := jobTx(tx, model.JobID(strings.TrimPrefix(owner, "job:")))
			if err != nil {
				return err
			}
			if pending(r.Job.State) && !r.Superseded {
				return ErrBusy
			}
		}
		return tx.Bucket([]byte("ai_pins")).Delete([]byte(owner))
	})
}
func aiProtectedTx(tx *bolt.Tx, mark func(model.BlobID)) error {
	refs, err := aiReferencesTx(tx)
	if err != nil {
		return err
	}
	for b := range refs.blobs {
		mark(b)
	}
	return nil
}
func (s *Store) SaveAIValidation(ctx context.Context, v model.AIValidation) error {
	if !canonicalUUID(v.ID) || !v.Valid || v.Desired == "" || !blobName.MatchString(v.CandidateHash) || !v.ExpiresAt.After(time.Now()) {
		return ErrIntegrity
	}
	return s.update(ctx, func(tx *bolt.Tx) error {
		if err := s.checkBlob(model.BlobID(v.Expected.DraftHash)); err != nil {
			return err
		}
		if err := s.checkBlob(v.Desired); err != nil {
			return err
		}
		if v.Converted != "" {
			if err := s.checkBlob(v.Converted); err != nil {
				return err
			}
		}
		var old model.AIValidation
		if err := get(tx, "ai_validations", v.ID, &old); err == nil {
			return model.ErrVersionChanged
		} else if !errors.Is(err, ErrNotFound) {
			return err
		}
		if err := s.pinAIBundleTx(tx, "validation:"+v.ID, v.Expected.Bundle); err != nil {
			return err
		}
		return put(tx, "ai_validations", v.ID, v)
	})
}
func (s *Store) AIValidation(ctx context.Context, id string) (v model.AIValidation, err error) {
	err = s.view(ctx, func(tx *bolt.Tx) error { return get(tx, "ai_validations", id, &v) })
	return
}
func (s *Store) AIReceipt(ctx context.Context, id string) (r model.AIApplyReceipt, err error) {
	err = s.view(ctx, func(tx *bolt.Tx) error { return get(tx, "ai_receipts", id, &r) })
	return
}

// AIReceiptForApply returns a prior acceptance only for its exact stored
// validation. Reading that receipt grants no new mutation authority.
func (s *Store) AIReceiptForApply(ctx context.Context, req model.AIApplyRequest) (r model.AIApplyReceipt, err error) {
	err = s.view(ctx, func(tx *bolt.Tx) error {
		r, err = aiReceiptForApplyTx(tx, req)
		return err
	})
	return
}

func aiReceiptForApplyTx(tx *bolt.Tx, req model.AIApplyRequest) (model.AIApplyReceipt, error) {
	var receipt model.AIApplyReceipt
	if err := get(tx, "ai_receipts", req.RequestID, &receipt); err != nil {
		return model.AIApplyReceipt{}, err
	}
	if receipt.ValidationID != req.ValidationID || receipt.CandidateHash != req.CandidateHash ||
		receipt.EntryID != req.Expected.Target.EntryID {
		return model.AIApplyReceipt{}, model.ErrVersionChanged
	}
	var validation model.AIValidation
	if err := get(tx, "ai_validations", receipt.ValidationID, &validation); err != nil {
		if errors.Is(err, ErrNotFound) {
			return model.AIApplyReceipt{}, ErrIntegrity
		}
		return model.AIApplyReceipt{}, err
	}
	if validation.Expected != req.Expected || validation.CandidateHash != req.CandidateHash {
		return model.AIApplyReceipt{}, model.ErrVersionChanged
	}
	return receipt, nil
}

func pruneAIValidationsTx(tx *bolt.Tx, now time.Time) error {
	present, err := aiInventoryTx(tx)
	if err != nil || !present {
		return err
	}
	accepted := map[string]bool{}
	if er := each[model.AIApplyReceipt](tx, "ai_receipts", func(r model.AIApplyReceipt) error { accepted[r.ValidationID] = true; return nil }); er != nil {
		return er
	}
	var expired []string
	if er := each[model.AIValidation](tx, "ai_validations", func(v model.AIValidation) error {
		if !accepted[v.ID] && !v.ExpiresAt.After(now) {
			expired = append(expired, v.ID)
		}
		return nil
	}); er != nil {
		return er
	}
	for _, id := range expired {
		if er := tx.Bucket([]byte("ai_validations")).Delete([]byte(id)); er != nil {
			return er
		}
		if er := tx.Bucket([]byte("ai_pins")).Delete([]byte("validation:" + id)); er != nil {
			return er
		}
	}
	return nil
}
