package manager

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/markdown"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
)

type AIEvaluationSubmission struct {
	StartedAt   time.Time                      `json:"started_at"`
	SavedAt     time.Time                      `json:"saved_at,omitzero"`
	NativeMount *model.AIEvaluationNativeMount `json:"native_mount,omitempty"`
}

type evaluationSubmissionMarker struct {
	AIEvaluationSubmission
	Binding  string                            `json:"binding,omitempty"`
	Deferred bool                              `json:"deferred,omitempty"`
	Source   *model.AIEvaluationFailureRequest `json:"source,omitempty"`
}

func evaluationSubmissionMarkerPath(root, account, execution string) string {
	return filepath.Join(root, "evaluation-submissions", account, execution+".json")
}

func (m *Manager) submitAIEvaluationFile(ctx context.Context, options AIEvaluationResumeOptions, manifest ai.AutonomyManifest, account mountSpec, j *aiEvaluationJournal) (string, error) {
	if j.Preparation == nil || j.Baseline == nil || j.Failure != nil || j.Original != nil {
		return "", ErrPending
	}
	prepared, baseline := *j.Preparation, *j.Baseline
	root, err := m.aiRoot(ctx)
	if err != nil {
		return "", err
	}
	marker := evaluationSubmissionMarkerPath(root, j.Header.AccountSHA256, prepared.ExecutionID)
	lease, err := privateLock(marker + ".lock")
	if err != nil {
		return "", err
	}
	locked, err := lease.TryLockContext(ctx, 15*time.Millisecond)
	if err != nil || !locked {
		return "", errors.Join(ErrPending, err)
	}
	defer lease.Unlock()
	prior, err := readEvaluationSubmissionMarker(marker)
	if err != nil {
		return "", err
	}
	binding := evaluationDigest([]any{filepath.Clean(options.JournalPath), j.Header, prepared, baseline})
	if j.Submission != nil {
		if prior == nil || prior.Binding == "" {
			return "", nil
		}
		if prior.Binding != binding || !prior.StartedAt.Equal(j.Submission.StartedAt) ||
			evaluationDigest(prior.NativeMount) != evaluationDigest(j.Submission.NativeMount) {
			return "", ErrInstanceChanged
		}
		if !prior.Deferred {
			return "", nil
		}
		j.Submission = nil
		if err := atomicJSON(options.JournalPath, j); err != nil {
			return "", err
		}
	}
	if prior != nil && prior.Binding == binding && !prior.Deferred {
		// The original process may have reached the filesystem. Recover its
		// intent if it did not finish publishing the caller's journal.
		if j.Budget == nil {
			return "", ErrInstanceChanged
		}
		j.Submission = &prior.AIEvaluationSubmission
		return "fixture_save_unconfirmed", atomicJSON(options.JournalPath, j)
	}

	values, err := evaluationMountedInputs(manifest, options.ManifestPath, prepared.Slot.CaseID)
	if err != nil {
		return "", err
	}
	body := []byte(*values.Local)
	if len(body) > markdown.MaxMarkdownBytes || digestEvaluationBytes(body) != prepared.LocalSHA256 ||
		digestEvaluationBytes([]byte(*values.Base)) != baseline.BaseSHA256 || digestEvaluationBytes([]byte(*values.Remote)) != baseline.File.SHA256 {
		return "", ErrInstanceChanged
	}
	runner, runnerKey, err := m.readAIEndpoint(ctx)
	if err != nil {
		return "", err
	}
	var build string
	if err = callEndpoint(ctx, runner, runnerKey, "/evaluation-build", nil, &build); err != nil {
		return "", err
	}
	if build != j.Header.SourceCommit {
		return "", ErrInstanceChanged
	}
	var budget ai.BudgetUsage
	if err = callEndpoint(ctx, runner, runnerKey, "/budget-usage", nil, &budget); err != nil {
		return "budget_unavailable", nil
	}
	if !validEvaluationBudget(budget, j.Budget, time.Now()) {
		return "", ErrInstanceChanged
	}
	j.Budget = &budget
	if budget.Remaining == 0 {
		return "waiting_daily_budget", atomicJSON(options.JournalPath, j)
	}
	if prior != nil && prior.Binding != binding {
		return "", ErrPending
	}
	worker, workerKey, err := m.readEndpoint(account.Mount.ID)
	if err != nil {
		return "", err
	}
	idle, err := evaluationUploadQueueIdle(ctx, worker, workerKey)
	if err != nil || !idle {
		return "waiting_upload_queue", err
	}
	var fresh model.AIEvaluationFileBaseline
	check := evaluationBaselineIPCRequest{SourceCommit: build, AccountSHA256: j.Header.AccountSHA256,
		Baseline: model.AIEvaluationBaselineRequest{ExecutionID: prepared.ExecutionID, BaseSHA256: baseline.BaseSHA256, RemoteSHA256: baseline.File.SHA256}}
	if err = callEndpoint(ctx, worker, workerKey, "/ai/evaluation-baseline", check, &fresh); err != nil {
		return "", err
	}
	freshDownload := fresh.File
	fresh.File = baseline.File
	if fresh != baseline || freshDownload.Kind != model.FileIdentityObservation || freshDownload.Validate() != nil ||
		freshDownload.SHA256 != baseline.File.SHA256 || freshDownload.ObservationID == baseline.File.ObservationID ||
		freshDownload.StartedAt.Before(baseline.File.CompletedAt) {
		return "", ErrInstanceChanged
	}
	file, err := openEvaluationMountedFile(account.Mount.Mountpoint, prepared.ExecutionID, os.O_RDWR)
	if err != nil {
		return "", err
	}
	defer file.Close()
	var native *model.AIEvaluationNativeMount
	if prepared.Slot.Layer == "native" {
		proof, err := readEvaluationNativeMount(ctx, worker, workerKey, build, j.Header.AccountSHA256, prepared.Slot.Platform)
		if err != nil {
			return "", err
		}
		fileVolume, err := evaluationNativeFileVolume(file, account.Mount.Mountpoint)
		if err != nil || fileVolume != proof.VolumeSHA256 {
			return "", ErrInstanceChanged
		}
		native = &proof
	}
	beforeSize, err := readEvaluationMountedBase(file, baseline.BaseSHA256)
	if err != nil {
		return "", err
	}
	idle, err = evaluationUploadQueueIdle(ctx, worker, workerKey)
	if err != nil || !idle {
		return "waiting_upload_queue", err
	}
	if err = ctx.Err(); err != nil {
		return "", err
	}
	intent := evaluationSubmissionMarker{AIEvaluationSubmission: AIEvaluationSubmission{StartedAt: time.Now().UTC(), NativeMount: native}, Binding: binding,
		Source: &model.AIEvaluationFailureRequest{ExecutionID: prepared.ExecutionID, Target: prepared.Target,
			Generation: prepared.Generation, LocalSHA256: prepared.LocalSHA256}}
	// Persist the account marker before the caller's journal. An interruption
	// never grants another journal authority to dispatch the same execution.
	if err = atomicJSON(marker, intent); err != nil {
		return "", err
	}
	j.Submission = &intent.AIEvaluationSubmission
	if err = atomicJSON(options.JournalPath, j); err != nil {
		return "", err
	}
	if native != nil {
		var proof model.AIEvaluationNativeMount
		proof, err = readEvaluationNativeMount(ctx, worker, workerKey, build, j.Header.AccountSHA256, prepared.Slot.Platform)
		if err == nil && proof != *native {
			err = ErrInstanceChanged
		}
	}
	if err == nil {
		idle, err = evaluationUploadQueueIdle(ctx, worker, workerKey)
	}
	if err == nil && idle {
		var live endpoint
		var key string
		live, key, err = m.readEndpoint(account.Mount.ID)
		if err == nil && (live != worker || key != workerKey) {
			err = ErrInstanceChanged
		}
		if err == nil {
			err = ctx.Err()
		}
	}
	if err != nil || !idle {
		// A durable deferral is valid only here, before any filesystem write.
		// If clearing the caller journal is interrupted, the same journal can
		// recover this proof from the account marker under the same lock.
		intent.Deferred = true
		if saveErr := atomicJSON(marker, intent); saveErr != nil {
			return "", errors.Join(err, saveErr)
		}
		j.Submission = nil
		return "waiting_upload_queue", errors.Join(err, atomicJSON(options.JournalPath, j))
	}
	if err = saveEvaluationMountedFile(file, beforeSize, body); err != nil {
		return "fixture_save_unconfirmed", nil
	}
	j.Submission.SavedAt = time.Now().UTC()
	return "", atomicJSON(options.JournalPath, j)
}

