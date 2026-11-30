package manager

import (
	"context"
	"errors"
	"github.com/rclone/rclone/internal/bridge/ai"
	"path/filepath"
	"time"
)

func (m *Manager) resolveAIRepositoryInventory(ctx context.Context, candidate AIRootCandidate, original aiRepositoryBootstrapSnapshot, req ai.RepositoryInventoryRequest) (ai.RepositoryInventoryPage, error) {
	waiting := func(err error) (ai.RepositoryInventoryPage, error) {
		return ai.RepositoryInventoryPage{}, errors.Join(ErrAIRepositoryBootstrapUnavailable, err)
	}
	if err := ctx.Err(); err != nil {
		return waiting(err)
	}
	if !filepath.IsAbs(candidate.ConfigFile) || filepath.Clean(candidate.ConfigFile) != candidate.ConfigFile || candidate.Root != req.Bootstrap.Root || filepath.Base(candidate.Root) != hashConfig(candidate.ConfigFile) || req.Bootstrap.ConfigID != hashConfig(candidate.ConfigFile) || aiRootDigest(original.Header) != aiRootDigest(req.Snapshot) || !ai.ValidRepositoryBootstrap(req.Bootstrap, req.Snapshot) {
		return waiting(ErrConfig)
	}
	var page ai.RepositoryInventoryPage
	if original.Offline {
		if original.RunnerInstance != "" {
			return waiting(ErrInstanceChanged)
		}
		var err error
		page, err = ai.ReadRepositoryInventory(ctx, req)
		if err != nil {
			return waiting(err)
		}
	} else {
		ep, key, err := readAIEndpointAt(candidate.Root, candidate.ConfigFile)
		if err != nil {
			return waiting(err)
		}
		if original.RunnerInstance == "" || ep.InstanceID != original.RunnerInstance {
			return waiting(ErrInstanceChanged)
		}
		readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		err = callEndpoint(readCtx, ep, key, "/bootstrap/inventory", req, &page)
		cancel()
		if err != nil {
			return waiting(err)
		}
		after, afterKey, err := readAIEndpointAt(candidate.Root, candidate.ConfigFile)
		if err != nil {
			return waiting(err)
		}
		if ep != after || key != afterKey {
			return waiting(ErrInstanceChanged)
		}
	}
	if !ai.ValidRepositoryInventory(req, page) {
		return waiting(ErrInstanceChanged)
	}
	if err := ctx.Err(); err != nil {
		return waiting(err)
	}
	return page, nil
}
