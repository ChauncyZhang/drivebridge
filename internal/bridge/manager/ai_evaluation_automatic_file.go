package manager

import (
	"context"

	"github.com/google/uuid"

	"github.com/rclone/rclone/internal/bridge/ai"
)

func (r AIEvaluationResumeRequest) manualStep() bool {
	return r.Prepare != nil || r.PrepareFile != nil || r.ProvisionFile != nil || r.SubmitFile || r.AttachTaskID != "" || r.VerifyFile
}

// bindAutomaticEvaluationFile saves the selected run before consulting
// the budget or issuing any scoped fixture operation.
func bindAutomaticEvaluationFile(options AIEvaluationResumeOptions, manifest ai.AutonomyManifest, j *aiEvaluationJournal, requested *AIEvaluationFilePreparation) error {
	run := *requested
	if !eligibleAIEvaluationSlot(manifest, run.Slot) || run.ExecutionID != "" && !validID(run.ExecutionID) {
		return ErrConfig
	}
	if original, exists := evaluationJournalRun(*j); exists {
		if run.ExecutionID == "" {
			run.ExecutionID = original.ExecutionID
		}
		if original != run {
			return ErrPending
		}
	}
	if j.Preparation != nil && j.Baseline == nil {
		return ErrPending
	}
	if j.RunFile != nil || j.RunEvidence != nil {
		return nil
	}
	if _, err := evaluationMountedInputs(manifest, options.ManifestPath, requested.Slot.CaseID); err != nil {
		return err
	}
	if run.ExecutionID == "" {
		run.ExecutionID = uuid.NewString()
	}
	j.RunFile = &run
	return atomicJSON(options.JournalPath, j)
}

func (m *Manager) prepareAutomaticEvaluationFile(ctx context.Context, options AIEvaluationResumeOptions, manifest ai.AutonomyManifest, account mountSpec, j *aiEvaluationJournal) (string, error) {
	if j.Provision == nil || j.Provision.MountBaseline == nil {
		return m.provisionAIEvaluationFile(ctx, options, manifest, account, *j.RunFile, j)
	}
	state, err := m.prepareAIEvaluationFile(ctx, options, manifest, account, *j.RunFile, j)
	if err == nil && state == "" {
		state = "awaiting_fixture_save"
	}
	return state, err
}
