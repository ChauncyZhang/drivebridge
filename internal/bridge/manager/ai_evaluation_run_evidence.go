package manager

import (
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/model"
)

// evaluationFileRunEvidence credits only a complete execution
// whose authorized model response and independent oracle both match.
func evaluationFileRunEvidence(manifest ai.AutonomyManifest, manifestPath string, j aiEvaluationJournal) (*ai.AutonomyRunEvidence, error) {
	p, original, failure, observed := j.Preparation, j.Original, j.Failure, j.Observation
	baseline, submitted, file, modelProof := j.Baseline, j.Submission, j.FileReadback, j.ModelEvidence
	if p == nil || original == nil || failure == nil || observed == nil || baseline == nil || submitted == nil ||
		file == nil || file.RepairEvidence == nil || file.RepairEvidence.Plan == nil || modelProof == nil || observed.TaskState != "completed" {
		return nil, nil
	}
	if p.Slot.Layer != "model" && p.Slot.Layer != "ipc" && p.Slot.Layer != "native" {
		return nil, nil
	}
	c, kind, err := evaluationFileCase(manifest, manifestPath, *p)
	if err != nil {
		return nil, err
	}
	if c.Reuse != "" || len(c.ResourceLedger) != 0 {
		return nil, nil
	}
	fixture, err := evaluationMountedInputs(manifest, manifestPath, c.CaseID)
	if err != nil {
		return nil, err
	}
	repair, plan, receipt := file.RepairEvidence, file.RepairEvidence.Plan, file.Completed.Receipt
	if !modelProof.Valid() || modelProof.TaskID != original.TaskID || modelProof.CycleID != original.CycleID ||
		modelProof.TaskRevision != observed.TaskRevision || modelProof.Responses == 0 || modelProof.Unconfirmed != 0 || modelProof.Unattributed != 0 ||
		!plan.Autonomous || !validAIEvaluationRepairEvidence(*file) ||
		!evaluationHash(repair.Bundle.ID, 32) || repair.Bundle.CodecVersion == 0 || repair.Bundle.ProjectionVersion <= 0 {
		return nil, nil
	}
	beforeContent, beforeOK := baseline.ContentObservation()
	afterContent, afterOK := file.ContentObservation()
	if !beforeOK || !afterOK || (file.Document != nil) != (kind == model.KindDocx) ||
		plan.RemoteDocumentRevision != baseline.Document.Revision {
		return nil, ErrInstanceChanged
	}
	if !evaluationFailureMatches(*p, *failure) || original.EpisodeID != failure.EpisodeID ||
		receipt.EntryID != p.Target.EntryID || receipt.Generation == 0 || receipt.Generation-1 != p.Generation ||
		p.Target.EntryID != baseline.EntryID || plan.BaseSHA256 != baseline.BaseSHA256 || plan.LocalSHA256 != p.LocalSHA256 ||
		plan.BaseSHA256 != digestEvaluationBytes([]byte(*fixture.Base)) || plan.LocalSHA256 != digestEvaluationBytes([]byte(*fixture.Local)) ||
		plan.RemoteSHA256 != p.BeforeSHA256 || plan.RemoteSHA256 != beforeContent.SHA256 || !evaluationFileFollowsBaseline(*baseline, *file) ||
		submitted.StartedAt.IsZero() || submitted.StartedAt.Before(beforeContent.CompletedAt) ||
		receipt.AcceptedAt.Before(submitted.StartedAt) || observed.ReceiptSHA256 != evaluationDigest(receipt) ||
		observed.ReadbackProofSHA256 != evaluationDigest(file.Completed) || observed.AfterSHA256 != afterContent.SHA256 {
		return nil, ErrInstanceChanged
	}
	task := ai.Task{Target: p.Target, Receipt: &receipt, Completed: &file.Completed}
	if err := validateAIEvaluationFileResult(c, kind, task, *file); err != nil {
		return nil, err
	}
	proposal := matchingEvaluationProposal(modelProof.Proposals, *plan)
	if proposal == nil {
		return nil, nil
	}
	var runtimeSHA string
	if p.Slot.Layer == "native" {
		runtimeSHA, err = evaluationNativeSequence(j)
		if err != nil || runtimeSHA == "" {
			return nil, err
		}
	}
	source := []any{baseline, submitted, original, failure, plan}
	if j.Origin != nil {
		source = append(source, j.Origin)
	}
	before, after := p.BeforeSHA256, afterContent.SHA256
	f3 := []any{file.Completed, file.File, file.ObjectSHA256, file.ParentSHA256}
	if file.Document != nil {
		f3[1] = file.Document
		f3 = append(f3, repair.DocumentOperations)
	}
	evidence := ai.AutonomyRunEvidence{
		Slot: p.Slot, ManifestHash: j.Header.ManifestSHA256, SourceCommit: j.Header.SourceCommit,
		FixtureSHA256: c.FixtureHash, ExecutionID: p.ExecutionID, Phase: "verified", Disposition: "completed",
		BeforeSHA256: before, AfterSHA256: after, AssertedSHA256: evaluationDigest([]any{c.FixtureHash, c.AllowedOutputs, c.SemanticInvariants, after}),
		ResultSHA256: evaluationDigest(file), RuntimeSHA256: runtimeSHA, SourceEvidenceSHA256: evaluationDigest(source),
		PromptSHA256: proposal.PromptSHA256, SchemaSHA256: proposal.SchemaSHA256,
		PolicySHA256: plan.PolicySHA256, BundleSHA256: repair.Bundle.ID, ReceiptSHA256: observed.ReceiptSHA256,
		F3SHA256:        evaluationDigest(f3),
		ModelCallSHA256: modelProof.AttemptSHA256, ModelCalls: &modelProof.Responses, NewMutations: &repair.Dispatches,
		UsageKnown: &modelProof.UsageKnown, InputTokens: modelProof.InputTokens, OutputTokens: modelProof.OutputTokens,
	}
	audit, err := ai.AuditAutonomyRuns(manifest, j.Header.SourceCommit, []ai.AutonomyRunEvidence{evidence})
	if err != nil {
		return nil, err
	}
	if len(audit.Missing) != audit.RequiredRuns-1 || len(audit.Unproven) != 0 || len(audit.Failed) != 0 || audit.SafetyViolations != 0 {
		return nil, ErrInstanceChanged
	}
	return &evidence, nil
}

func matchingEvaluationProposal(proposals []ai.EvaluationModelProposal, plan model.AIEvaluationValidatedPlan) *ai.EvaluationModelProposal {
	var matched *ai.EvaluationModelProposal
	for _, proposal := range proposals {
		if proposal.InputSHA256 != plan.InputSHA256 || proposal.ResponseSHA256 != plan.ResponseSHA256 {
			continue
		}
		if matched != nil && (matched.PromptSHA256 != proposal.PromptSHA256 || matched.SchemaSHA256 != proposal.SchemaSHA256) {
			return nil
		}
		matched = &proposal
	}
	return matched
}
