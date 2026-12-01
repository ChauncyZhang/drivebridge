package manager

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
)

type AIEvaluationResumeOptions struct {
	ManifestPath string
	JournalPath  string
	SourceCommit string
}

type AIEvaluationPreparation struct {
	Slot         ai.AutonomyRunSlot `json:"slot"`
	ExecutionID  string             `json:"execution_id"`
	Target       model.AITarget     `json:"target"`
	Generation   uint64             `json:"generation,omitempty"`
	BeforeSHA256 string             `json:"before_sha256"`
	LocalSHA256  string             `json:"local_sha256,omitempty"`
}

type AIEvaluationResumeRequest struct {
	RunFile       *AIEvaluationFilePreparation
	Prepare       *AIEvaluationPreparation
	PrepareFile   *AIEvaluationFilePreparation
	ProvisionFile *AIEvaluationFilePreparation
	SubmitFile    bool
	AttachTaskID  string
	VerifyFile    bool
}

type AIEvaluationOriginal struct {
	TaskID    string `json:"task_id"`
	OwnerKey  string `json:"owner_key"`
	EpisodeID string `json:"episode_id"`
	CycleID   string `json:"cycle_id"`
}

type AIEvaluationObservation struct {
	TaskRevision        uint64 `json:"task_revision"`
	TaskState           string `json:"task_state"`
	ReceiptSHA256       string `json:"receipt_sha256,omitempty"`
	ReadbackProofSHA256 string `json:"readback_proof_sha256,omitempty"`
	RecoveryProofSHA256 string `json:"recovery_proof_sha256,omitempty"`
	AfterSHA256         string `json:"after_sha256,omitempty"`
}

type AIEvaluationResumeStatus struct {
	SchemaVersion int                             `json:"schema_version"`
	Platform      string                          `json:"platform"`
	State         string                          `json:"state"`
	Preparation   *AIEvaluationPreparation        `json:"preparation,omitempty"`
	Original      *AIEvaluationOriginal           `json:"original,omitempty"`
	Failure       *model.AIFailure                `json:"original_failure,omitempty"`
	Observation   *AIEvaluationObservation        `json:"observation,omitempty"`
	FileReadback  *model.AIEvaluationFileProof    `json:"file_readback,omitempty"`
	Baseline      *model.AIEvaluationFileBaseline `json:"baseline,omitempty"`
	Provision     *AIEvaluationFixtureProvision   `json:"provision,omitempty"`
	Submission    *AIEvaluationSubmission         `json:"submission,omitempty"`
	Budget        *ai.BudgetUsage                 `json:"budget,omitempty"`
	ModelEvidence *ai.EvaluationModelEvidence     `json:"model_evidence,omitempty"`
	RunEvidence   *ai.AutonomyRunEvidence         `json:"run_evidence,omitempty"`
	RunFile       *AIEvaluationFilePreparation    `json:"run_file,omitempty"`
	VerifiedRuns  int                             `json:"verified_runs"`
	Passed        bool                            `json:"passed"`
}

type aiEvaluationHeader struct {
	SchemaVersion  int    `json:"schema_version"`
	ManifestSHA256 string `json:"manifest_sha256"`
	SourceCommit   string `json:"source_commit"`
	ConfigID       string `json:"config_id"`
	AccountSHA256  string `json:"account_sha256"`
}

type aiEvaluationJournal struct {
	Origin        *evaluationJournalOrigin        `json:"origin,omitempty"`
	Header        aiEvaluationHeader              `json:"header"`
	Preparation   *AIEvaluationPreparation        `json:"preparation,omitempty"`
	Original      *AIEvaluationOriginal           `json:"original,omitempty"`
	Failure       *model.AIFailure                `json:"original_failure,omitempty"`
	Observation   *AIEvaluationObservation        `json:"observation,omitempty"`
	FileReadback  *model.AIEvaluationFileProof    `json:"file_readback,omitempty"`
	Baseline      *model.AIEvaluationFileBaseline `json:"baseline,omitempty"`
	Provision     *AIEvaluationFixtureProvision   `json:"provision,omitempty"`
	Submission    *AIEvaluationSubmission         `json:"submission,omitempty"`
	Budget        *ai.BudgetUsage                 `json:"budget,omitempty"`
	ModelEvidence *ai.EvaluationModelEvidence     `json:"model_evidence,omitempty"`
	RunEvidence   *ai.AutonomyRunEvidence         `json:"run_evidence,omitempty"`
	RunFile       *AIEvaluationFilePreparation    `json:"run_file,omitempty"`
}

