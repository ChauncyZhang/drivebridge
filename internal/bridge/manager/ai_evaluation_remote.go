package manager

import (
	"context"
	"encoding/json"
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
	Mounted   model.AIEvaluationFileBaseline  `json:"mounted"`
	SHA256    string                          `json:"sha256"`
	StartedAt time.Time                       `json:"started_at"`
	Observed  *model.FileIdentity             `json:"observed,omitempty"`
	Document  *model.AIEvaluationDocumentRead `json:"document,omitempty"`
	Operation *model.Operation                `json:"operation,omitempty"`
}

type evaluationRemoteFixture struct {
	plan func(context.Context) (model.Operation, error)
	read func(context.Context, evaluationProviderJournal, string) (AIEvaluationProvisionedBase, error)
	send func(context.Context, evaluationProviderJournal) error
}

func stageAIEvaluationRemote(ctx context.Context, filename string, req evaluationRemoteEditIPCRequest, source evaluationProvisionSource,
	observe evaluationProvisionObserve, idle func(context.Context) (bool, error)) (evaluationRemoteEditResult, error) {
	return stageEvaluationRemoteFixture(ctx, filename, req, evaluationRemoteFixture{
		read: func(ctx context.Context, j evaluationProviderJournal, hash string) (AIEvaluationProvisionedBase, error) {
			file, err := observe(ctx, req.Provision.Run.ExecutionID, j.FolderToken, j.FileToken, hash)
			return AIEvaluationProvisionedBase{File: file}, err
		},
		send: func(ctx context.Context, j evaluationProviderJournal) error {
			_, err := source.UploadFile(ctx, j.FolderToken, j.FileToken, model.AIEvaluationFileName, strings.NewReader(req.Remote))
			return err
		},
	}, idle)
}

func stageEvaluationRemoteFixture(ctx context.Context, filename string, req evaluationRemoteEditIPCRequest, fixture evaluationRemoteFixture,
	idle func(context.Context) (bool, error)) (evaluationRemoteEditResult, error) {
	baseSHA, remoteSHA := digestEvaluationBytes([]byte(req.Provision.Base)), digestEvaluationBytes([]byte(req.Remote))
	document := req.Provision.Kind == model.KindDocx
	if req.Provision.Kind != "" && !document || document != (fixture.plan != nil) ||
		document != (req.Mounted.Document != (model.AIEvaluationDocumentRead{})) ||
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
		before, err := fixture.read(ctx, j, baseSHA)
		if err != nil {
			return evaluationRemoteEditResult{}, err
		}
		prior := req.Mounted
		prior.File, prior.Document = before.File, before.Document
		content, ok := prior.ContentObservation()
		if !ok || content.SHA256 != baseSHA || !evaluationBaselineFollowsMount(prior, req.Mounted) {
			return evaluationRemoteEditResult{}, ErrInstanceChanged
		}
		var operation *model.Operation
		if document {
			op, err := fixture.plan(ctx)
			if err != nil {
				return evaluationRemoteEditResult{}, err
			}
			operation = &op
		}
		ready, err := idle(ctx)
		if err != nil || !ready {
			return evaluationRemoteEditResult{State: "waiting_upload_queue"}, err
		}
		if err := ctx.Err(); err != nil {
			return evaluationRemoteEditResult{}, err
		}
		j.Remote = &evaluationProviderRemote{Mounted: req.Mounted, SHA256: remoteSHA, StartedAt: time.Now().UTC(), Operation: operation}
		if !validEvaluationProviderRemote(j) {
			return evaluationRemoteEditResult{}, ErrInstanceChanged
		}
		if err := writeEvaluationProviderJournal(filename, j); err != nil {
			return evaluationRemoteEditResult{}, err
		}
		sendErr := fixture.send(evaluationProviderMutationContext(ctx, idle), j)
		if errors.Is(sendErr, cloud.ErrNotDispatched) {
			j.Remote = nil
			if err := writeEvaluationProviderJournal(filename, j); err != nil {
				return evaluationRemoteEditResult{}, errors.Join(sendErr, err)
			}
			if errors.Is(sendErr, errEvaluationUploadBusy) {
				return evaluationRemoteEditResult{State: "waiting_upload_queue"}, nil
			}
			return evaluationRemoteEditResult{}, sendErr
		}
	}
	if j.Remote.Observed == nil && j.Remote.Document == nil {
		after, err := fixture.read(ctx, j, remoteSHA)
		if errors.Is(err, model.ErrUnknownResult) {
			return evaluationRemoteEditResult{State: "awaiting_fixture_remote_readback"}, nil
		}
		if err != nil {
			return evaluationRemoteEditResult{}, err
		}
		if _, valid := after.ContentObservation(); !valid || document != (after.Document != (model.AIEvaluationDocumentRead{})) {
			return evaluationRemoteEditResult{}, ErrInstanceChanged
		}
		if document {
			j.Remote.Document = &after.Document
		} else {
			j.Remote.Observed = &after.File
		}
		if !validEvaluationProviderRemote(j) {
			return evaluationRemoteEditResult{}, ErrInstanceChanged
		}
		if err := writeEvaluationProviderJournal(filename, j); err != nil {
			return evaluationRemoteEditResult{}, err
		}
	}
	baseline := j.Remote.Mounted
	if document {
		baseline.Document = *j.Remote.Document
	} else {
		baseline.File = *j.Remote.Observed
	}
	return evaluationRemoteEditResult{State: "fixture_remote_staged", Baseline: &baseline}, nil
}

