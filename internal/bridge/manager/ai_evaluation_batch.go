package manager

import (
	"context"
	"errors"
	"path/filepath"
	"time"

	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
)

type AIEvaluationFileBatchReport struct {
	AIEvaluationAuditReport
	State    string                    `json:"state"`
	Eligible int                       `json:"eligible_file_runs"`
	Selected *ai.AutonomyRunSlot       `json:"selected_slot,omitempty"`
	Active   *AIEvaluationResumeStatus `json:"active,omitempty"`
}

type evaluationBatchJournal struct {
	path    string
	run     AIEvaluationFilePreparation
	local   bool
	settled bool
}

// AdvanceAIEvaluationFileBatch advances at most one frozen run through the
// ordinary per-run entrypoint. Its reports still audit the entire manifest.
func (m *Manager) AdvanceAIEvaluationFileBatch(ctx context.Context, options AIEvaluationResumeOptions) (AIEvaluationFileBatchReport, error) {
	var out AIEvaluationFileBatchReport
	dir := options.JournalPath
	if !filepath.IsAbs(dir) {
		return out, ErrConfig
	}
	if err := platform.CheckNoSymlinks(dir); err != nil {
		return out, err
	}
	lock, err := privateLock(filepath.Join(dir, ".file-batch.lock"))
	if err != nil {
		return out, err
	}
	locked, err := lock.TryLockContext(ctx, 15*time.Millisecond)
	if err != nil || !locked {
		return out, errors.Join(ErrPending, err)
	}
	defer lock.Unlock()

	out.AIEvaluationAuditReport, err = m.AuditAIEvaluation(ctx, options, nil)
	if err != nil {
		return out, err
	}
	if out.Passed {
		out.State = "batch_verified"
		return out, nil
	}
	manifest, _, err := loadEvaluationManifest(options.ManifestPath)
	if err != nil {
		return out, err
	}
	eligible, err := evaluationBatchSlots(manifest, options.ManifestPath)
	if err != nil {
		return out, err
	}
	out.Eligible = len(eligible)
	journals, err := m.evaluationBatchJournals(ctx, options, manifest, out.ManifestSHA256)
	if err != nil {
		return out, err
	}

	// Respect any existing, unfinished local run before selecting by the
	// frozen order. A completed task without independent proof remains open.
	for _, required := range ai.RequiredAutonomyRuns(manifest) {
		if existing, ok := journals[required.Slot]; ok && existing.local && !existing.settled {
			return m.advanceBatchRun(ctx, options, out, existing)
		}
	}
	for _, slot := range eligible {
		if _, used := journals[slot]; !used {
			path := filepath.Join(dir, evaluationDigest(slot)+".json")
			return m.advanceBatchRun(ctx, options, out, evaluationBatchJournal{path: path, run: AIEvaluationFilePreparation{Slot: slot}})
		}
	}
	out.State = "awaiting_remaining_evidence"
	return out, nil
}

func evaluationBatchSlots(manifest ai.AutonomyManifest, path string) ([]ai.AutonomyRunSlot, error) {
	files := make(map[string]bool)
	for _, c := range manifest.Cases {
		if c.Disposition != "completed" || c.Proof != "f3" || c.Reuse != "" || len(c.ResourceLedger) != 0 {
			continue
		}
		if _, err := evaluationMountedInputs(manifest, path, c.CaseID); err != nil {
			if errors.Is(err, model.ErrUnsupportedContent) {
				continue
			}
			return nil, err
		}
		files[c.CaseID] = true
	}
	var eligible []ai.AutonomyRunSlot
	for _, run := range ai.RequiredAutonomyRuns(manifest) {
		if files[run.Slot.CaseID] && eligibleAIEvaluationSlot(manifest, run.Slot) {
			eligible = append(eligible, run.Slot)
		}
	}
	return eligible, nil
}

func (m *Manager) evaluationBatchJournals(ctx context.Context, options AIEvaluationResumeOptions, manifest ai.AutonomyManifest, manifestHash string) (map[ai.AutonomyRunSlot]evaluationBatchJournal, error) {
	account, err := m.evaluationAccount(ctx)
	if err != nil {
		return nil, err
	}
	header := aiEvaluationHeader{1, manifestHash, options.SourceCommit, hashConfig(m.ConfigFile()), evaluationAccountSHA256(account)}
	origin := evaluationOrigin(account)
	paths, err := evaluationAuditPaths(options.JournalPath, nil, len(ai.RequiredAutonomyRuns(manifest)))
	if err != nil {
		return nil, err
	}
	journals := make(map[ai.AutonomyRunSlot]evaluationBatchJournal, len(paths))
	for _, path := range paths {
		j, err := decodeAIEvaluationJournal(path)
		if err != nil {
			return nil, err
		}
		run, ok := evaluationJournalRun(j)
		if !ok {
			continue
		}
		if _, duplicate := journals[run.Slot]; duplicate {
			return nil, ErrInstanceChanged
		}
		local := j.Header == header && (j.Origin == nil || *j.Origin == origin)
		journals[run.Slot] = evaluationBatchJournal{path: path, run: run, local: local && eligibleAIEvaluationSlot(manifest, run.Slot), settled: evaluationBatchSettled(j)}
	}
	return journals, nil
}

func evaluationBatchSettled(j aiEvaluationJournal) bool {
	if j.RunEvidence != nil {
		return true
	}
	if j.Observation != nil {
		switch j.Observation.TaskState {
		case "canceled", "stopped", "stale", "resolved_by_rule", "resolved_by_followup":
			return true
		}
	}
	return false
}

func (m *Manager) advanceBatchRun(ctx context.Context, options AIEvaluationResumeOptions, out AIEvaluationFileBatchReport, selected evaluationBatchJournal) (AIEvaluationFileBatchReport, error) {
	single := options
	single.JournalPath = selected.path
	active, err := m.ResumeAIEvaluation(ctx, single, AIEvaluationResumeRequest{RunFile: &selected.run})
	if err != nil {
		return out, err
	}
	out.Selected, out.Active, out.State = &selected.run.Slot, &active, active.State
	out.AIEvaluationAuditReport, err = m.AuditAIEvaluation(ctx, options, nil)
	return out, err
}
