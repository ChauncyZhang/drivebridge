package ai

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"

	"github.com/rclone/rclone/internal/bridge/model"
)

func expectedBootstrapRequest(configID string, observed RepositoryBootstrap) RepositoryBootstrapRequest {
	return RepositoryBootstrapRequest{Root: observed.Root, ConfigID: configID, Fence: observed.Fence, ExpectedSource: observed.Source}
}

func bindExpectedBootstrap(dir string, scope RepositoryScope, options RepositoryOptions) (RepositoryOptions, error) {
	if options.ExpectedBootstrap == nil {
		return options, nil
	}
	// The caller's mutable slices/pointers must not alter the original accepted
	// observation while admission, backup or publication is pending.
	raw, err := json.Marshal(options.ExpectedBootstrap)
	if err != nil {
		return options, err
	}
	var observed RepositoryBootstrap
	if json.Unmarshal(raw, &observed) != nil || !ValidRepositoryBootstrap(expectedBootstrapRequest(scope.ConfigID, observed), observed) || observed.Root != dir || !repositoryHash(observed.FileIdentity) || options.ExpectedSource != "" && options.ExpectedSource != observed.Source {
		return options, model.ErrIdentityChanged
	}
	options.ExpectedBootstrap = &observed
	if options.ExpectedSource == "" {
		options.ExpectedSource = observed.Source
	}
	return options, nil
}

func (r *Repository) checkObservedOriginal(ctx context.Context, configID string) error {
	if r.expectedBootstrap == nil {
		return nil
	}
	if err := r.checkObservedFile(); err != nil {
		return err
	}
	reader := &Repository{db: r.db, dir: r.dir, fileIdentity: r.fileIdentity, fileInfo: r.fileInfo}
	actual, err := reader.RepositoryBootstrap(ctx, expectedBootstrapRequest(configID, *r.expectedBootstrap))
	if err != nil {
		return err
	}
	if hashJSON(actual) != hashJSON(r.expectedBootstrap) {
		return model.ErrVersionChanged
	}
	return r.checkObservedFile()
}

func (r *Repository) checkObservedFile() error {
	if r.expectedBootstrap == nil {
		return nil
	}
	if r.fileIdentity != r.expectedBootstrap.FileIdentity || r.fileInfo == nil {
		return model.ErrVersionChanged
	}
	path := filepath.Join(r.dir, "ai.db")
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || !os.SameFile(r.fileInfo, info) {
		return model.ErrVersionChanged
	}
	return nil
}

func (r *Repository) observationHash() string {
	if r.expectedBootstrap == nil {
		return ""
	}
	return hashJSON(r.expectedBootstrap)
}
