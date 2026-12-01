package manager

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/google/uuid"

	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/rclone/rclone/internal/bridge/store"
)

// openHistoryStore registers the original owning root and completes its source
// handshake before returning a bound protected Store. Callers must admit before
// runtime/config/path locks; this nested admission covers direct callers too.
// Only a new, unexposed intent may initialize a missing database.
func (m *Manager) openHistoryStore(ctx context.Context, o ownership, opt store.Options, allowCreate bool) (s *store.Store, err error) {
	if err = validateInstallationOwner(o); err != nil {
		return nil, err
	}
	ctx, release, err := platform.AdmitHistoryProtection(ctx, m.domain, o.Scope.IdentityHash, true)
	if err != nil {
		return nil, err
	}
	defer release()
	source, err := m.prepareHistoryStore(ctx, o, allowCreate)
	if err != nil {
		return nil, err
	}
	if opt.ExpectedHistorySource != "" && opt.ExpectedHistorySource != source {
		return nil, model.ErrIdentityChanged
	}
	opt.ExpectedHistorySource = source
	s, err = store.OpenProtected(ctx, o.Root, o.Scope, m.domain, opt)
	if err != nil {
		return nil, err
	}
	success := false
	opened := s
	defer func() {
		if !success {
			_ = opened.Close()
		}
	}()
	p, err := s.HistoryProtectionSnapshot(ctx, historyOwnerSnapshotRequest(o, uuid.NewString(), source))
	if err != nil {
		return nil, err
	}
	if _, err = m.bindHistoryRoot(ctx, o, p.Protection.Source); err != nil {
		return nil, errors.Join(ErrHistoryProtectionSnapshot, err)
	}
	if err = m.ensureHistoryRootSourceReceipt(ctx, o, p.Protection.Source); err != nil {
		return nil, errors.Join(ErrHistoryProtectionSnapshot, err)
	}
	if err = m.recordOwnership(o); err != nil {
		return nil, err
	}
	success = true
	return s, nil
}

// prepareHistoryStore runs before runtime ownership so a never-started mapping
// does not gain runtime files, while missing known roots fail before mutation.
func (m *Manager) prepareHistoryStore(ctx context.Context, o ownership, allowCreate bool) (string, error) {
	if err := validateInstallationOwner(o); err != nil {
		return "", err
	}
	c, err := m.historyRootSnapshot(ctx, o.Scope.IdentityHash)
	if err != nil {
		name := m.historyRootCataloguePath(o.Scope.IdentityHash)
		if !historyRootMetadataAbsent(name) {
			return "", err
		}
		c = historyRootCatalogue{}
	}
	known, initialAbsent, source := false, true, ""
	for _, root := range c.Roots {
		if root.Owner.Root != o.Root {
			continue
		}
		if root.Owner.Scope != o.Scope {
			return "", model.ErrIdentityChanged
		}
		if root.State == "retired" {
			return "", ErrHistoryProtectionSnapshot
		}
		known = true
		initialAbsent = initialAbsent && root.InitialAbsent
		if root.Source != "" {
			source = root.Source
		}
	}
	path := filepath.Join(o.Root, "store.db")
	if err = platform.CheckNoSymlinks(path); err != nil {
		return "", err
	}
	info, statErr := os.Stat(path)
	if statErr != nil && !os.IsNotExist(statErr) {
		return "", statErr
	}
	if statErr == nil && (!info.Mode().IsRegular() || info.Size() == 0) {
		return "", ErrHistoryProtectionSnapshot
	}
	if os.IsNotExist(statErr) {
		if known && (source != "" || !initialAbsent) {
			return "", ErrHistoryProtectionSnapshot
		}
		if !known {
			other := &Manager{domain: m.domain, options: Options{ConfigFile: o.ConfigFile}}
			owners, e := other.owners(ctx)
			if e != nil {
				return "", e
			}
			for _, old := range owners {
				if old.Root == o.Root {
					return "", ErrHistoryProtectionSnapshot
				}
			}
		}
		if !allowCreate {
			return "", errNoState
		}
	}
	if _, err = m.registerHistoryRoot(ctx, o); err != nil {
		return "", err
	}
	return source, nil
}
