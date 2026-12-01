package manager

import (
	"context"
	"strings"

	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/model"
)

type evaluationFailureIPCRequest struct {
	SourceCommit  string                           `json:"source_commit"`
	AccountSHA256 string                           `json:"account_sha256"`
	Source        model.AIEvaluationFailureRequest `json:"source"`
}

type evaluationOriginalIPCRequest struct {
	Scope        ai.FailureScope `json:"scope"`
	Failure      model.AIFailure `json:"failure"`
	SourceCommit string          `json:"source_commit,omitempty"`
}

func (m *Manager) readAIEvaluationModelEvidence(ctx context.Context, account mountSpec, journal *aiEvaluationJournal, task ai.Task) error {
	if journal.Failure == nil || task.OriginalFailure == nil || !task.OriginalFailure.Evaluation {
		return nil
	}
	scope := ai.FailureScope{ConfigID: journal.Header.ConfigID, MountID: account.Mount.ID, ProfileID: account.Profile.ID, IdentityHash: account.Profile.IdentityHash}
	req := evaluationOriginalIPCRequest{Scope: scope, Failure: *journal.Failure, SourceCommit: journal.Header.SourceCommit}
	var evidence *ai.EvaluationModelEvidence
	if err := m.callAI(ctx, "/evaluation-model-evidence", req, &evidence); err != nil {
		return err
	}
	if evidence == nil || !evidence.Valid() || evidence.TaskID != task.ID || evidence.CycleID != task.CycleID || evidence.TaskRevision != task.Revision {
		return ErrInstanceChanged
	}
	journal.ModelEvidence = evidence
	return nil
}

func (m *Manager) discoverAIEvaluationTask(ctx context.Context, options AIEvaluationResumeOptions, account mountSpec, journal *aiEvaluationJournal) (*ai.Task, error) {
	runner, key, err := m.readAIEndpoint(ctx)
	if err != nil {
		return nil, err
	}
	var runnerSource string
	if err := callEndpoint(ctx, runner, key, "/evaluation-build", nil, &runnerSource); err != nil {
		return nil, err
	}
	if runnerSource != options.SourceCommit {
		return nil, ErrInstanceChanged
	}
	prepared := *journal.Preparation
	if journal.Failure == nil {
		var discovered *model.AIFailure
		request := evaluationFailureIPCRequest{SourceCommit: runnerSource, AccountSHA256: journal.Header.AccountSHA256,
			Source: model.AIEvaluationFailureRequest{ExecutionID: prepared.ExecutionID, Target: prepared.Target, Generation: prepared.Generation,
				LocalSHA256: prepared.LocalSHA256, RequireConflict: evaluationRequiresConflict(prepared)}}
		if err := m.call(ctx, prepared.Target.MountID, "/ai/evaluation-failure", request, &discovered); err != nil {
			return nil, err
		}
		if discovered == nil {
			return nil, nil
		}
		if !evaluationFailureMatches(prepared, *discovered) {
			return nil, ErrInstanceChanged
		}
		journal.Failure = discovered
		// Preserve the observed episode before asking the independent queue.
		// An interrupted intake or a soon-removed worker row cannot substitute it.
		if err := atomicJSON(options.JournalPath, journal); err != nil {
			return nil, err
		}
	}
	var task *ai.Task
	scope := ai.FailureScope{ConfigID: journal.Header.ConfigID, MountID: account.Mount.ID, ProfileID: account.Profile.ID, IdentityHash: account.Profile.IdentityHash}
	req := evaluationOriginalIPCRequest{Scope: scope, Failure: *journal.Failure}
	if err := callEndpoint(ctx, runner, key, "/evaluation-original", req, &task); err != nil {
		return nil, err
	}
	if task == nil {
		return nil, nil
	}
	if !validID(task.ID) {
		return nil, ErrInstanceChanged
	}
	return task, nil
}

func evaluationRequiresConflict(prepared AIEvaluationPreparation) bool {
	// The frozen merge fixtures deliberately exercise a file conflict, not a
	// preceding upload diagnostic for the same saved generation.
	return strings.HasPrefix(prepared.Slot.CaseID, "merge-")
}

func evaluationFailureMatches(prepared AIEvaluationPreparation, failure model.AIFailure) bool {
	from, want := failure.Target, prepared.Target
	return prepared.Generation != 0 && failure.SchemaVersion == 1 && failure.Seq != 0 &&
		failure.Domain == "file" && failure.Generation == prepared.Generation &&
		evaluationHash(failure.EvidenceHash, 32) && evaluationHash(failure.SourceBinding, 32) && failure.EpisodeID != "" &&
		from.Type == want.Type && from.MountID == want.MountID && from.ProfileID == want.ProfileID && from.EntryID == want.EntryID &&
		from.NamespaceID == "" && from.RepositoryID == "" &&
		(!evaluationRequiresConflict(prepared) || from.ConflictID != "") &&
		(want.JobID == "" || from.JobID == want.JobID) && (want.ConflictID == "" || from.ConflictID == want.ConflictID) &&
		(want.DiagnosticCycle == "" || from.DiagnosticCycle == want.DiagnosticCycle)
}