// ResumeAIEvaluation observes a test slot through the authenticated existing
// runner. An interrupted or unavailable original is kept in the journal.
func (m *Manager) ResumeAIEvaluation(ctx context.Context, options AIEvaluationResumeOptions, request AIEvaluationResumeRequest) (AIEvaluationResumeStatus, error) {
	out := AIEvaluationResumeStatus{SchemaVersion: 1, Platform: runtime.GOOS}
	manual := request.manualStep()
	if request.RunFile != nil && manual {
		return out, ErrConfig
	}
	if !filepath.IsAbs(options.JournalPath) || !evaluationHash(options.SourceCommit, 20) && !evaluationHash(options.SourceCommit, 32) ||
		request.ProvisionFile != nil && (request.Prepare != nil || request.PrepareFile != nil || request.AttachTaskID != "" || request.VerifyFile || request.SubmitFile) ||
		request.Prepare != nil && request.PrepareFile != nil ||
		(request.Prepare != nil || request.PrepareFile != nil) && (request.AttachTaskID != "" || request.VerifyFile || request.SubmitFile) ||
		request.SubmitFile && (request.AttachTaskID != "" || request.VerifyFile) ||
		request.VerifyFile && request.AttachTaskID != "" {
		return out, ErrConfig
	}
	manifest, manifestHash, err := loadEvaluationManifest(options.ManifestPath)
	if err != nil {
		return out, err
	}
	account, err := m.evaluationAccount(ctx)
	if err != nil {
		return out, err
	}
	header := aiEvaluationHeader{1, manifestHash, options.SourceCommit, hashConfig(m.ConfigFile()), evaluationAccountSHA256(account)}
	lock, err := privateLock(options.JournalPath + ".lock")
	if err != nil {
		return out, err
	}
	locked, err := lock.TryLockContext(ctx, 15*time.Millisecond)
	if err != nil {
		return out, err
	}
	if !locked {
		return out, ErrPending
	}
	defer lock.Unlock()
	j, err := readAIEvaluationJournal(options.JournalPath, header)
	if err != nil {
		return out, err
	}
	origin := evaluationOrigin(account)
	if j.Origin != nil && *j.Origin != origin {
		return out, ErrInstanceChanged
	}
	if j.Origin == nil && j.RunEvidence == nil {
		j.Origin = &origin
	}
	if j.Preparation != nil && !validEvaluationPreparation(manifest, account, *j.Preparation) {
		return out, ErrInstanceChanged
	}
	if j.Provision != nil && !eligibleAIEvaluationSlot(manifest, j.Provision.Run.Slot) {
		return out, ErrInstanceChanged
	}
	if request.RunFile != nil {
		if err := bindAutomaticEvaluationFile(options, manifest, &j, request.RunFile); err != nil {
			return out, err
		}
	}
	if j.RunFile != nil && (request.Prepare != nil ||
		request.PrepareFile != nil && *request.PrepareFile != *j.RunFile ||
		request.ProvisionFile != nil && *request.ProvisionFile != *j.RunFile) {
		return out, ErrPending
	}
	automatic := j.RunFile != nil && !manual
	if automatic && !eligibleAIEvaluationSlot(manifest, j.RunFile.Slot) {
		return out, ErrInstanceChanged
	}
	if j.RunEvidence != nil {
		proof, err := evaluationFileRunEvidence(manifest, options.ManifestPath, j)
		if err != nil {
			return out, err
		}
		if proof == nil || evaluationDigest(proof) != evaluationDigest(j.RunEvidence) {
			return out, ErrInstanceChanged
		}
		if request.Prepare != nil || request.PrepareFile != nil || request.ProvisionFile != nil || request.SubmitFile {
			return out, ErrPending
		}
		if request.AttachTaskID != "" && request.AttachTaskID != j.Original.TaskID {
			return out, ErrInstanceChanged
		}
		return evaluationStatus(out, j, "run_verified"), nil
	}
	if automatic && j.Preparation == nil {
		state, err := m.prepareAutomaticEvaluationFile(ctx, options, manifest, account, &j)
		return evaluationStatus(out, j, state), err
	}
	if request.ProvisionFile != nil {
		state, err := m.provisionAIEvaluationFile(ctx, options, manifest, account, *request.ProvisionFile, &j)
		return evaluationStatus(out, j, state), err
	}
	if request.Prepare != nil {
		if j.Provision != nil || request.Prepare.LocalSHA256 != "" || !validEvaluationPreparation(manifest, account, *request.Prepare) {
			return out, ErrConfig
		}
		if j.Preparation != nil && *j.Preparation != *request.Prepare {
			return out, ErrPending
		}
		if j.Preparation == nil {
			j.Preparation = request.Prepare
			// Persist intent before the caller triggers any fixture operation.
			if err := atomicJSON(options.JournalPath, j); err != nil {
				return out, err
			}
		}
	}
	if request.PrepareFile != nil {
		state, err := m.prepareAIEvaluationFile(ctx, options, manifest, account, *request.PrepareFile, &j)
		if err != nil {
			return out, err
		}
		if state != "" {
			return evaluationStatus(out, j, state), nil
		}
	}
	if request.AttachTaskID != "" && (j.Preparation == nil || !validID(request.AttachTaskID)) {
		return out, ErrConfig
	}
	if request.AttachTaskID != "" && j.Preparation.Generation != 0 && j.Original == nil {
		return out, ErrConfig
	}
	if j.Original != nil && request.AttachTaskID != "" && request.AttachTaskID != j.Original.TaskID {
		return out, ErrInstanceChanged
	}
	if request.VerifyFile && j.Original == nil {
		return out, ErrPending
	}
	// After an interrupted automatic save, look for the original failure
	// before considering an independently proven, pre-write deferral.
	var discovered *ai.Task
	checkedOriginal := automatic && j.Submission != nil && j.Submission.SavedAt.IsZero() && j.Failure == nil && j.Original == nil
	if checkedOriginal {
		discovered, err = m.discoverAIEvaluationTask(ctx, options, account, &j)
		if err != nil {
			return out, err
		}
	}
	if (request.SubmitFile || automatic) && j.Failure == nil && j.Original == nil && (j.Submission == nil || j.Submission.SavedAt.IsZero()) {
		state, err := m.submitAIEvaluationFile(ctx, options, manifest, account, &j)
		if err != nil {
			return out, err
		}
		if state != "" && (!automatic || state != "fixture_save_unconfirmed") {
			return evaluationStatus(out, j, state), nil
		}
		if j.Submission != nil && !j.Submission.SavedAt.IsZero() {
			checkedOriginal = false
		}
	}

	// Always read the original task before considering day limits or new work.
	taskID := request.AttachTaskID
	if j.Original != nil {
		taskID = j.Original.TaskID
	}
	if taskID == "" && j.Preparation != nil && j.Preparation.Generation != 0 && !checkedOriginal {
		discovered, err = m.discoverAIEvaluationTask(ctx, options, account, &j)
		if err != nil {
			return out, err
		}
	}
	if discovered != nil {
		taskID = discovered.ID
	}
	out.State = "awaiting_fixture"
	if j.Provision != nil {
		out.State = j.Provision.State
	}
	if j.Preparation != nil {
		out.State = "awaiting_original_task"
	}
	if j.Baseline != nil && j.Failure == nil {
		switch {
		case j.Submission == nil:
			out.State = "awaiting_fixture_save"
		case j.Submission.SavedAt.IsZero():
			out.State = "fixture_save_unconfirmed"
		default:
			out.State = "awaiting_fixture_result"
		}
	}
	if taskID != "" {
		var task ai.Task
		var ep endpoint
		var key string
		if discovered != nil {
			task = *discovered
		} else {
			ep, key, err = m.readAIEndpoint(ctx)
			if err == nil {
				err = callEndpoint(ctx, ep, key, "/task", struct {
					ID string `json:"id"`
				}{taskID}, &task)
			}
		}
		if err != nil {
			if j.Original == nil {
				return out, err
			}
			return evaluationStatus(out, j, "original_task_unavailable"), nil
		}
		if err = observeAIEvaluationTask(&j, taskID, task); err != nil {
			return out, err
		}
		// Save the original owner and receipts even if the budget read then fails.
		if err = atomicJSON(options.JournalPath, j); err != nil {
			return out, err
		}
		out.State = evaluationTaskState(task)
		if j.FileReadback == nil && (request.VerifyFile || j.Baseline != nil && task.State == "completed" && task.Completed != nil) {
			if ep.InstanceID == "" {
				ep, key, err = m.readAIEndpoint(ctx)
			}
			if err == nil {
				var proof model.AIEvaluationFileProof
				proof, err = m.verifyAIEvaluationFile(ctx, options, manifest, *j.Preparation, task, j.Header.AccountSHA256, ep, key)
				if err == nil {
					if b := j.Baseline; b != nil && !evaluationFileFollowsBaseline(*b, proof) {
						return out, ErrInstanceChanged
					}
					j.FileReadback = &proof
					if err = atomicJSON(options.JournalPath, j); err != nil {
						return out, err
					}
				}
			}
			if err != nil && request.VerifyFile {
				return out, err
			}
		}
		if j.FileReadback != nil {
			out.State = "awaiting_run_evidence"
		}
		if j.ModelEvidence == nil || task.State != "completed" || j.ModelEvidence.TaskRevision != task.Revision || !j.ModelEvidence.UsageKnown {
			if err := m.readAIEvaluationModelEvidence(ctx, account, &j, task); err == nil && j.ModelEvidence != nil {
				if err := atomicJSON(options.JournalPath, j); err != nil {
					return out, err
				}
			}
		}
	}
	if j.FileReadback != nil {
		j.RunEvidence, err = evaluationFileRunEvidence(manifest, options.ManifestPath, j)
		if err != nil {
			return out, err
		}
		if j.RunEvidence != nil {
			if err := atomicJSON(options.JournalPath, j); err != nil {
				return out, err
			}
			return evaluationStatus(out, j, "run_verified"), nil
		}
	}
	var budget ai.BudgetUsage
	if err = m.callAI(ctx, "/budget-usage", nil, &budget); err != nil {
		return evaluationStatus(out, j, "budget_unavailable"), nil
	}
	if !validEvaluationBudget(budget, j.Budget, time.Now()) {
		return out, ErrInstanceChanged
	}
	j.Budget = &budget
	if err = atomicJSON(options.JournalPath, j); err != nil {
		return out, err
	}
	if taskID != "" && out.State == "observing_original_task" && budget.Remaining == 0 {
		out.State = "waiting_daily_budget"
	}
	return evaluationStatus(out, j, out.State), nil
}

