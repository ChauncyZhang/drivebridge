package manager

import (
	"context"
	"os"
	"path/filepath"
	"runtime"

	"github.com/rclone/rclone/internal/bridge/model"
)

type evaluationNativeIPCRequest struct {
	SourceCommit  string `json:"source_commit"`
	AccountSHA256 string `json:"account_sha256"`
}

func evaluationNativeMountPath(path string) string {
	if isDrive(path) && len(path) == 2 {
		return path + string(filepath.Separator)
	}
	return path
}

func evaluationNativeRootVolume(mountpoint string) (string, error) {
	f, err := os.Open(evaluationNativeMountPath(mountpoint))
	if err != nil {
		return "", err
	}
	defer f.Close()
	return evaluationNativeFileVolume(f, mountpoint)
}

func (w *worker) evaluationNativeMount(s *workerServices, in evaluationNativeIPCRequest) (model.AIEvaluationNativeMount, error) {
	var proof model.AIEvaluationNativeMount
	native, ok := s.runtime.(*nativeRuntime)
	if !ok || native == nil || native.point == nil || native.evaluationVolume == "" {
		return proof, ErrDriver
	}
	if err := w.checkEvaluationRuntime(in.SourceCommit, in.AccountSHA256); err != nil {
		return proof, err
	}
	volume, err := evaluationNativeRootVolume(native.evaluationMountpoint)
	if err != nil || volume != native.evaluationVolume {
		return proof, ErrInstanceChanged
	}
	proof = model.AIEvaluationNativeMount{
		SourceCommit: in.SourceCommit, AccountSHA256: in.AccountSHA256, MountID: w.spec.Mount.ID,
		InstanceID: w.instance, Platform: runtime.GOOS, Arch: runtime.GOARCH,
		VolumeSHA256: volume, MountedAt: native.point.MountedOn.UTC(),
	}
	if !validEvaluationNativeMount(proof, in.SourceCommit, in.AccountSHA256, runtime.GOOS, w.spec.Mount.ID) {
		return model.AIEvaluationNativeMount{}, ErrInstanceChanged
	}
	return proof, nil
}

func readEvaluationNativeMount(ctx context.Context, worker endpoint, key, source, account, platform string) (model.AIEvaluationNativeMount, error) {
	var proof model.AIEvaluationNativeMount
	in := evaluationNativeIPCRequest{SourceCommit: source, AccountSHA256: account}
	if err := callEndpoint(ctx, worker, key, "/ai/evaluation-mount", in, &proof); err != nil {
		return proof, err
	}
	if proof.InstanceID != worker.InstanceID || proof.Arch != runtime.GOARCH || !validEvaluationNativeMount(proof, source, account, platform, worker.MountID) {
		return proof, ErrInstanceChanged
	}
	return proof, nil
}

func validEvaluationNativeMount(p model.AIEvaluationNativeMount, source, account, platform string, mount model.MountID) bool {
	return (platform == "darwin" || platform == "windows") && p.Platform == platform && (p.Arch == "amd64" || p.Arch == "arm64") &&
		p.SourceCommit == source && (evaluationHash(source, 20) || evaluationHash(source, 32)) &&
		p.AccountSHA256 == account && evaluationHash(account, 32) && p.MountID == mount && validID(string(mount)) &&
		validID(p.InstanceID) && evaluationHash(p.VolumeSHA256, 32) && !p.MountedAt.IsZero()
}

func evaluationNativeSequence(j aiEvaluationJournal) (string, error) {
	submitted := j.Submission.NativeMount
	readback := j.FileReadback.NativeMount
	if submitted == nil || readback == nil {
		return "", nil
	}
	p, h := j.Preparation, j.Header
	content, valid := j.FileReadback.ContentObservation()
	if !validEvaluationNativeMount(*submitted, h.SourceCommit, h.AccountSHA256, p.Slot.Platform, p.Target.MountID) ||
		!validEvaluationNativeMount(*readback, h.SourceCommit, h.AccountSHA256, p.Slot.Platform, p.Target.MountID) ||
		!valid || submitted.MountedAt.After(j.Submission.StartedAt) || readback.MountedAt.After(content.StartedAt) {
		return "", ErrInstanceChanged
	}
	if submitted.Arch != readback.Arch || j.Origin != nil && (j.Origin.Platform != p.Slot.Platform || j.Origin.Arch != submitted.Arch) {
		return "", ErrInstanceChanged
	}
	if submitted.InstanceID == readback.InstanceID {
		if evaluationDigest(submitted) != evaluationDigest(readback) {
			return "", ErrInstanceChanged
		}
	} else if !readback.MountedAt.After(j.Submission.StartedAt) {
		return "", ErrInstanceChanged
	}
	return evaluationDigest([]any{submitted, readback}), nil
}
