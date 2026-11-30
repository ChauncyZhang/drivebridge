package manager

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/model"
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
		readCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		const maxAttempts = 3
		for attempt := 1; attempt <= maxAttempts; attempt++ {
			var header ai.RepositoryBootstrap
			err := callEndpoint(readCtx, ep, key, "/bootstrap", req, &header)
			if err != nil && !errors.Is(err, model.ErrVersionChanged) {
				break
			}
			after, afterKey, endpointErr := readAIEndpointAt(candidate.Root, candidate.ConfigFile)
			if endpointErr != nil {
				return waiting(endpointErr)
			}
			if ep != after || key != afterKey {
				return waiting(ErrInstanceChanged)
			}
			if err != nil {
				// The live writer committed while verifying the original
				// snapshot. Recheck the same owner within the original deadline.
				if attempt == maxAttempts || readCtx.Err() != nil {
					return waiting(errors.Join(err, readCtx.Err()))
				}
				continue
			}
			if !ai.ValidRepositoryBootstrap(req, header) {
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

func (m *Manager) retainedAIRoot(ctx context.Context, root string) (*AIRootInventoryState, error) {
	roster, err := m.readAIRootRoster(ctx)
	if err != nil {
		return nil, err
	}
	var found *AIRootInventoryState
	for _, original := range roster.Roots {
		if sameAIPath(original.ConfigFile, m.ConfigFile()) && sameAIPath(original.Root, root) {
			if found != nil {
				return nil, ErrAIRootRosterIntegrity
			}
			found = &original
		}
	}
	if found == nil {
		// A retained receipt that cannot be joined to its original roster may
		// be a physical alias or lost roster. There is no fresh-root authority.
		if _, err := os.Lstat(aiRosterReceipt(root)); !os.IsNotExist(err) {
			return nil, errors.Join(ErrAIRootRosterIntegrity, err)
		}
	}
	return found, nil
}

func (m *Manager) observeRetainedAIRoot(ctx context.Context, original AIRootInventoryState) (aiRepositoryBootstrapSnapshot, error) {
	if original.State == "waiting_integrity" || original.AliasOf != "" {
		return aiRepositoryBootstrapSnapshot{}, ErrAIRootRosterIntegrity
	}
	candidate := AIRootCandidate{ConfigFile: original.ConfigFile, Root: original.Root}
	req := ai.RepositoryBootstrapRequest{Root: original.Root, ConfigID: hashConfig(original.ConfigFile),
		Fence: uuid.NewString(), ExpectedSource: original.Source}
	value, err := m.resolveAIRepositoryBootstrap(ctx, candidate, req)
	if err != nil {
		return aiRepositoryBootstrapSnapshot{}, errors.Join(ErrAIRootRosterIntegrity, err)
	}
	if !original.bindsOriginal(value.Header) {
		return aiRepositoryBootstrapSnapshot{}, ErrAIRootRosterIntegrity
	}
	if !value.Offline {
		if err := ai.VerifyRepositoryFileIdentity(original.Root, value.Header.FileIdentity); err != nil {
			return aiRepositoryBootstrapSnapshot{}, errors.Join(ErrAIRootRosterIntegrity, err)
		}
	}
	return value, nil
}

func (m *Manager) retainedAIRunnerReady(ctx context.Context, original *AIRootInventoryState) error {
	if original == nil {
		return m.callAI(ctx, "/status", nil, nil)
	}
	snapshot, err := m.observeRetainedAIRoot(ctx, *original)
	if err != nil {
		return err
	}
	if snapshot.Offline {
		return ErrUnavailable
	}
	return retainedAIRunnerStatus(ctx, *original, snapshot)
}

func retainedAIRunnerStatus(ctx context.Context, original AIRootInventoryState, snapshot aiRepositoryBootstrapSnapshot) error {
	ep, key, err := readAIEndpointAt(original.Root, original.ConfigFile)
	if err != nil {
		return err
	}
	if ep.InstanceID != snapshot.RunnerInstance {
		return ErrInstanceChanged
	}
	if err := callEndpoint(ctx, ep, key, "/status", nil, nil); err != nil {
		return err
	}
	after, afterKey, err := readAIEndpointAt(original.Root, original.ConfigFile)
	if err != nil || after != ep || afterKey != key {
		return errors.Join(ErrInstanceChanged, err)
	}
	if err := ai.VerifyRepositoryFileIdentity(original.Root, snapshot.Header.FileIdentity); err != nil {
		return errors.Join(ErrAIRootRosterIntegrity, err)
	}
	return nil
}