func validEvaluationProviderRemote(j evaluationProviderJournal) bool {
	r := j.Remote
	if r == nil || j.Proof == nil || j.FileToken == "" || j.FolderToken == "" ||
		j.Proof.ObjectSHA256 != evaluationDigest(j.FileToken) || j.Proof.ParentSHA256 != evaluationDigest(j.FolderToken) ||
		!validAIEvaluationMountBaseline(*j.Proof, r.Mounted) || !evaluationHash(r.SHA256, 32) || r.SHA256 == r.Mounted.BaseSHA256 {
		return false
	}
	mounted, _ := r.Mounted.ContentObservation()
	if r.StartedAt.IsZero() || r.StartedAt.Before(mounted.CompletedAt) {
		return false
	}
	document := r.Mounted.Document != (model.AIEvaluationDocumentRead{})
	if document {
		op := r.Operation
		var payload model.OperationPayload
		if r.Observed != nil || op == nil || op.Kind != model.OperationBlockReplace || op.BlockID == "" ||
			op.Route != cloud.ShortcutXMLRoute || op.CapabilityID == "" || !validID(op.ID) || op.ClientToken != "" ||
			json.Unmarshal(op.Payload, &payload) != nil || payload.XML == "" || payload.ContextHash == "" ||
			payload.BeforeHash == "" || payload.AfterHash == "" || payload.ExplicitResolution {
			return false
		}
		if r.Document == nil {
			return true
		}
		staged := r.Mounted
		staged.Document = *r.Document
		return r.Document.SHA256 == r.SHA256 && !r.Document.StartedAt.Before(r.StartedAt) && evaluationRemoteBaselineFollowsMount(staged, r.Mounted)
	}
	if r.Document != nil || r.Operation != nil {
		return false
	}
	return r.Observed == nil || r.Observed.Kind == model.FileIdentityObservation && r.Observed.Validate() == nil &&
		r.Observed.ObservationID != mounted.ObservationID && r.Observed.SHA256 == r.SHA256 && !r.Observed.StartedAt.Before(r.StartedAt)
}

func evaluationRemoteRefreshHeld(root string, entry model.Entry, now time.Time) bool {
	document := model.IsAIEvaluationDocument(entry)
	if !document && (entry.Kind != model.KindFile || path.Base(entry.Remote) != model.AIEvaluationFileName) {
		return false
	}
	dir := path.Dir(entry.Remote)
	id, ok := strings.CutPrefix(path.Base(dir), "drivebridge-ai-eval-")
	mounted, err := model.AIEvaluationMountedDirectory(id)
	if !ok || err != nil || dir != mounted {
		return false
	}
	j, err := loadEvaluationProviderJournal(filepath.Join(root, "evaluation-fixtures", id+".json"))
	if err != nil || !validEvaluationProviderRemote(j) || j.FileToken != entry.Token || document != (j.Remote.Operation != nil) {
		return false
	}
	r := j.Remote
	// A paused evaluation can cross the daily budget reset. Keep the exact
	// fixture checkpoint until the original mounted save changes its generation.
	return r.Mounted.EntryID == entry.ID && r.Mounted.Generation == entry.Generation && r.Mounted.SnapshotID == entry.RemoteCheckpoint &&
		!now.Before(r.StartedAt)
}
