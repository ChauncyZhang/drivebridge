package syncer

import (
	"context"
	"github.com/rclone/rclone/internal/bridge/model"
)

func (e *Engine) canonicalAICycle(ctx context.Context, target model.AITarget, job model.Job) (model.AITarget, error) {
	if job.ID != "" {
		request, _, err := e.store.AIJobRequest(ctx, job.ID)
		if err != nil {
			return target, err
		}
		if request != "" {
			receipt, er := e.store.AIReceipt(ctx, request)
			if er != nil {
				return target, er
			}
			validation, er := e.store.AIValidation(ctx, receipt.ValidationID)
			if er != nil {
				return target, er
			}
			target.DiagnosticCycle = validation.Expected.Target.DiagnosticCycle
			if target.DiagnosticCycle == "" {
				target.DiagnosticCycle = string(validation.Expected.Target.JobID)
			}
			return target, nil
		}
		if target.ConflictID != "" {
			target.DiagnosticCycle = string(target.ConflictID)
			return target, nil
		}
		journal, err := e.store.Journal(ctx, job.ID)
		if err != nil {
			return target, err
		}
		target.DiagnosticCycle = string(job.ID)
		if journal.Online != nil && journal.Online.CycleID != "" {
			target.DiagnosticCycle = journal.Online.CycleID
		}
		return target, nil
	}
	if target.ConflictID != "" {
		target.DiagnosticCycle = string(target.ConflictID)
	}
	return target, nil
}
