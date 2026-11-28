package manager

import (
	"context"
	"errors"
	"path/filepath"
	"time"

	"github.com/rclone/rclone/internal/bridge/ai"
)

var ErrAIRepositoryBootstrapUnavailable = errors.New("original AI repository bootstrap unavailable")

type aiRepositoryBootstrapSnapshot struct {
	Header         ai.RepositoryBootstrap
	RunnerInstance string
	Offline        bool
}

func (m *Manager) resolveAIRepositoryBootstrap(ctx context.Context, candidate AIRootCandidate, req ai.RepositoryBootstrapRequest) (aiRepositoryBootstrapSnapshot, error) {
	waiting := func(err error) (aiRepositoryBootstrapSnapshot, error) {
		return aiRepositoryBootstrapSnapshot{}, errors.Join(ErrAIRepositoryBootstrapUnavailable, err)
	}
	if err := ctx.Err(); err != nil {
		return waiting(err)
	}
	if !filepath.IsAbs(candidate.ConfigFile) || filepath.Clean(candidate.ConfigFile) != candidate.ConfigFile || candidate.Root != req.Root || hashConfig(candidate.ConfigFile) != req.ConfigID || filepath.Base(candidate.Root) != req.ConfigID || !validID(req.Fence) || req.ExpectedSource != "" && !validID(req.ExpectedSource) {
		return waiting(ErrConfig)
	}
	ep, key, endpointErr := readAIEndpointAt(candidate.Root, candidate.ConfigFile)
	if endpointErr == nil {
		var header ai.RepositoryBootstrap
		readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		err := callEndpoint(readCtx, ep, key, "/bootstrap", req, &header)
		cancel()
		if err == nil {
			if !ai.ValidRepositoryBootstrap(req, header) {
				return waiting(ErrInstanceChanged)
			}
			after, afterKey, err := readAIEndpointAt(candidate.Root, candidate.ConfigFile)
			if err != nil {
				return waiting(err)
			}
			if ep != after || key != afterKey {
				return waiting(ErrInstanceChanged)
			}
			return aiRepositoryBootstrapSnapshot{Header: header, RunnerInstance: ep.InstanceID}, nil
		}
	}
	if err := ctx.Err(); err != nil {
		return waiting(err)
	}
	// The readonly bbolt lock must exclude the original writer. A failed RPC,
	// missing endpoint or old protocol never authorizes opening a fresh database.
	header, err := ai.ReadRepositoryBootstrap(ctx, req)
	if err != nil {
		return waiting(err)
	}
	if !ai.ValidRepositoryBootstrap(req, header) {
		return waiting(ErrInstanceChanged)
	}
	return aiRepositoryBootstrapSnapshot{Header: header, Offline: true}, nil
}
