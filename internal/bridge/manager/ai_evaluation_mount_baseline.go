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
	baseSHA := p.Base.File.SHA256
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
	return validAIEvaluationBaseline(mounted) && evaluationBaselineMatchesProvision(mounted, base) && mounted.File.SHA256 == base.File.SHA256
}

func evaluationBaselineFollowsMount(b, mounted model.AIEvaluationFileBaseline) bool {
	if b.File.ObservationID == mounted.File.ObservationID || b.File.StartedAt.Before(mounted.File.CompletedAt) {
		return false
	}
	b.File = mounted.File
	return b == mounted
}