func evaluationStatus(out AIEvaluationResumeStatus, j aiEvaluationJournal, state string) AIEvaluationResumeStatus {
	out.State, out.Preparation, out.Original, out.Failure = state, j.Preparation, j.Original, j.Failure
	out.Observation, out.FileReadback, out.Budget = j.Observation, j.FileReadback, j.Budget
	out.Baseline, out.Provision, out.Submission = j.Baseline, j.Provision, j.Submission
	out.ModelEvidence, out.RunEvidence, out.RunFile = j.ModelEvidence, j.RunEvidence, j.RunFile
	if out.RunEvidence != nil {
		out.VerifiedRuns = 1
	}
	return out
}

func readAIEvaluationJournal(path string, header aiEvaluationHeader) (aiEvaluationJournal, error) {
	j := aiEvaluationJournal{Header: header}
	stored, err := decodeAIEvaluationJournal(path)
	if errors.Is(err, os.ErrNotExist) {
		return j, nil
	}
	if err != nil {
		return j, err
	}
	if stored.Header != header {
		return j, ErrInstanceChanged
	}
	return validateAIEvaluationJournal(stored)
}

func decodeAIEvaluationJournal(path string) (aiEvaluationJournal, error) {
	var stored aiEvaluationJournal
	if !filepath.IsAbs(path) {
		return stored, ErrConfig
	}
	if err := platform.CheckNoSymlinks(path); err != nil {
		return stored, err
	}
	f, err := os.Open(path)
	if err != nil {
		return stored, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return stored, err
	}
	if !info.Mode().IsRegular() || info.Size() > 64<<10 {
		return stored, ErrConfig
	}
	d := json.NewDecoder(io.LimitReader(f, 64<<10))
	d.DisallowUnknownFields()
	if err := d.Decode(&stored); err != nil {
		return stored, err
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return stored, ErrInstanceChanged
	}
	return stored, nil
}

