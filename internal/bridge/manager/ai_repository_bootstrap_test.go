package manager

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAIRepositoryBootstrapResolvesHistoricalOriginalLiveOrOffline(t *testing.T) {
	for _, mode := range []string{"live", "offline", "live_without_endpoint"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			m, _, _, _ := fixture(t, nil)
			historical, mount, _, _ := fixture(t, nil)
			spec, err := historical.spec(ctx, mount)
			require.NoError(t, err)
			root := filepath.Join(spec.Config.StateDir, "ai", hashConfig(historical.ConfigFile()))
			scope := ai.RepositoryScope{ConfigID: hashConfig(historical.ConfigFile()), Accounts: []ai.RepositoryAccount{{ProfileID: spec.Profile.ID, IdentityHash: spec.Profile.IdentityHash}}}
			r, err := ai.OpenProtectedRepository(ctx, root, scope, historical.domain, ai.RepositoryOptions{})
			require.NoError(t, err)
			header, err := r.ProtectionIdentity(ctx)
			require.NoError(t, err)
			req := ai.RepositoryBootstrapRequest{Root: root, ConfigID: scope.ConfigID, Fence: uuid.NewString(), ExpectedSource: header.Source}
			want, err := r.RepositoryBootstrap(ctx, req)
			require.NoError(t, err)
			candidate := AIRootCandidate{ConfigFile: historical.ConfigFile(), Root: root, State: "unverified_database"}
			if mode == "live" {
				closeServer, err := historical.serveAI(ctx, root, r, nil, &ai.Runner{Repository: r})
				require.NoError(t, err)
				defer closeServer()
				defer r.Close()
			} else if mode == "offline" {
				require.NoError(t, r.Close())
			} else {
				defer r.Close()
			}
			// Current config and current state no longer locate the original root.
			require.NoError(t, historical.updateConfig(ctx, func(c *config.Config) error {
				c.StateDir = filepath.Join(filepath.Dir(c.StateDir), "moved-ai-state")
				return nil
			}))
			release, err := platform.AcquireHistoryProtectionAt(ctx, historical.domain, spec.Profile.IdentityHash, false)
			require.NoError(t, err)
			defer release()
			before := catalogueDiscoveryTree(t, root)
			limited, cancel := context.WithTimeout(ctx, time.Second)
			defer cancel()
			got, err := m.resolveAIRepositoryBootstrap(limited, candidate, req)
			if mode == "live_without_endpoint" {
				require.ErrorIs(t, err, ErrAIRepositoryBootstrapUnavailable)
				require.Equal(t, aiRepositoryBootstrapSnapshot{}, got)
			} else {
				require.NoError(t, err)
				require.Equal(t, want, got.Header)
				require.Equal(t, mode == "offline", got.Offline)
				if mode == "live" {
					require.NotEmpty(t, got.RunnerInstance)
				}
			}
			require.Equal(t, before, catalogueDiscoveryTree(t, root))
		})
	}
}

func TestAIRepositoryBootstrapRPCRequiresAuthenticationAndOriginalRequest(t *testing.T) {
	ctx := context.Background()
	m, _, _, _ := fixture(t, nil)
	root, err := m.aiRoot(ctx)
	require.NoError(t, err)
	r, err := ai.OpenRepository(root)
	require.NoError(t, err)
	defer r.Close()
	closeServer, err := m.serveAI(ctx, root, r, nil, &ai.Runner{Repository: r})
	require.NoError(t, err)
	defer closeServer()
	ep, _, err := m.readAIEndpoint(ctx)
	require.NoError(t, err)
	res, err := http.Post(ep.Address+"/bootstrap", "application/json", strings.NewReader(`{}`))
	require.NoError(t, err)
	res.Body.Close()
	require.Equal(t, http.StatusForbidden, res.StatusCode)
	req := ai.RepositoryBootstrapRequest{Root: root, ConfigID: hashConfig(m.ConfigFile()), Fence: uuid.NewString()}
	var out ai.RepositoryBootstrap
	require.NoError(t, m.callAI(ctx, "/bootstrap", req, &out))
	require.True(t, ai.ValidRepositoryBootstrap(req, out))
	for _, field := range []string{"method", "root", "fence", "source"} {
		t.Run(field, func(t *testing.T) {
			bad := req
			var input any = bad
			switch field {
			case "method":
				input = nil
			case "root":
				bad.Root = filepath.Dir(root)
				input = bad
			case "fence":
				bad.Fence = ""
				input = bad
			case "source":
				bad.ExpectedSource = uuid.NewString()
				input = bad
			}
			var rejected ai.RepositoryBootstrap
			require.Error(t, m.callAI(ctx, "/bootstrap", input, &rejected))
			require.Zero(t, rejected.Revision)
		})
	}
}