func readEvaluationSubmissionMarker(path string) (*evaluationSubmissionMarker, error) {
	if err := platform.CheckNoSymlinks(path); err != nil {
		return nil, err
	}
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()
	reader := json.NewDecoder(io.LimitReader(file, 4<<10))
	reader.DisallowUnknownFields()
	var out evaluationSubmissionMarker
	if err := reader.Decode(&out); err != nil {
		return nil, err
	}
	if reader.Decode(new(any)) != io.EOF || out.StartedAt.IsZero() ||
		out.Binding != "" && !evaluationHash(out.Binding, 32) ||
		out.Deferred && (out.Binding == "" || !out.SavedAt.IsZero()) ||
		!out.SavedAt.IsZero() && out.SavedAt.Before(out.StartedAt) {
		return nil, ErrInstanceChanged
	}
	if source := out.Source; source != nil && (out.Binding == "" || !validID(source.ExecutionID) || !evaluationHash(source.LocalSHA256, 32) ||
		source.Generation == 0 || source.Target.Type != "file_entry" || !validID(string(source.Target.EntryID))) {
		return nil, ErrInstanceChanged
	}
	if p := out.NativeMount; p != nil && (out.Source == nil || p.MountedAt.After(out.StartedAt) ||
		!validEvaluationNativeMount(*p, p.SourceCommit, p.AccountSHA256, p.Platform, out.Source.Target.MountID)) {
		return nil, ErrInstanceChanged
	}
	return &out, nil
}