func validateAIEvaluationJournal(stored aiEvaluationJournal) (aiEvaluationJournal, error) {
	header := stored.Header
	j := aiEvaluationJournal{Header: header}
	if (stored.Original == nil) != (stored.Observation == nil) || stored.Preparation == nil && stored.Original != nil {
		return j, ErrInstanceChanged
	}
	if run := stored.RunFile; run != nil {
		original, _ := evaluationJournalRun(stored)
		if !validID(run.ExecutionID) || *run != original || stored.Preparation != nil && stored.Baseline == nil {
			return j, ErrInstanceChanged
		}
	}
	if stored.Failure != nil && (stored.Preparation == nil || !evaluationFailureMatches(*stored.Preparation, *stored.Failure) ||
		stored.Original != nil && stored.Original.EpisodeID != stored.Failure.EpisodeID) ||
		stored.Preparation != nil && stored.Preparation.Generation != 0 && stored.Original != nil && stored.Failure == nil {
		return j, ErrInstanceChanged
	}
	if original := stored.Original; original != nil && (!validID(original.TaskID) || original.OwnerKey == "" ||
		original.EpisodeID == "" || original.CycleID == "" || stored.Observation.TaskRevision == 0) {
		return j, ErrInstanceChanged
	}
	if proof := stored.FileReadback; proof != nil {
		readback, valid := proof.ContentObservation()
		if stored.Observation == nil || !valid || readback.SHA256 != stored.Observation.AfterSHA256 || !validAIEvaluationRepairEvidence(*proof) ||
			evaluationDigest(proof.Completed) != stored.Observation.ReadbackProofSHA256 {
			return j, ErrInstanceChanged
		}
	}
	if p := stored.Preparation; p != nil && (p.LocalSHA256 == "") != (stored.Baseline == nil) {
		return j, ErrInstanceChanged
	}
	var baselineContent model.AIEvaluationContentObservation
	if b := stored.Baseline; b != nil {
		baselineContent, _ = b.ContentObservation()
		if stored.Preparation == nil || !validAIEvaluationBaseline(*b) ||
			stored.Preparation.Target.EntryID != b.EntryID || stored.Preparation.Generation != b.Generation+1 ||
			stored.Preparation.BeforeSHA256 != baselineContent.SHA256 || !evaluationHash(stored.Preparation.LocalSHA256, 32) ||
			stored.FileReadback != nil && !evaluationFileFollowsBaseline(*b, *stored.FileReadback) {
			return j, ErrInstanceChanged
		}
	}
	if p := stored.Provision; p != nil && (!validAIEvaluationFixtureProvision(*p) ||
		stored.Preparation != nil && (stored.Baseline == nil || p.MountBaseline == nil || p.Run.Slot != stored.Preparation.Slot ||
			p.Run.ExecutionID != stored.Preparation.ExecutionID || !evaluationRemoteBaselineFollowsMount(*stored.Baseline, *p.MountBaseline))) {
		return j, ErrInstanceChanged
	}
	if submitted := stored.Submission; submitted != nil && (stored.Baseline == nil || stored.Budget == nil ||
		submitted.StartedAt.IsZero() || submitted.StartedAt.Before(baselineContent.CompletedAt) ||
		!submitted.SavedAt.IsZero() && submitted.SavedAt.Before(submitted.StartedAt)) {
		return j, ErrInstanceChanged
	}
	if submitted := stored.Submission; submitted != nil && submitted.NativeMount != nil {
		p := stored.Preparation
		if p == nil || p.Slot.Layer != "native" || submitted.NativeMount.MountedAt.After(submitted.StartedAt) ||
			!validEvaluationNativeMount(*submitted.NativeMount, header.SourceCommit, header.AccountSHA256, p.Slot.Platform, p.Target.MountID) {
			return j, ErrInstanceChanged
		}
	}
	if readback := stored.FileReadback; readback != nil && readback.NativeMount != nil {
		p := stored.Preparation
		content, _ := readback.ContentObservation()
		if p == nil || p.Slot.Layer != "native" || readback.NativeMount.MountedAt.After(content.StartedAt) ||
			!validEvaluationNativeMount(*readback.NativeMount, header.SourceCommit, header.AccountSHA256, p.Slot.Platform, p.Target.MountID) {
			return j, ErrInstanceChanged
		}
	}
	if evidence := stored.ModelEvidence; evidence != nil && (!evidence.Valid() || stored.Original == nil || stored.Observation == nil || stored.Failure == nil ||
		evidence.TaskID != stored.Original.TaskID || evidence.CycleID != stored.Original.CycleID ||
		evidence.TaskRevision > stored.Observation.TaskRevision) {
		return j, ErrInstanceChanged
	}
	return stored, nil
}

