package manager

import (
	"context"
	"errors"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/rclone/rclone/internal/bridge/cloud"
	"github.com/rclone/rclone/internal/bridge/markdown"
	"github.com/rclone/rclone/internal/bridge/model"
)

type evaluationRemoteEditIPCRequest struct {
	Provision   evaluationProvisionIPCRequest  `json:"provision"`
	Mounted     model.AIEvaluationFileBaseline `json:"mounted"`
	Remote      string                         `json:"remote"`
	CanDispatch bool                           `json:"can_dispatch"`
}

type evaluationRemoteEditResult struct {
	State    string                          `json:"state"`
	Baseline *model.AIEvaluationFileBaseline `json:"baseline,omitempty"`
}

type evaluationProviderRemote struct {
	Mounted   model.AIEvaluationFileBaseline `json:"mounted"`
	SHA256    string                         `json:"sha256"`
	StartedAt time.Time                      `json:"started_at"`
	Observed  *model.FileIdentity            `json:"observed,omitempty"`
}

func stageAIEvaluationRemote(ctx context.Context, filename string, req evaluationRemoteEditIPCRequest, source evaluationProvisionSource,
	observe evaluationProvisionObserve, idle func(context.Context) (bool, error)) (evaluationRemoteEditResult, error) {
	baseSHA, remoteSHA := digestEvaluationBytes([]byte(req.Provision.Base)), digestEvaluationBytes([]byte(req.Remote))
	if req.Provision.Kind != "" || req.Mounted.Document != (model.AIEvaluationDocumentRead{}) ||
		!validID(req.Provision.Run.ExecutionID) || baseSHA == remoteSHA || len(req.Remote) > markdown.MaxMarkdownBytes {
		return evaluationRemoteEditResult{}, ErrConfig
	}
	lock, err := privateLock(filename + ".lock")
	if err != nil {
		return evaluationRemoteEditResult{}, err
	}
	locked, err := lock.TryLockContext(ctx, 15*time.Millisecond)
	if err != nil || !locked {
		return evaluationRemoteEditResult{}, errors.Join(ErrPending, err)
	}
	defer lock.Unlock()
	j, err := readEvaluationProviderJournal(filename, evaluationDigest(req.Provision), baseSHA)
	if err != nil {
		return evaluationRemoteEditResult{}, err
	}
	if j.Proof == nil || !validAIEvaluationMountBaseline(*j.Proof, req.Mounted) {
		return evaluationRemoteEditResult{}, ErrInstanceChanged
	}
	if j.Remote != nil && (j.Remote.Mounted != req.Mounted || j.Remote.SHA256 != remoteSHA) {
		return evaluationRemoteEditResult{}, ErrInstanceChanged
	}
	if j.Remote == nil {
		if !req.CanDispatch {
			return evaluationRemoteEditResult{State: "waiting_daily_budget"}, nil
		}
		before, err := observe(ctx, req.Provision.Run.ExecutionID, j.FolderToken, j.FileToken, baseSHA)
		if err != nil {
			return evaluationRemoteEditResult{}, err
		}
		prior := req.Mounted
		prior.File = before
		if !validAIEvaluationBaseline(prior) || before.SHA256 != baseSHA || !evaluationBaselineFollowsMount(prior, req.Mounted) {
			return evaluationRemoteEditResult{}, ErrInstanceChanged
		}
		ready, err := idle(ctx)
		if err != nil || !ready {
			return evaluationRemoteEditResult{State: "waiting_upload_queue"}, err
		}
		if err := ctx.Err(); err != nil {
			return evaluationRemoteEditResult{}, err
		}
		j.Remote = &evaluationProviderRemote{Mounted: req.Mounted, SHA256: remoteSHA, StartedAt: time.Now().UTC()}
		if err := atomicJSON(filename, j); err != nil {
			return evaluationRemoteEditResult{}, err
		}
		_, sendErr := source.UploadFile(evaluationProviderMutationContext(ctx, idle), j.FolderToken, j.FileToken, model.AIEvaluationFileName, strings.NewReader(req.Remote))
		if errors.Is(sendErr, cloud.ErrNotDispatched) {
			j.Remote = nil
			if err := atomicJSON(filename, j); err != nil {
				return evaluationRemoteEditResult{}, errors.Join(sendErr, err)
			}
			if errors.Is(sendErr, errEvaluationUploadBusy) {
				return evaluationRemoteEditResult{State: "waiting_upload_queue"}, nil
			}
			return evaluationRemoteEditResult{}, sendErr
		}
	}
	if j.Remote.Observed == nil {
		after, err := observe(ctx, req.Provision.Run.ExecutionID, j.FolderToken, j.FileToken, remoteSHA)
		if errors.Is(err, model.ErrUnknownResult) {
			return evaluationRemoteEditResult{State: "awaiting_fixture_remote_readback"}, nil
		}
		if err != nil {
			return evaluationRemoteEditResult{}, err
		}
		j.Remote.Observed = &after
		if !validEvaluationProviderRemote(j) {
			return evaluationRemoteEditResult{}, ErrInstanceChanged
		}
		if err := atomicJSON(filename, j); err != nil {
			return evaluationRemoteEditResult{}, err
		}
	}
	baseline := j.Remote.Mounted
	baseline.File = *j.Remote.Observed
	return evaluationRemoteEditResult{State: "fixture_remote_staged", Baseline: &baseline}, nil
}

func validEvaluationProviderRemote(j evaluationProviderJournal) bool {
	r := j.Remote
	if r == nil || j.Proof == nil || j.FileToken == "" || j.FolderToken == "" ||
		j.Proof.Document != (model.AIEvaluationDocumentRead{}) || r.Mounted.Document != (model.AIEvaluationDocumentRead{}) ||
		j.Proof.ObjectSHA256 != evaluationDigest(j.FileToken) || j.Proof.ParentSHA256 != evaluationDigest(j.FolderToken) ||
		!validAIEvaluationMountBaseline(*j.Proof, r.Mounted) || !evaluationHash(r.SHA256, 32) || r.SHA256 == r.Mounted.BaseSHA256 ||
		r.StartedAt.IsZero() || r.StartedAt.Before(r.Mounted.File.CompletedAt) {
		return false
	}
	return r.Observed == nil || r.Observed.Kind == model.FileIdentityObservation && r.Observed.Validate() == nil &&
		r.Observed.ObservationID != r.Mounted.File.ObservationID && r.Observed.SHA256 == r.SHA256 && !r.Observed.StartedAt.Before(r.StartedAt)
}

func evaluationRemoteRefreshHeld(root string, entry model.Entry, now time.Time) bool {
	if entry.Kind != model.KindFile || path.Base(entry.Remote) != model.AIEvaluationFileName {
		return false
	}
	dir := path.Dir(entry.Remote)
	id, ok := strings.CutPrefix(path.Base(dir), "drivebridge-ai-eval-")
	mounted, err := model.AIEvaluationMountedDirectory(id)
	if !ok || err != nil || dir != mounted {
		return false
	}
	j, err := loadEvaluationProviderJournal(filepath.Join(root, "evaluation-fixtures", id+".json"))
	if err != nil || !validEvaluationProviderRemote(j) || j.FileToken != entry.Token {
		return false
	}
	r := j.Remote
	// A paused evaluation can cross the daily budget reset. Keep the exact
	// fixture checkpoint until the original mounted save changes its generation.
	return r.Mounted.EntryID == entry.ID && r.Mounted.Generation == entry.Generation && r.Mounted.SnapshotID == entry.RemoteCheckpoint &&
		!now.Before(r.StartedAt)
}
