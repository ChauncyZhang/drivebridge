package manager

import (
	"context"
	"math"

	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/model"
)

type AIEvaluationFilePreparation struct {
	Slot        ai.AutonomyRunSlot `json:"slot"`
	ExecutionID string             `json:"execution_id"`
}

type evaluationBaselineIPCRequest struct {
	SourceCommit  string                            `json:"source_commit"`
	AccountSHA256 string                            `json:"account_sha256"`
	Baseline      model.AIEvaluationBaselineRequest `json:"baseline"`
}

func (m *Manager) prepareAIEvaluationFile(ctx context.Context, options AIEvaluationResumeOptions, manifest ai.AutonomyManifest, account mountSpec, request AIEvaluationFilePreparation, journal *aiEvaluationJournal) error {
	if !validID(request.ExecutionID) || !eligibleAIEvaluationSlot(manifest, request.Slot) {
		return ErrConfig
	}
	if p := journal.Provision; p != nil && (p.Run != request || p.Base == nil) {
		return ErrPending
	}
	if prior := journal.Preparation; prior != nil {
		if journal.Baseline == nil || prior.Slot != request.Slot || prior.ExecutionID != request.ExecutionID {
			return ErrPending
		}
		return nil
	}
	payload, err := evaluationMountedInputs(manifest, options.ManifestPath, request.Slot.CaseID)
	if err != nil {
		return err
	}
	baseHash, remoteHash := digestEvaluationBytes([]byte(*payload.Base)), digestEvaluationBytes([]byte(*payload.Remote))
	var runnerSource string
	if err := m.callAI(ctx, "/evaluation-build", nil, &runnerSource); err != nil {
		return err
	}
	if runnerSource != options.SourceCommit {
		return ErrInstanceChanged
	}
	var baseline model.AIEvaluationFileBaseline
	check := evaluationBaselineIPCRequest{SourceCommit: runnerSource, AccountSHA256: journal.Header.AccountSHA256,
		Baseline: model.AIEvaluationBaselineRequest{ExecutionID: request.ExecutionID, BaseSHA256: baseHash, RemoteSHA256: remoteHash}}
	if err := m.call(ctx, account.Mount.ID, "/ai/evaluation-baseline", check, &baseline); err != nil {
		return err
	}
	if !validAIEvaluationBaseline(baseline) || baseline.BaseSHA256 != baseHash || baseline.File.SHA256 != remoteHash {
		return ErrInstanceChanged
	}
	if p := journal.Provision; p != nil && !evaluationBaselineMatchesProvision(baseline, *p.Base) {
		return ErrInstanceChanged
	}
	prepared := AIEvaluationPreparation{Slot: request.Slot, ExecutionID: request.ExecutionID, BeforeSHA256: remoteHash,
		LocalSHA256: digestEvaluationBytes([]byte(*payload.Local)), Generation: baseline.Generation + 1,
		Target: model.AITarget{Type: "file_entry", MountID: account.Mount.ID, ProfileID: account.Profile.ID, EntryID: baseline.EntryID}}
	if !validEvaluationPreparation(manifest, account, prepared) {
		return ErrInstanceChanged
	}
	journal.Baseline, journal.Preparation = &baseline, &prepared
	return atomicJSON(options.JournalPath, journal)
}

func evaluationMountedInputs(manifest ai.AutonomyManifest, path, caseID string) (evaluationFileFixture, error) {
	for _, c := range manifest.Cases {
		if c.CaseID != caseID {
			continue
		}
		if c.Bucket != "merge" && c.Bucket != "format" {
			break
		}
		values, err := readAIEvaluationFileFixture(path, c)
		if err != nil {
			return values, err
		}
		if values.Kind == string(model.KindFile) && values.Base != nil && values.Local != nil && values.Remote != nil &&
			*values.Base != *values.Local {
			return values, nil
		}
		break
	}
	return evaluationFileFixture{}, model.ErrUnsupportedContent
}

func validAIEvaluationBaseline(b model.AIEvaluationFileBaseline) bool {
	return validID(string(b.EntryID)) && b.Generation < math.MaxUint64 && validID(string(b.SnapshotID)) &&
		evaluationHash(b.BaseSHA256, 32) && b.File.Kind == model.FileIdentityObservation && b.File.Validate() == nil &&
		evaluationHash(b.ObjectSHA256, 32) && evaluationHash(b.ParentSHA256, 32)
}

func evaluationFileFollowsBaseline(b model.AIEvaluationFileBaseline, proof model.AIEvaluationFileProof) bool {
	return proof.ObjectSHA256 == b.ObjectSHA256 && proof.ParentSHA256 == b.ParentSHA256 &&
		proof.File.ObservationID != b.File.ObservationID && !proof.File.StartedAt.Before(b.File.CompletedAt)
}

func evaluationBaselineMatchesProvision(b model.AIEvaluationFileBaseline, base AIEvaluationProvisionedBase) bool {
	return b.BaseSHA256 == base.File.SHA256 && b.ObjectSHA256 == base.ObjectSHA256 && b.ParentSHA256 == base.ParentSHA256 &&
		b.File.ObservationID != base.File.ObservationID && !b.File.StartedAt.Before(base.File.CompletedAt)
}
