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
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/rclone/rclone/internal/bridge/store"
	"github.com/stretchr/testify/require"
)

func TestAITargetOwnerAuthenticatedOriginalWorkerUnderExclusiveProtection(t *testing.T) {
	m, o, s := snapshotFixture(t)
	ctx := context.Background()
	en, err := s.ObserveEntry(ctx, store.Observation{Remote: "original.bin", Kind: model.KindFile, Token: "original-provider-object"})
	require.NoError(t, err)
	spec, err := m.spec(ctx, o.Scope.MountID)
	require.NoError(t, err)
	w := &worker{manager: m, spec: spec, instance: uuid.NewString(), services: &workerServices{store: s}, ready: true}
	closeServer, err := m.serveWorker(w)
	require.NoError(t, err)
	defer closeServer()
	owner := snapshotOwnerRequest(t, o, s)
	original := model.AITarget{MountID: o.Scope.MountID, EntryID: en.ID, DiagnosticCycle: "original-cycle"}
	req := model.AITargetOwnershipRequest{Owner: owner, Target: original}
	owned, release, err := platform.AdmitHistoryProtection(ctx, m.domain, o.Scope.IdentityHash, false)
	require.NoError(t, err)
	defer release()
	limited, cancel := context.WithTimeout(owned, time.Second)
	defer cancel()
	var proof model.AITargetOwnership
	require.NoError(t, m.call(limited, o.Scope.MountID, "/ai/target-owner", req, &proof))
	require.Equal(t, original, proof.OriginalTarget)
	require.Equal(t, o.Scope.ProfileID, proof.Target.ProfileID)
	require.Equal(t, "file_entry", proof.Target.Type)
	require.Equal(t, o.Scope.IdentityHash, proof.IdentityHash, "binary resource digests cannot substitute for original verified account identity")
	require.Equal(t, owner.ExpectedSource, proof.Source)
	require.Equal(t, owner.Fence, proof.Fence)
	for _, field := range []string{"method", "profile", "identity", "root", "source", "scope", "fence", "target_mount", "target_entry"} {
		t.Run(field, func(t *testing.T) {
			bad := req
			switch field {
			case "profile":
				bad.Owner.ProfileID = model.ProfileID(uuid.NewString())
			case "identity":
				bad.Owner.IdentityHash = "unrelated-verified-account"
			case "root":
				bad.Owner.Root = filepath.Dir(o.Root)
			case "source":
				bad.Owner.ExpectedSource = uuid.NewString()
			case "scope":
				bad.Owner.ScopeHash = "foreign-scope"
			case "fence":
				bad.Owner.Fence = ""
			case "target_mount":
				bad.Target.MountID = model.MountID(uuid.NewString())
			case "target_entry":
				bad.Target.EntryID = model.EntryID(uuid.NewString())
			}
			var input any = bad
			if field == "method" {
				input = nil
			}
			var rejected model.AITargetOwnership
			require.Error(t, m.call(limited, o.Scope.MountID, "/ai/target-owner", input, &rejected))
			require.Zero(t, rejected.Revision)
		})
	}
}

