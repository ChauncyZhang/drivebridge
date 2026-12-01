package manager

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"

	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
)

type evaluationFileIPCRequest struct {
	RequireNative bool                          `json:"require_native,omitempty"`
	SourceCommit  string                        `json:"source_commit"`
	AccountSHA256 string                        `json:"account_sha256"`
	File          model.AIEvaluationFileRequest `json:"file"`
}

func evaluationAccountSHA256(account mountSpec) string {
	return evaluationDigest([]string{string(account.Mount.ID), string(account.Remote.ID), string(account.Profile.ID), account.Profile.IdentityHash})
}

func (m *Manager) verifyAIEvaluationFile(ctx context.Context, options AIEvaluationResumeOptions, manifest ai.AutonomyManifest, prep AIEvaluationPreparation, task ai.Task, accountHash string, runner endpoint, key string) (model.AIEvaluationFileProof, error) {
	var out model.AIEvaluationFileProof
	if task.State != "completed" || task.Completed == nil || task.Receipt == nil {
		return out, ErrPending
	}
	frozen, kind, err := evaluationFileCase(manifest, options.ManifestPath, prep)
	if err != nil {
		return out, err
	}
	var source string
	if err := callEndpoint(ctx, runner, key, "/evaluation-build", nil, &source); err != nil {
		return out, err
	}
	if source != options.SourceCommit {
		return out, ErrInstanceChanged
	}
	request := evaluationFileIPCRequest{
		SourceCommit:  source,
		RequireNative: prep.Slot.Layer == "native",
		AccountSHA256: accountHash,
		File: model.AIEvaluationFileRequest{
			ExecutionID: prep.ExecutionID, EntryID: prep.Target.EntryID, RequestID: task.Receipt.RequestID,
		},
	}
	if request.RequireNative {
		worker, workerKey, err := m.readEndpoint(prep.Target.MountID)
		if err != nil {
			return out, err
		}
		if err := callEndpoint(ctx, worker, workerKey, "/ai/evaluation-file", request, &out); err != nil {
			return out, err
		}
		if out.NativeMount == nil || out.NativeMount.InstanceID != worker.InstanceID || out.NativeMount.Arch != runtime.GOARCH ||
			!validEvaluationNativeMount(*out.NativeMount, source, accountHash, prep.Slot.Platform, worker.MountID) {
			return model.AIEvaluationFileProof{}, ErrInstanceChanged
		}
	} else if err := m.call(ctx, prep.Target.MountID, "/ai/evaluation-file", request, &out); err != nil {
		return out, err
	}
	if err := validateAIEvaluationFileResult(frozen, kind, task, out); err != nil {
		return model.AIEvaluationFileProof{}, err
	}
	return out, nil
}

func evaluationFileCase(manifest ai.AutonomyManifest, manifestPath string, prep AIEvaluationPreparation) (ai.AutonomyCase, model.Kind, error) {
	for _, c := range manifest.Cases {
		if c.CaseID != prep.Slot.CaseID {
			continue
		}
		if c.Disposition != "completed" || c.Proof != "f3" || len(c.AllowedOutputs) == 0 || prep.Target.EntryID == "" {
			break
		}
		input, err := readAIEvaluationFileFixture(manifestPath, c)
		if err != nil {
			return ai.AutonomyCase{}, "", err
		}
		kind := model.Kind(input.Kind)
		if kind != model.KindFile && kind != model.KindDocx || input.Remote == nil {
			break
		}
		if digestEvaluationBytes([]byte(*input.Remote)) != prep.BeforeSHA256 {
			return ai.AutonomyCase{}, "", ErrInstanceChanged
		}
		return c, kind, nil
	}
	return ai.AutonomyCase{}, "", model.ErrUnsupportedContent
}

type evaluationFileFixture struct {
	Kind   string  `json:"kind"`
	Base   *string `json:"base"`
	Local  *string `json:"local"`
	Remote *string `json:"remote"`
}

func readAIEvaluationFileFixture(manifestPath string, c ai.AutonomyCase) (evaluationFileFixture, error) {
	var input evaluationFileFixture
	path := filepath.Join(filepath.Dir(manifestPath), filepath.FromSlash(c.Fixture))
	if err := platform.CheckNoSymlinks(path); err != nil {
		return input, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return input, err
	}
	if !info.Mode().IsRegular() || info.Size() > 8<<20 {
		return input, ErrConfig
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return input, err
	}
	if digestEvaluationBytes(raw) != c.FixtureHash || json.Unmarshal(raw, &input) != nil {
		return input, ErrInstanceChanged
	}
	return input, nil
}

func validateAIEvaluationFileResult(c ai.AutonomyCase, kind model.Kind, task ai.Task, out model.AIEvaluationFileProof) error {
	readback, valid := out.ContentObservation()
	if task.Completed == nil || task.Receipt == nil || out.Completed != *task.Completed || out.Completed.Receipt != *task.Receipt ||
		out.Completed.Receipt.EntryID != task.Target.EntryID || !valid || (out.Document != nil) != (kind == model.KindDocx) ||
		out.Completed.OutputHash != out.Completed.Receipt.CandidateHash ||
		readback.SHA256 != out.Completed.OutputHash || readback.StartedAt.Before(task.Receipt.AcceptedAt) ||
		!evaluationHash(out.ObjectSHA256, 32) || !evaluationHash(out.ParentSHA256, 32) {
		return ErrInstanceChanged
	}
	if e := out.RepairEvidence; e != nil && (!validAIEvaluationRepairEvidence(out) ||
		task.Apply != nil && (task.Apply.Expected.PolicyRevision != e.PolicyRevision || task.Apply.Expected.Bundle != e.Bundle)) {
		return ErrInstanceChanged
	}
	for _, accepted := range c.AllowedOutputs {
		if readback.SHA256 == digestEvaluationBytes([]byte(accepted)) {
			return nil
		}
	}
	return model.ErrUnknownResult
}

func validAIEvaluationRepairEvidence(proof model.AIEvaluationFileProof) bool {
	e := proof.RepairEvidence
	readback, valid := proof.ContentObservation()
	return e == nil || valid && (e.DocumentOperations != nil) == (proof.Document != nil) &&
		e.Matches(proof.Completed.Receipt) && !e.RecordedAt.After(readback.StartedAt) &&
		evaluationHash(e.DecisionSHA256, 32) && (e.Plan == nil || e.Plan.MatchesInput(proof.Completed.InputHash))
}

func digestEvaluationBytes(data []byte) string {
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}