func TestAIRepositoryBootstrapRefusesForgedOrChangingEndpoint(t *testing.T) {
	for _, mutation := range []string{"root", "fence", "source", "config", "revision", "endpoint_generation"} {
		t.Run(mutation, func(t *testing.T) {
			ctx := context.Background()
			m, _, _, _ := fixture(t, nil)
			root, err := m.aiRoot(ctx)
			require.NoError(t, err)
			r, err := ai.OpenRepository(root)
			require.NoError(t, err)
			defer r.Close() // fallback must not bypass an unavailable original owner
			req := ai.RepositoryBootstrapRequest{Root: root, ConfigID: hashConfig(m.ConfigFile()), Fence: uuid.NewString()}
			want, err := r.RepositoryBootstrap(ctx, req)
			require.NoError(t, err)
			ep := endpoint{SchemaVersion: 1, ConfigFile: m.ConfigFile(), InstanceID: uuid.NewString(), PID: os.Getpid(), KeyRef: "control.key"}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got := want
				switch mutation {
				case "root":
					got.Root = filepath.Dir(root)
				case "fence":
					got.Fence = uuid.NewString()
				case "source":
					got.Source = uuid.NewString()
				case "config":
					got.Scope = &ai.RepositoryScope{ConfigID: strings.Repeat("d", 64)}
				case "revision":
					got.Revision = 0
				case "endpoint_generation":
					changed := ep
					changed.InstanceID = uuid.NewString()
					_ = atomicJSON(filepath.Join(root, "endpoint.json"), changed)
				}
				raw, err := json.Marshal(got)
				require.NoError(t, err)
				_ = json.NewEncoder(w).Encode(envelope{InstanceID: ep.InstanceID, PID: ep.PID, ConfigFile: ep.ConfigFile, Ready: true, Data: raw})
			}))
			defer server.Close()
			ep.Address = server.URL
			require.NoError(t, atomicJSON(filepath.Join(root, "endpoint.json"), ep))
			require.NoError(t, os.WriteFile(filepath.Join(root, "control.key"), []byte(strings.Repeat("a", 64)), 0600))
			candidate := AIRootCandidate{ConfigFile: m.ConfigFile(), Root: root}
			out, err := m.resolveAIRepositoryBootstrap(ctx, candidate, req)
			require.ErrorIs(t, err, ErrAIRepositoryBootstrapUnavailable)
			require.Equal(t, aiRepositoryBootstrapSnapshot{}, out)
		})
	}
}

func TestAIRepositoryBootstrapResolvesEvolvedMembershipWithoutGenesisRewrite(t *testing.T) {
	for _, mode := range []string{"live", "offline"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			m, mount, _, _ := fixture(t, nil)
			spec, err := m.spec(ctx, mount)
			require.NoError(t, err)
			root, err := m.aiRoot(ctx)
			require.NoError(t, err)
			scope := ai.RepositoryScope{ConfigID: hashConfig(m.ConfigFile()), Accounts: []ai.RepositoryAccount{{ProfileID: spec.Profile.ID, IdentityHash: spec.Profile.IdentityHash}}}
			r, err := ai.OpenProtectedRepository(ctx, root, scope, m.domain, ai.RepositoryOptions{})
			require.NoError(t, err)
			genesis, err := r.ProtectionIdentity(ctx)
			require.NoError(t, err)
			require.NoError(t, r.Close())
			scope.Accounts = append(scope.Accounts, ai.RepositoryAccount{ProfileID: spec.Profile.ID, IdentityHash: "historical-account-epoch"})
			r, err = ai.OpenProtectedRepository(ctx, root, scope, m.domain, ai.RepositoryOptions{ExpectedSource: genesis.Source})
			require.NoError(t, err)
			if mode == "live" {
				closeServer, err := m.serveAI(ctx, root, r, nil, &ai.Runner{Repository: r})
				require.NoError(t, err)
				defer closeServer()
				defer r.Close()
			} else {
				require.NoError(t, r.Close())
			}
			owned, release, err := platform.AdmitAIRepositoryProtection(ctx, m.domain, scope.ConfigID, false)
			require.NoError(t, err)
			defer release()
			req := ai.RepositoryBootstrapRequest{Root: root, ConfigID: scope.ConfigID, Fence: uuid.NewString(), ExpectedSource: genesis.Source}
			before := catalogueDiscoveryTree(t, root)
			got, err := m.resolveAIRepositoryBootstrap(owned, AIRootCandidate{ConfigFile: m.ConfigFile(), Root: root}, req)
			require.NoError(t, err, "readonly original bootstrap cannot reacquire config ownership")
			require.Equal(t, "4", got.Header.Floor)
			require.Equal(t, genesis.ScopeHash, got.Header.ScopeHash)
			require.Equal(t, genesis.Scope, *got.Header.Scope)
			require.Len(t, got.Header.Membership.Accounts, 2)
			require.Equal(t, before, catalogueDiscoveryTree(t, root))
		})
	}
}