func TestAITargetOwnerHistoricalReadRequiresOriginalRuntimeAndStore(t *testing.T) {
	for _, state := range []string{"worker", "runtime_busy", "store_busy", "offline"} {
		t.Run(state, func(t *testing.T) {
			m, o, s := snapshotFixture(t)
			ctx := context.Background()
			en, err := s.ObserveEntry(ctx, store.Observation{Remote: "original.bin", Kind: model.KindFile, Token: "original-provider-object"})
			require.NoError(t, err)
			req := model.AITargetOwnershipRequest{Owner: snapshotOwnerRequest(t, o, s), Target: model.AITarget{MountID: o.Scope.MountID, EntryID: en.ID}}
			want, err := s.AITargetOwnership(ctx, req)
			require.NoError(t, err)
			workerInstance := ""
			if state == "worker" {
				spec, err := m.spec(ctx, o.Scope.MountID)
				require.NoError(t, err)
				workerInstance = uuid.NewString()
				w := &worker{manager: m, spec: spec, instance: workerInstance, services: &workerServices{store: s}, ready: true}
				closeServer, err := m.serveWorker(w)
				require.NoError(t, err)
				defer closeServer()
			} else if state != "store_busy" {
				require.NoError(t, s.Close())
			}
			if state == "runtime_busy" {
				lock, err := privateLock(m.runtimeLockPath(o.Scope.MountID))
				require.NoError(t, err)
				defer lock.Close()
				ok, err := lock.TryLock()
				require.NoError(t, err)
				require.True(t, ok)
			}
			// The caller's current config is unrelated to this historical owner.
			other, _, _, _ := fixture(t, nil)
			other.domain = m.domain
			owned, release, err := platform.AdmitHistoryProtection(ctx, m.domain, o.Scope.IdentityHash, false)
			require.NoError(t, err)
			defer release()
			limited, cancel := context.WithTimeout(owned, time.Second)
			defer cancel()
			got, err := other.resolveAITargetOwner(limited, o, req)
			if state == "runtime_busy" || state == "store_busy" {
				require.ErrorIs(t, err, ErrAITargetOwnershipUnavailable)
				require.Zero(t, got.Proof.Revision)
				return
			}
			require.NoError(t, err)
			require.Equal(t, want, got.Proof)
			require.Equal(t, state == "offline", got.Offline)
			require.Equal(t, workerInstance, got.WorkerInstance)
		})
	}
}

func targetOwnerReplyServer(t *testing.T, m *Manager, o ownership, req model.AITargetOwnershipRequest, proof model.AITargetOwnership) func() {
	t.Helper()
	instance, key := uuid.NewString(), strings.Repeat("a", 64)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in model.AITargetOwnershipRequest
		if r.Method != "POST" || r.URL.Path != "/ai/target-owner" || r.Header.Get("Authorization") != "Bearer "+key || r.Header.Get("X-DriveBridge-Instance") != instance || decodeInput(r, &in) != nil || in != req {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		raw, _ := json.Marshal(proof)
		_ = json.NewEncoder(w).Encode(envelope{InstanceID: instance, PID: os.Getpid(), MountID: o.Scope.MountID, ConfigFile: o.ConfigFile, Ready: true, Data: raw})
	}))
	require.NoError(t, os.WriteFile(filepath.Join(o.Root, "ipc.key"), []byte(key), 0600))
	require.NoError(t, atomicJSON(filepath.Join(o.Root, "ipc.json"), endpoint{SchemaVersion: 1, MountID: o.Scope.MountID, ConfigFile: o.ConfigFile, InstanceID: instance, PID: os.Getpid(), Address: server.URL, KeyRef: "ipc.key"}))
	return server.Close
}