func validEvaluationPreparation(manifest ai.AutonomyManifest, account mountSpec, p AIEvaluationPreparation) bool {
	if !validID(p.ExecutionID) || !evaluationHash(p.BeforeSHA256, 32) ||
		p.Target.MountID != account.Mount.ID || p.Target.ProfileID != account.Profile.ID ||
		p.Target.EntryID == "" && p.Target.NamespaceID == "" {
		return false
	}
	if p.Generation == 0 && p.Target.DiagnosticCycle == "" || p.Generation != 0 &&
		(p.Target.Type != "file_entry" || !validID(string(p.Target.EntryID)) || p.Target.NamespaceID != "" || p.Target.RepositoryID != "") {
		return false
	}
	return eligibleAIEvaluationSlot(manifest, p.Slot)
}

func eligibleAIEvaluationSlot(manifest ai.AutonomyManifest, slot ai.AutonomyRunSlot) bool {
	if slot.Layer == "deterministic" || slot.Layer == "native" && slot.Platform != runtime.GOOS {
		return false
	}
	for _, run := range ai.RequiredAutonomyRuns(manifest) {
		if run.Slot == slot {
			return true
		}
	}
	return false
}

func observeAIEvaluationTask(j *aiEvaluationJournal, taskID string, task ai.Task) error {
	expected := j.Preparation.Target
	if f := j.Failure; f != nil {
		expected = f.Target
		original := task.OriginalFailure
		if task.EpisodeID != f.EpisodeID || original == nil || original.EpisodeID != f.EpisodeID || original.Target != f.Target ||
			original.Generation != f.Generation || original.SourceBinding != f.SourceBinding || original.EvidenceHash != f.EvidenceHash {
			return ErrInstanceChanged
		}
	}
	if task.ID != taskID || task.Target != expected || task.Revision == 0 || task.OwnerKey == "" ||
		task.EpisodeID == "" || task.CycleID == "" || task.Failure == "probe" {
		return ErrInstanceChanged
	}
	original := AIEvaluationOriginal{task.ID, task.OwnerKey, task.EpisodeID, task.CycleID}
	if j.Original != nil && *j.Original != original {
		return ErrInstanceChanged
	}
	observed := AIEvaluationObservation{TaskRevision: task.Revision, TaskState: task.State}
	if task.Receipt != nil {
		observed.ReceiptSHA256 = evaluationDigest(task.Receipt)
	}
	if task.Completed != nil {
		if task.Receipt == nil || task.Completed.Receipt != *task.Receipt || task.Completed.FinalSnapshot == "" ||
			!evaluationHash(task.Completed.OutputHash, 32) {
			return ErrInstanceChanged
		}
		observed.ReadbackProofSHA256 = evaluationDigest(task.Completed)
		observed.AfterSHA256 = task.Completed.OutputHash
	}
	if task.CompletedRecovery != nil {
		proof := task.CompletedRecovery
		if proof.Expected.Target != task.Target || proof.ActionID == "" || !evaluationHash(proof.AfterEvidenceHash, 32) ||
			!evaluationHash(proof.VerificationHash, 32) {
			return ErrInstanceChanged
		}
		observed.RecoveryProofSHA256 = evaluationDigest(proof)
		if observed.AfterSHA256 == "" {
			observed.AfterSHA256 = proof.AfterEvidenceHash
		}
	}
	if prior := j.Observation; prior != nil && (observed.TaskRevision < prior.TaskRevision ||
		observed.TaskRevision == prior.TaskRevision && observed != *prior ||
		prior.ReceiptSHA256 != "" && observed.ReceiptSHA256 != prior.ReceiptSHA256 ||
		prior.ReadbackProofSHA256 != "" && observed.ReadbackProofSHA256 != prior.ReadbackProofSHA256 ||
		prior.RecoveryProofSHA256 != "" && observed.RecoveryProofSHA256 != prior.RecoveryProofSHA256) {
		return ErrInstanceChanged
	}
	j.Original, j.Observation = &original, &observed
	return nil
}

