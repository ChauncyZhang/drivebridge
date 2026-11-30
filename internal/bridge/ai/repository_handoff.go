package ai

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
)

func expectedBootstrapRequest(configID string, observed RepositoryBootstrap) RepositoryBootstrapRequest {
	return RepositoryBootstrapRequest{Root: observed.Root, ConfigID: configID, Fence: observed.Fence, ExpectedSource: observed.Source}
}

func bindExpectedBootstrap(dir, configID string, options RepositoryOptions) (RepositoryOptions, error) {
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
	if json.Unmarshal(raw, &observed) != nil || !ValidRepositoryBootstrap(expectedBootstrapRequest(configID, observed), observed) || observed.Root != dir || !repositoryHash(observed.FileIdentity) || options.ExpectedSource != "" && options.ExpectedSource != observed.Source {
		return options, model.ErrIdentityChanged
	}
	options.ExpectedBootstrap = &observed
	options.observedConfigID = configID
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
	if r.fileIdentity != r.expectedBootstrap.FileIdentity {
		return model.ErrVersionChanged
	}
	return r.checkOriginalFile()
}

func (r *Repository) checkOriginalFile() error {
	return verifyRepositoryPath(filepath.Join(r.dir, "ai.db"), r.fileInfo)
}

func verifyRepositoryPath(path string, opened os.FileInfo) error {
	if opened == nil {
		return model.ErrVersionChanged
	}
	if err := platform.CheckNoSymlinks(path); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || !os.SameFile(opened, info) {
		return model.ErrVersionChanged
	}
	return nil
}

// VerifyRepositoryFileIdentity identifies the current path without opening a
// bbolt transaction, so an older live runner's detached handle cannot prove it.
func VerifyRepositoryFileIdentity(root, expected string) error {
	if !filepath.IsAbs(root) || filepath.Clean(root) != root || !repositoryHash(expected) {
		return model.ErrIdentityChanged
	}
	path := filepath.Join(root, "ai.db")
	file, err := openRegularRepositoryReadOnly(path)
	if err != nil {
		return err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil {
		return err
	}
	actual, err := repositoryFileIdentity(file)
	if err != nil {
		return err
	}
	if actual != expected {
		return model.ErrVersionChanged
	}
	return verifyRepositoryPath(path, opened)
}

func (r *Repository) observationHash() string {
	if r.expectedBootstrap == nil {
		return ""
	}
	return hashJSON(r.expectedBootstrap)
}

// OpenObservedLegacyRepository attaches the native runner to the exact original
// legacy database admitted by the source roster. Existing tasks and usage stay
// in that database until the protected handoff is ready.
func OpenObservedLegacyRepository(ctx context.Context, root, configID string, observed RepositoryBootstrap) (*Repository, error) {
	if observed.State != "legacy_unattributed" {
		return nil, ErrRepositoryProtectionRequired
	}
	options, err := bindExpectedBootstrap(root, configID, RepositoryOptions{ExpectedBootstrap: &observed})
	if err != nil {
		return nil, err
	}
	return openRepository(ctx, root, nil, options)
}

func openRegularRepositoryReadOnly(path string) (*os.File, error) {
	if err := platform.CheckNoSymlinks(path); err != nil {
		return nil, err
	}
	before, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !before.Mode().IsRegular() {
		return nil, ErrEvidenceIntegrity
	}
	file, err := openRepositoryReadOnly(path)
	if err != nil {
		return nil, err
	}
	opened, err := file.Stat()
	if err == nil && (!opened.Mode().IsRegular() || !os.SameFile(before, opened)) {
		err = model.ErrVersionChanged
	}
	if err != nil {
		return nil, errors.Join(err, file.Close())
	}
	return file, nil
}