func TestAITargetOwnerRejectsAuthenticatedMismatchedProof(t *testing.T) {
	m, o, s := snapshotFixture(t)
	ctx := context.Background()
	en, err := s.ObserveEntry(ctx, store.Observation{Remote: "original.bin", Kind: model.KindFile, Token: "original-provider-object"})
	require.NoError(t, err)
	req := model.AITargetOwnershipRequest{Owner: snapshotOwnerRequest(t, o, s), Target: model.AITarget{MountID: o.Scope.MountID, EntryID: en.ID}}
	want, err := s.AITargetOwnership(ctx, req)
	require.NoError(t, err)
	require.NoError(t, s.Close())
	for _, fault := range []string{"schema", "profile", "entry", "original", "identity", "root", "scope", "source", "instance", "revision", "fence", "kind", "operation", "resource"} {
		t.Run(fault, func(t *testing.T) {
			bad := want
			switch fault {
			case "schema":
				bad.SchemaVersion = 9
			case "profile":
				bad.Target.ProfileID = model.ProfileID(uuid.NewString())
			case "entry":
				bad.Target.EntryID = model.EntryID(uuid.NewString())
			case "original":
				bad.OriginalTarget.DiagnosticCycle = "other-cycle"
			case "identity":
				bad.IdentityHash = "different-account"
			case "root":
				bad.Root = filepath.Dir(o.Root)
			case "scope":
				bad.ScopeHash = "different-scope"
			case "source":
				bad.Source = uuid.NewString()
			case "instance":
				bad.Instance = ""
			case "revision":
				bad.Revision = 0
			case "fence":
				bad.Fence = uuid.NewString()
			case "kind":
				bad.Kind = model.KindFolder
			case "operation":
				bad.OperationKind = "mkdir"
			case "resource":
				bad.ResourceHash = "not-a-resource-identity"
			}
			closeServer := targetOwnerReplyServer(t, m, o, req, bad)
			defer closeServer()
			got, err := m.resolveAITargetOwner(ctx, o, req)
			require.ErrorIs(t, err, ErrAITargetOwnershipUnavailable, "an authenticated envelope is insufficient for a mismatched target/owner proof")
			require.Zero(t, got.Proof.Revision)
		})
	}
}

func TestAITargetOwnerRejectsInventedFileFactsForEntrylessNamespace(t *testing.T) {
	m, o, s := snapshotFixture(t)
	ctx := context.Background()
	op, err := s.PrepareNamespace(ctx, model.NamespaceOp{Kind: "mkdir", Dst: "new-folder"})
	require.NoError(t, err)
	req := model.AITargetOwnershipRequest{Owner: snapshotOwnerRequest(t, o, s), Target: model.AITarget{MountID: o.Scope.MountID, NamespaceID: op.ID}}
	proof, err := s.AITargetOwnership(ctx, req)
	require.NoError(t, err)
	require.NoError(t, s.Close())
	proof.Kind, proof.ResourceHash, proof.Generation = model.KindFile, strings.Repeat("b", 64), 1
	closeServer := targetOwnerReplyServer(t, m, o, req, proof)
	defer closeServer()
	got, err := m.resolveAITargetOwner(ctx, o, req)
	require.ErrorIs(t, err, ErrAITargetOwnershipUnavailable)
	require.Zero(t, got.Proof.Revision)
}

func TestAITargetOwnerEntrylessNamespaceRetainsItsOriginalOperation(t *testing.T) {
	for _, mode := range []string{"worker", "offline"} {
		t.Run(mode, func(t *testing.T) {
			m, o, s := snapshotFixture(t)
			ctx := context.Background()
			op, err := s.PrepareNamespace(ctx, model.NamespaceOp{Kind: "mkdir", Dst: "new-folder"})
			require.NoError(t, err)
			req := model.AITargetOwnershipRequest{Owner: snapshotOwnerRequest(t, o, s), Target: model.AITarget{MountID: o.Scope.MountID, NamespaceID: op.ID, DiagnosticCycle: "original-cycle"}}
			if mode == "worker" {
				spec, err := m.spec(ctx, o.Scope.MountID)
				require.NoError(t, err)
				w := &worker{manager: m, spec: spec, instance: uuid.NewString(), services: &workerServices{store: s}, ready: true}
				closeServer, err := m.serveWorker(w)
				require.NoError(t, err)
				defer closeServer()
			} else {
				require.NoError(t, s.Close())
			}
			got, err := m.resolveAITargetOwner(ctx, o, req)
			require.NoError(t, err)
			require.Equal(t, req.Target, got.Proof.OriginalTarget)
			require.Equal(t, "namespace_op", got.Proof.Target.Type)
			require.Equal(t, "mkdir", got.Proof.OperationKind)
			require.Equal(t, o.Scope.ProfileID, got.Proof.Target.ProfileID)
			require.Empty(t, got.Proof.Target.EntryID)
			require.Empty(t, got.Proof.Kind)
			require.Empty(t, got.Proof.ResourceHash)
		})
	}
}