func evaluationTaskState(task ai.Task) string {
	if task.Wait != nil {
		switch task.Wait.Reason {
		case ai.WaitCycleBudget:
			return "waiting_cycle_budget"
		case ai.WaitDailyBudget:
			return "waiting_daily_budget"
		}
	}
	switch task.State {
	case "completed", "stopped", "stale", "canceled", "resolved_by_rule":
		return "awaiting_independent_proof"
	default:
		return "observing_original_task"
	}
}

func validEvaluationBudget(b ai.BudgetUsage, prior *ai.BudgetUsage, now time.Time) bool {
	day := now.UTC().Truncate(24 * time.Hour)
	return b.SchemaVersion == 1 && b.DayUTC == day.Format("2006-01-02") && b.ResetAt.Equal(day.Add(24*time.Hour)) &&
		b.Used >= 0 && b.Limit >= 0 && b.Remaining == max(0, b.Limit-b.Used) &&
		(prior == nil || b.DayUTC > prior.DayUTC && !now.Before(prior.ResetAt) ||
			b.DayUTC == prior.DayUTC && b.Used >= prior.Used)
}

func loadEvaluationManifest(path string) (ai.AutonomyManifest, string, error) {
	if !filepath.IsAbs(path) || filepath.Base(path) != "manifest.json" {
		return ai.AutonomyManifest{}, "", ErrConfig
	}
	if err := platform.CheckNoSymlinks(path); err != nil {
		return ai.AutonomyManifest{}, "", err
	}
	root := filepath.Dir(path)
	sidecar := filepath.Join(root, "manifest.sha256")
	if err := platform.CheckNoSymlinks(sidecar); err != nil {
		return ai.AutonomyManifest{}, "", err
	}
	f, err := os.Open(sidecar)
	if err != nil {
		return ai.AutonomyManifest{}, "", err
	}
	sha, err := io.ReadAll(io.LimitReader(f, 66))
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		return ai.AutonomyManifest{}, "", errors.Join(err, closeErr)
	}
	file, err := os.Open(path)
	if err != nil {
		return ai.AutonomyManifest{}, "", err
	}
	defer file.Close()
	hash := strings.TrimSpace(string(sha))
	manifest, err := ai.LoadAutonomyManifest(file, os.DirFS(root), hash)
	return manifest, hash, err
}

func evaluationHash(s string, size int) bool {
	raw, err := hex.DecodeString(s)
	return err == nil && len(raw) == size && s == hex.EncodeToString(raw)
}

func evaluationDigest(value any) string {
	raw, _ := json.Marshal(value)
	s := sha256.Sum256(raw)
	return hex.EncodeToString(s[:])
}
