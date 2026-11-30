package manager

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/stretchr/testify/require"
)

func TestAIRepositoryInventoryReadsOriginalAcrossConfigMoveWithoutAdmission(t *testing.T) {
	for _, mode := range []string{"live", "offline"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			caller, _, _, _ := fixture(t, nil)
			owner, mount, _, _ := fixture(t, nil)
			spec, err := owner.spec(ctx, mount)
			require.NoError(t, err)
			root, err := owner.aiRoot(ctx)
			require.NoError(t, err)
			r, err := ai.OpenRepository(root)
			require.NoError(t, err)
			task, err := r.Enqueue(ctx, model.AITarget{DiagnosticCycle: "original-unattributed-probe"}, "probe", "original")
			require.NoError(t, err)
			task, err = r.Cancel(ctx, task.ID)
			require.NoError(t, err)
			limits := config.DefaultAISettings().Budgets
			limits.DailyCalls, limits.CycleCalls = 1, 1
			now := time.Now().UTC()
			_, err = r.ReserveCall(ctx, task.CycleID, "diagnose", limits, now)
			require.NoError(t, err)
			if mode == "live" {
				closeServer, err := owner.serveAI(ctx, root, r, nil, &ai.Runner{Repository: r})
				require.NoError(t, err)
				defer closeServer()
				defer r.Close()
			} else {
				require.NoError(t, r.Close())
			}
			candidate := AIRootCandidate{ConfigFile: owner.ConfigFile(), Root: root}
			base := ai.RepositoryBootstrapRequest{Root: root, ConfigID: hashConfig(owner.ConfigFile()), Fence: uuid.NewString()}
			snapshot, err := caller.resolveAIRepositoryBootstrap(ctx, candidate, base)
			require.NoError(t, err)
			require.NoError(t, owner.updateConfig(ctx, func(c *config.Config) error {
				c.StateDir = filepath.Join(filepath.Dir(c.StateDir), "moved-state")
				return nil
			}))
			release, err := platform.AcquireHistoryProtectionAt(ctx, owner.domain, spec.Profile.IdentityHash, false)
			require.NoError(t, err)
			defer release()
			before, err := os.ReadFile(filepath.Join(root, "ai.db"))
			require.NoError(t, err)
			request := ai.RepositoryInventoryRequest{Bootstrap: base, Snapshot: snapshot.Header, Limit: 2}
			seen := map[string]bool{}
			for i := 0; ; i++ {
				require.Less(t, i, 100)
				limited, cancel := context.WithTimeout(ctx, time.Second)
				page, err := caller.resolveAIRepositoryInventory(limited, candidate, snapshot, request)
				cancel()
				require.NoError(t, err, "real authenticated original-root composition must work while account exclusive is held")
				require.True(t, ai.ValidRepositoryInventory(request, page))
				for _, row := range page.Rows {
					if len(row.Position.Buckets) == 1 {
						seen[string(row.Position.Buckets[0])+":"+string(row.Position.Key)] = true
					}
				}
				if page.Exhausted {
					break
				}
				request.After = page.Next
			}
			require.True(t, seen["tasks:"+task.ID])
			require.Empty(t, snapshot.Header.Source)
			require.Nil(t, snapshot.Header.Scope)
			after, err := os.ReadFile(filepath.Join(root, "ai.db"))
			require.NoError(t, err)
			require.Equal(t, before, after)
			release()
			if mode == "offline" {
				r, err = ai.OpenRepository(root)
				require.NoError(t, err)
				defer r.Close()
			}
			got, err := r.Task(ctx, task.ID)
			require.NoError(t, err)
			require.Equal(t, task, got)
			_, err = r.ReserveCall(ctx, "new-probe-must-not-buy-budget", "diagnose", limits, now)
			require.ErrorIs(t, err, ai.ErrBudget)
		})
	}
}

func TestAIRepositoryInventoryRPCAuthenticatesAndRejectsForgedInput(t *testing.T) {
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
	response, err := http.Post(ep.Address+"/bootstrap/inventory", "application/json", strings.NewReader(`{}`))
	require.NoError(t, err)
	response.Body.Close()
	require.Equal(t, http.StatusForbidden, response.StatusCode)
	base := ai.RepositoryBootstrapRequest{Root: root, ConfigID: hashConfig(m.ConfigFile()), Fence: uuid.NewString()}
	header, err := r.RepositoryBootstrap(ctx, base)
	require.NoError(t, err)
	request := ai.RepositoryInventoryRequest{Bootstrap: base, Snapshot: header, Limit: 2}
	var page ai.RepositoryInventoryPage
	require.NoError(t, m.callAI(ctx, "/bootstrap/inventory", request, &page))
	require.True(t, ai.ValidRepositoryInventory(request, page))
	for _, mutation := range []string{"get", "config", "root", "fence", "limit", "unknown_field"} {
		t.Run(mutation, func(t *testing.T) {
			bad := request
			var input any = bad
			switch mutation {
			case "get":
				input = nil
			case "config":
				bad.Bootstrap.ConfigID = strings.Repeat("d", 64)
				input = bad
			case "root":
				bad.Bootstrap.Root = filepath.Dir(root)
				input = bad
			case "fence":
				bad.Bootstrap.Fence = ""
				input = bad
			case "limit":
				bad.Limit = 0
				input = bad
			case "unknown_field":
				input = map[string]any{"bootstrap": base, "snapshot": header, "limit": 2, "repair_original": true}
			}
			var rejected ai.RepositoryInventoryPage
			require.Error(t, m.callAI(ctx, "/bootstrap/inventory", input, &rejected))
			require.Equal(t, ai.RepositoryInventoryPage{}, rejected)
		})
	}
}

