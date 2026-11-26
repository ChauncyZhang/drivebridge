package syncer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/markdown"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
)

type aiBundleContextKey struct{}

func withAIBundle(ctx context.Context, ref model.AIBundleRef) context.Context {
	return context.WithValue(ctx, aiBundleContextKey{}, ref)
}
func (e *Engine) codecForContext(ctx context.Context) (*markdown.Codec, error) {
	ref, _ := ctx.Value(aiBundleContextKey{}).(model.AIBundleRef)
	return e.codecForBundle(ctx, ref)
}

func (e *Engine) ValidateAIPlan(ctx context.Context, req model.AIPlanRequest) (validation model.AIValidation, err error) {
	if req.Expected.Target.NamespaceID != "" {
		return validation, model.ErrUnsupportedContent
	}
	capture, mapping, err := e.captureAI(ctx, req.Expected.Target)
	if err != nil {
		return validation, err
	}
	if capture.Expected != req.Expected || !capture.RemoteFresh || capture.RemoteSnapshot == "" {
		return validation, model.ErrVersionChanged
	}
	if capture.Failure.Outcome == "dispatched_unconfirmed" {
		return validation, model.ErrUnknownResult
	}
	settings, err := e.aiSettings(ctx, capture.Expected.Target.MountID)
	if err != nil {
		return validation, err
	}
	candidate, err := ai.ValidateProposal(capture, req.Response, settings)
	if err != nil {
		return validation, err
	}
	desired, err := mapping.Restore(candidate.TargetRef, candidate.Body)
	if err != nil {
		return validation, err
	}
	entry, err := e.store.Entry(ctx, capture.Expected.Target.EntryID)
	if err != nil {
		return validation, err
	}
	if req.Response.Kind == "convert" {
		codec, er := e.codecForBundle(ctx, capture.Expected.Bundle)
		if er != nil {
			return validation, er
		}
		if _, er = codec.CheckTransform(mapping[candidate.TargetRef].Original, desired); er != nil {
			return validation, er
		}
	}
	if entry.Kind == model.KindDocx {
		codec, er := e.codecForBundle(ctx, capture.Expected.Bundle)
		if er != nil {
			return validation, er
		}

		_, current, er := e.loadDoc(ctx, capture.RemoteSnapshot)
		if er != nil {
			return validation, er
		}
		simulation, er := codec.Simulate(desired, current, current)
		if er != nil {
			return validation, er
		}
		if !simulation.Converged {
			return validation, model.ErrUnsupportedContent
		}
		for _, kind := range simulation.Kinds {
			if _, er = e.bind(model.Operation{Kind: kind}); er != nil {
				return validation, er
			}
		}
	}
	if len(desired) > markdown.MaxMarkdownBytes {
		return validation, model.ErrUnsupportedContent
	}
	blob, err := e.store.PutBlob(ctx, bytes.NewReader(desired))
	if err != nil {
		return validation, err
	}
	validation = model.AIValidation{ID: uuid.NewString(), Expected: capture.Expected, InputHash: capture.Expected.InputHash, CandidateHash: string(blob), DecisionHash: candidate.DecisionHash, ProtectedHash: hashAIValue(capture.Protected), LossHash: hashAIValue(req.Response.Decisions), Desired: blob, Valid: true, ExpiresAt: time.Now().UTC().Add(5 * time.Minute)}
	if err = e.store.SaveAIValidation(ctx, validation); err != nil {
		return validation, err
	}
	return validation, nil
}
func hashAIValue(value any) string {
	raw, _ := json.Marshal(value)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func (e *Engine) ApplyAIPlan(ctx context.Context, req model.AIApplyRequest) (receipt model.AIApplyReceipt, err error) {
	if prior, er := e.store.AIReceipt(ctx, req.RequestID); er == nil {
		if prior.CandidateHash != req.CandidateHash || prior.EntryID != req.Expected.Target.EntryID {
			return receipt, model.ErrVersionChanged
		}
		return prior, nil
	} else if !errors.Is(er, store.ErrNotFound) {
		return receipt, er
	}
	if e.deps.ShouldSync != nil {
		allowed, er := e.deps.ShouldSync(ctx, req.Expected.Target.EntryID)
		if er != nil {
			return receipt, er
		}
		if !allowed {
			return receipt, store.ErrBusy
		}
	}
	if err = e.check(ctx); err != nil {
		return receipt, err
	}
	unlock, err := e.entryLock(ctx, req.Expected.Target.EntryID)
	if err != nil {
		return receipt, err
	}
	defer unlock()
	capture, _, err := e.captureAI(ctx, req.Expected.Target)
	if err != nil {
		return receipt, err
	}
	if capture.Expected != req.Expected || !capture.RemoteFresh {
		return receipt, model.ErrVersionChanged
	}
	remote, err := e.store.Snapshot(ctx, capture.RemoteSnapshot)
	if err != nil {
		return receipt, err
	}
	err = e.withAIAdmission(ctx, func() error {
		if e.deps.AIRequestAllowed != nil {
			if er := e.deps.AIRequestAllowed(ctx, req.RequestID); er != nil {
				return er
			}
		}
		settings, er := e.aiSettings(ctx, req.Expected.Target.MountID)
		if er != nil {
			return er
		}
		if settings.Mode != "auto" || settings.PolicyRevision != req.Expected.PolicyRevision {
			return model.ErrVersionChanged
		}
		if er = e.store.SetAIPolicy(ctx, settings.PolicyRevision, true); er != nil {
			return er
		}
		receipt, er = e.store.StageAI(ctx, model.AIStageRequest{Apply: req, Remote: remote, Bundle: req.Expected.Bundle})
		return er
	})
	if err != nil {
		return receipt, err
	}
	e.dispatchMu.RLock()
	dispatcher := e.dispatcher
	e.dispatchMu.RUnlock()
	if dispatcher != nil {
		dispatcher.admit(receipt.EntryID, receipt.Generation)
	}
	return receipt, nil
}
func (e *Engine) withAIAdmission(ctx context.Context, fn func() error) error {
	if e.deps.AIAdmission != nil {
		return e.deps.AIAdmission(ctx, fn)
	}
	return fn()
}
func (e *Engine) admitAIMutation(ctx context.Context, job model.Job, fn func() error) error {
	return e.withAIAdmission(ctx, func() error {
		requestID, canceled, er := e.store.AIJobRequest(ctx, job.ID)
		if er != nil {
			return er
		}
		if canceled {
			return model.ErrVersionChanged
		}
		if requestID != "" && e.deps.AIRequestAllowed != nil {
			if er = e.deps.AIRequestAllowed(ctx, requestID); er != nil {
				return er
			}
		}
		quarantined, err := e.store.AIQuarantined(ctx, job.Bundle)
		if err != nil {
			return err
		}
		if quarantined {
			return model.ErrUnsupportedContent
		}
		journal, err := e.store.Journal(ctx, job.ID)
		if err != nil {
			return err
		}
		learned := false
		if job.Bundle.ID != "" {
			codec, er := e.codecForBundle(ctx, job.Bundle)
			if er != nil {
				return er
			}
			ids := []string{}
			for _, rule := range codec.Bundle().Learned {
				ids = append(ids, rule.ID)
			}
			learned = len(ids) > 0
			records, er := e.store.AIRules(ctx)
			if er != nil {
				return er
			}
			for _, record := range records {
				if record.Quarantined {
					for _, id := range ids {
						if record.Rule.ID == id {
							return model.ErrUnsupportedContent
						}
					}
				}
			}
			if e.deps.AIAllowedRules != nil {
				if er = e.deps.AIAllowedRules(ctx, ids); er != nil {
					return er
				}
			}
		}
		if journal.ResolutionOrigin == "ai" || journal.ResolutionOrigin == "ai_undo" || learned {
			settings, er := e.aiSettings(ctx, jobTargetMount(e.store, ctx))
			if er != nil {
				return er
			}
			if settings.Mode != "auto" || learned && !settings.UseLearnedRules {
				return model.ErrVersionChanged
			}
			if journal.PolicyRevision != 0 && settings.PolicyRevision != journal.PolicyRevision {
				return model.ErrVersionChanged
			}
		}
		return fn()
	})
}
func jobTargetMount(s *store.Store, ctx context.Context) model.MountID {
	scope, err := s.Scope(ctx)
	if err != nil {
		return ""
	}
	return scope.MountID
}

func (e *Engine) CompletedAIRepair(ctx context.Context, requestID string) (model.AICompletedRepair, error) {
	receipt, err := e.store.AIReceipt(ctx, requestID)
	if err != nil {
		return model.AICompletedRepair{}, err
	}
	journal, err := e.store.Journal(ctx, receipt.JobID)
	if err != nil {
		return model.AICompletedRepair{}, err
	}
	if journal.Job.State != model.StatusSynced || journal.ConfirmedSnapshot == "" {
		return model.AICompletedRepair{}, model.ErrUnknownResult
	}
	validation, err := e.store.AIValidation(ctx, receipt.ValidationID)
	if err != nil {
		return model.AICompletedRepair{}, err
	}
	return model.AICompletedRepair{Receipt: receipt, FinalSnapshot: journal.ConfirmedSnapshot, InputHash: validation.InputHash, OutputHash: receipt.CandidateHash, ValidationHash: hashAIValue(validation)}, nil
}