func saveEvaluationMountedFile(file *os.File, priorSize int, body []byte) error {
	_, writeErr := file.WriteAt(body, 0)
	if writeErr == nil && len(body) < priorSize {
		writeErr = file.Truncate(int64(len(body)))
	}
	if writeErr == nil {
		writeErr = file.Sync()
	}
	return errors.Join(writeErr, file.Close())
}

func evaluationUploadQueueIdle(ctx context.Context, worker endpoint, key string) (bool, error) {
	var status model.MountStatus
	if err := callEndpoint(ctx, worker, key, "/status", nil, &status); err != nil {
		return false, err
	}
	if status.SchemaVersion != 1 || status.MountID != worker.MountID {
		return false, ErrInstanceChanged
	}
	return evaluationCanBeginSave(status), nil
}

func evaluationCanBeginSave(status model.MountStatus) bool {
	return status.Running && status.LocalSaved && status.VFSPending == 0 && status.Queued == 0 && status.Inflight == 0
}

func readEvaluationMountedBase(file *os.File, wantSHA string) (int, error) {
	before, err := io.ReadAll(io.LimitReader(file, markdown.MaxMarkdownBytes+1))
	if err != nil {
		return 0, err
	}
	if len(before) > markdown.MaxMarkdownBytes || digestEvaluationBytes(before) != wantSHA {
		return 0, model.ErrVersionChanged
	}
	return len(before), nil
}

func openEvaluationMountedFile(mountpoint, executionID string, access int) (*os.File, error) {
	mountpoint = evaluationNativeMountPath(mountpoint)
	if !filepath.IsAbs(mountpoint) {
		return nil, ErrConfig
	}
	dir, err := model.AIEvaluationMountedDirectory(executionID)
	if err != nil {
		return nil, ErrConfig
	}
	dir = filepath.FromSlash(dir)
	root, err := os.OpenRoot(mountpoint)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	personal, err := root.Lstat(model.AccountPersonalDirectory)
	if err != nil || !personal.IsDir() {
		return nil, errors.Join(model.ErrIdentityChanged, err)
	}
	parent, err := root.Lstat(dir)
	if err != nil || !parent.IsDir() {
		return nil, errors.Join(model.ErrIdentityChanged, err)
	}
	fixture, err := root.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer fixture.Close()
	attached, err := fixture.Stat(".")
	if err != nil || !os.SameFile(parent, attached) {
		return nil, errors.Join(model.ErrIdentityChanged, err)
	}
	before, err := fixture.Lstat(model.AIEvaluationFileName)
	if err != nil || !before.Mode().IsRegular() {
		return nil, errors.Join(model.ErrIdentityChanged, err)
	}
	file, err := fixture.OpenFile(model.AIEvaluationFileName, access, 0)
	if err != nil {
		return nil, err
	}
	opened, err := file.Stat()
	if err != nil || !os.SameFile(before, opened) {
		return nil, errors.Join(model.ErrIdentityChanged, err, file.Close())
	}
	return file, nil
}