func TestAIRepositoryInventoryRejectsForgedPageAndChangedOriginalRunner(t *testing.T) {
	for _, mutation := range []string{"baseline", "snapshot", "duplicate", "digest", "negative_bytes", "continuation", "continuation_snapshot", "empty_success", "endpoint_generation", "original_instance"} {
		t.Run(mutation, func(t *testing.T) {
			ctx := context.Background()
			m, _, _, _ := fixture(t, nil)
			root, err := m.aiRoot(ctx)
			require.NoError(t, err)
			r, err := ai.OpenRepository(root)
			require.NoError(t, err)
			defer r.Close()
			base := ai.RepositoryBootstrapRequest{Root: root, ConfigID: hashConfig(m.ConfigFile()), Fence: uuid.NewString()}
			header, err := r.RepositoryBootstrap(ctx, base)
			require.NoError(t, err)
			req := ai.RepositoryInventoryRequest{Bootstrap: base, Snapshot: header, Limit: 500}
			want, err := r.RepositoryInventory(ctx, req)
			require.NoError(t, err)
			require.True(t, ai.ValidRepositoryInventory(req, want))
			require.Greater(t, len(want.Rows), 1)
			ep := endpoint{SchemaVersion: 1, ConfigFile: m.ConfigFile(), InstanceID: uuid.NewString(), PID: os.Getpid(), KeyRef: "control.key"}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				body, err := json.Marshal(want)
				require.NoError(t, err)
				var forged ai.RepositoryInventoryPage
				require.NoError(t, json.Unmarshal(body, &forged))
				switch mutation {
				case "snapshot":
					forged.Snapshot.Revision++
				case "duplicate":
					forged.Rows[1] = forged.Rows[0]
				case "digest", "negative_bytes":
					for i := range forged.Rows {
						if !forged.Rows[i].Bucket {
							if mutation == "digest" {
								forged.Rows[i].ValueSHA256 = "damaged"
							} else {
								forged.Rows[i].ValueBytes = -1
							}
							break
						}
					}
				case "continuation":
					forged.Exhausted = false
					forged.Next = &ai.RepositoryInventoryPosition{Key: []byte("missing-original")}
				case "continuation_snapshot":
					forged.Exhausted = false
					position := forged.Rows[len(forged.Rows)-1].Position
					position.SnapshotSHA256 = strings.Repeat("e", 64)
					forged.Next = &position
				case "empty_success":
					forged.Rows = nil
				case "endpoint_generation":
					changed := ep
					changed.InstanceID = uuid.NewString()
					require.NoError(t, atomicJSON(filepath.Join(root, "endpoint.json"), changed))
				}
				raw, err := json.Marshal(forged)
				require.NoError(t, err)
				require.NoError(t, json.NewEncoder(w).Encode(envelope{InstanceID: ep.InstanceID, PID: ep.PID, ConfigFile: ep.ConfigFile, Ready: true, Data: raw}))
			}))
			defer server.Close()
			ep.Address = server.URL
			require.NoError(t, os.WriteFile(filepath.Join(root, "control.key"), []byte(strings.Repeat("c", 64)), 0600))
			require.NoError(t, atomicJSON(filepath.Join(root, "endpoint.json"), ep))
			original := aiRepositoryBootstrapSnapshot{Header: header, RunnerInstance: ep.InstanceID}
			if mutation == "original_instance" {
				original.RunnerInstance = uuid.NewString()
			}
			page, err := m.resolveAIRepositoryInventory(ctx, AIRootCandidate{ConfigFile: m.ConfigFile(), Root: root}, original, req)
			if mutation == "baseline" {
				require.NoError(t, err)
				require.Equal(t, want, page)
			} else {
				require.ErrorIs(t, err, ErrAIRepositoryBootstrapUnavailable)
				require.Equal(t, ai.RepositoryInventoryPage{}, page)
			}
		})
	}
}