func TestAIRepositoryBootstrapRechecksSameLiveOwnerAfterConcurrentCommit(t *testing.T) {
	for _, variant := range []string{"stable", "changed_endpoint", "changed_key", "unavailable", "still_changing"} {
		t.Run(variant, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
			defer cancel()
			m, _, _, _ := fixture(t, nil)
			root, err := m.aiRoot(ctx)
			require.NoError(t, err)
			repo, err := ai.OpenRepository(root)
			require.NoError(t, err)
			defer repo.Close()
			req := ai.RepositoryBootstrapRequest{Root: root, ConfigID: hashConfig(m.ConfigFile()), Fence: uuid.NewString()}
			original, err := repo.RepositoryBootstrap(ctx, req)
			require.NoError(t, err)

			ep := endpoint{SchemaVersion: 1, ConfigFile: m.ConfigFile(), InstanceID: uuid.NewString(), PID: os.Getpid(), KeyRef: "control.key"}
			key := strings.Repeat("b", 64)
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "Bearer "+key, r.Header.Get("Authorization"))
				assert.Equal(t, ep.InstanceID, r.Header.Get("X-DriveBridge-Instance"))
				var input ai.RepositoryBootstrapRequest
				if err := json.NewDecoder(r.Body).Decode(&input); !assert.NoError(t, err) || !assert.Equal(t, req, input) {
					http.Error(w, "request did not match the original observation", http.StatusBadRequest)
					return
				}
				reply := envelope{InstanceID: ep.InstanceID, PID: ep.PID, ConfigFile: ep.ConfigFile, Ready: true}
				first := requests.Add(1) == 1
				if first {
					assert.NoError(t, repo.ReservePlan(r.Context(), uuid.NewString(), "independent-local-metadata"))
					switch variant {
					case "changed_endpoint":
						changed := ep
						changed.InstanceID = uuid.NewString()
						assert.NoError(t, atomicJSON(filepath.Join(root, "endpoint.json"), changed))
					case "changed_key":
						assert.NoError(t, os.WriteFile(filepath.Join(root, "control.key"), []byte(strings.Repeat("c", 64)), 0600))
					}
				}
				switch {
				case variant == "unavailable":
					reply.Error = ErrorInfo(ErrUnavailable)
				case first || variant == "still_changing":
					reply.Error = ErrorInfo(model.ErrVersionChanged)
				default:
					header, err := repo.RepositoryBootstrap(r.Context(), input)
					assert.NoError(t, err)
					reply.Data, err = json.Marshal(header)
					assert.NoError(t, err)
				}
				assert.NoError(t, json.NewEncoder(w).Encode(reply))
			}))
			defer server.Close()
			ep.Address = server.URL
			require.NoError(t, atomicJSON(filepath.Join(root, "endpoint.json"), ep))
			require.NoError(t, os.WriteFile(filepath.Join(root, "control.key"), []byte(key), 0600))

			observed, err := m.resolveAIRepositoryBootstrap(ctx, AIRootCandidate{ConfigFile: m.ConfigFile(), Root: root}, req)
			if variant == "stable" {
				require.NoError(t, err)
				require.Equal(t, ep.InstanceID, observed.RunnerInstance)
				require.Equal(t, original.FileIdentity, observed.Header.FileIdentity)
				require.Greater(t, observed.Header.Revision, original.Revision)
				require.False(t, observed.Offline)
				require.EqualValues(t, 2, requests.Load())
				return
			}
			require.ErrorIs(t, err, ErrAIRepositoryBootstrapUnavailable)
			require.Equal(t, aiRepositoryBootstrapSnapshot{}, observed)
			if variant == "still_changing" {
				require.ErrorIs(t, err, model.ErrVersionChanged)
				require.EqualValues(t, 3, requests.Load(), "the same-owner retry needs a fixed attempt cap")
				return
			}
			if variant == "changed_endpoint" || variant == "changed_key" {
				require.ErrorIs(t, err, ErrInstanceChanged)
			}
			require.EqualValues(t, 1, requests.Load())
		})
	}
}
