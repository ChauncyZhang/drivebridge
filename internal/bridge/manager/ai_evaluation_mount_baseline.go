package manager

import (
	"context"
	"errors"
	"os"

	"github.com/rclone/rclone/internal/bridge/model"
)

func (m *Manager) captureEvaluationMountedBase(ctx context.Context, options AIEvaluationResumeOptions, account mountSpec, j *aiEvaluationJournal) (string, error) {
	p := j.Provision
	var source string
	if err := m.callAI(ctx, "/evaluation-build", nil, &source); err != nil {
		return "", err
	}
	if source != options.SourceCommit {
		return "", ErrInstanceChanged
	}
	worker, key, err := m.readEndpoint(account.Mount.ID)
	if err != nil {
		return "", err
	}
	file, err := openEvaluationMountedFile(account.Mount.Mountpoint, p.Run.ExecutionID, os.O_RDONLY)
	if errors.Is(err, os.ErrNotExist) {
		if err := callEndpoint(ctx, worker, key, "/refresh-directory", model.DirectoryRefreshRequest{Remote: model.AccountPersonalDirectory}, nil); err != nil {
			return "", err
		}
		return "awaiting_fixture_base_mount", nil
	}
	if err != nil {
		return "", err
	}
	defer file.Close()
	content, valid := p.Base.ContentObservation()
	if !valid {
		return "", ErrInstanceChanged
	}
	baseSHA := content.SHA256
	if _, err := readEvaluationMountedBase(file, baseSHA); err != nil {
		return "", err
	}
	var mounted model.AIEvaluationFileBaseline
	in := evaluationBaselineIPCRequest{SourceCommit: source, AccountSHA256: j.Header.AccountSHA256,
		Baseline: model.AIEvaluationBaselineRequest{ExecutionID: p.Run.ExecutionID, BaseSHA256: baseSHA, RemoteSHA256: baseSHA}}
	if err := callEndpoint(ctx, worker, key, "/ai/evaluation-baseline", in, &mounted); err != nil {
		return "", err
	}
	if !validAIEvaluationMountBaseline(*p.Base, mounted) {
		return "", ErrInstanceChanged
	}
	p.State, p.MountBaseline = "fixture_base_mounted", &mounted
	return p.State, atomicJSON(options.JournalPath, j)
}

func validAIEvaluationMountBaseline(base AIEvaluationProvisionedBase, mounted model.AIEvaluationFileBaseline) bool {
	current, _ := mounted.ContentObservation()
	prior, _ := base.ContentObservation()
	return validAIEvaluationBaseline(mounted) && evaluationBaselineMatchesProvision(mounted, base) && current.SHA256 == prior.SHA256
}

func evaluationBaselineFollowsMount(b, mounted model.AIEvaluationFileBaseline) bool {
	current, currentOK := b.ContentObservation()
	prior, priorOK := mounted.ContentObservation()
	if !currentOK || !priorOK || !evaluationSameDocumentRevision(b.Document, mounted.Document) || !evaluationObservationFollows(current, prior) {
		return false
	}
	b.File, b.Document = mounted.File, mounted.Document
	return b == mounted
}

// evaluationRemoteBaselineFollowsMount also accepts a proven staged document
// edit while requiring the mounted merge checkpoint to remain unchanged.
func evaluationRemoteBaselineFollowsMount(b, mounted model.AIEvaluationFileBaseline) bool {
	if b.Document == (model.AIEvaluationDocumentRead{}) || b.Document.SHA256 == mounted.Document.SHA256 {
		return evaluationBaselineFollowsMount(b, mounted)
	}
	if !b.Document.Valid() || !mounted.Document.Valid() || b.File != (model.FileIdentity{}) ||
		b.Document.Revision == mounted.Document.Revision || b.Document.XMLSHA256 == mounted.Document.XMLSHA256 ||
		!evaluationObservationFollows(b.Document.AIEvaluationContentObservation, mounted.Document.AIEvaluationContentObservation) {
		return false
	}
	b.Document = mounted.Document
	return b == mounted
}
