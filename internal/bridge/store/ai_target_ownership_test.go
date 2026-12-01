package store

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

func TestAITargetOwnershipReadsOriginalFileAndDirectoryWithoutAdmission(t *testing.T) {
	for _, kind := range []model.Kind{model.KindFile, model.KindDocx, model.KindFolder} {
		t.Run(string(kind), func(t *testing.T) {
			s, dir, sc, domain := protectionFixture(t)
			en, err := s.ObserveEntry(ctx, Observation{Remote: "original-object", Kind: kind, Token: "original-provider-identity"})
			require.NoError(t, err)
			owner := protectionRequest(dir, sc)
			before, err := s.HistoryProtectionSnapshot(ctx, owner)
			require.NoError(t, err)
			owner.ExpectedSource, owner.ExpectedInstance = before.Protection.Source, before.Instance
			original := model.AITarget{MountID: sc.MountID, EntryID: en.ID, DiagnosticCycle: "original-diagnostic"}
			req := model.AITargetOwnershipRequest{Owner: owner, Target: original}
			owned, release, err := platform.AdmitHistoryProtection(ctx, domain, sc.IdentityHash, false)
			require.NoError(t, err)
			defer release()
			limited, cancel := context.WithTimeout(owned, time.Second)
			defer cancel()
			proof, err := s.AITargetOwnership(limited, req)
			require.NoError(t, err)
			require.Equal(t, original, proof.OriginalTarget, "old target must remain available byte-semantically, not silently rewritten")
			want := original
			want.ProfileID, want.Type = sc.ProfileID, "file_entry"
			if kind == model.KindFolder {
				want.Type = "directory_entry"
			}
			require.Equal(t, want, proof.Target)
			require.Equal(t, sc.IdentityHash, proof.IdentityHash)
			require.Equal(t, before.Protection.Source, proof.Source)
			require.Equal(t, before.Instance, proof.Instance)
			require.Equal(t, before.Revision, proof.Revision)
			require.Equal(t, owner.Fence, proof.Fence)
			require.Equal(t, dir, proof.Root)
			require.Equal(t, owner.ScopeHash, proof.ScopeHash)
			require.Equal(t, kind, proof.Kind)
			require.Equal(t, en.Generation, proof.Generation)
			require.Len(t, proof.ResourceHash, 64)
			after, err := s.HistoryProtectionSnapshot(limited, owner)
			require.NoError(t, err)
			require.Equal(t, before, after, "ownership lookup cannot rebind, rotate, migrate, charge or manufacture completion")
		})
	}
}

func TestAITargetOwnershipRefusesDamagedOriginalProtocolSeal(t *testing.T) {
	for _, fault := range []string{"floor", "scope", "instance", "upgrade"} {
		t.Run(fault, func(t *testing.T) {
			s, dir, sc, _ := protectionFixture(t)
			en := entry(t, s, "original.txt")
			owner := protectionRequest(dir, sc)
			before, err := s.HistoryProtectionSnapshot(ctx, owner)
			require.NoError(t, err)
			owner.ExpectedSource = before.Protection.Source
			require.NoError(t, s.db.Update(func(tx *bolt.Tx) error {
				switch fault {
				case "floor":
					return tx.Bucket([]byte("meta")).Put([]byte("schema_version"), []byte("5"))
				case "scope":
					foreign := sc
					foreign.IdentityHash = "unrelated-original-account"
					return put(tx, "meta", "scope", foreign)
				case "instance":
					return tx.Bucket([]byte("meta")).Put([]byte("history_protection_instance"), []byte(uuid.NewString()))
				default:
					return tx.Bucket([]byte("meta")).Delete([]byte("history_protection_upgrade"))
				}
			}))
			proof, err := s.AITargetOwnership(ctx, model.AITargetOwnershipRequest{Owner: owner, Target: model.AITarget{MountID: sc.MountID, EntryID: en.ID}})
			require.Error(t, err, "a familiar entry cannot hide damaged source ownership")
			require.Zero(t, proof.Revision)
		})
	}
}

func TestAITargetOwnershipRejectsForeignAndMissingOriginalFacts(t *testing.T) {
	s, dir, sc, _ := protectionFixture(t)
	en := entry(t, s, "original.txt")
	_, job := stage(t, s, en, "original pending content")
	other := entry(t, s, "different.txt")
	_, otherJob := stage(t, s, other, "different pending content")
	owner := protectionRequest(dir, sc)
	before, err := s.HistoryProtectionSnapshot(ctx, owner)
	require.NoError(t, err)
	owner.ExpectedSource, owner.ExpectedInstance = before.Protection.Source, before.Instance
	original := model.AITarget{MountID: sc.MountID, EntryID: en.ID, JobID: job.ID}
	for _, fault := range []string{"profile", "mount", "type", "missing_entry", "foreign_job", "missing_job", "missing_conflict", "namespace_mixed", "repository_mixed", "identity", "root", "scope", "source", "instance", "missing_source", "missing_fence"} {
		t.Run(fault, func(t *testing.T) {
			req := model.AITargetOwnershipRequest{Owner: owner, Target: original}
			switch fault {
			case "profile":
				req.Target.ProfileID = model.ProfileID(uuid.NewString())
			case "mount":
				req.Target.MountID = model.MountID(uuid.NewString())
			case "type":
				req.Target.Type = "directory_entry"
			case "missing_entry":
				req.Target.EntryID = model.EntryID(uuid.NewString())
			case "foreign_job":
				req.Target.JobID = otherJob.ID
			case "missing_job":
				req.Target.JobID = model.JobID(uuid.NewString())
			case "missing_conflict":
				req.Target.ConflictID = model.ConflictID(uuid.NewString())
			case "namespace_mixed":
				req.Target.NamespaceID = uuid.NewString()
			case "repository_mixed":
				req.Target.RepositoryID = "account-history"
			case "identity":
				req.Owner.IdentityHash = "different-verified-account"
			case "root":
				req.Owner.Root = filepath.Dir(dir)
			case "scope":
				req.Owner.ScopeHash = strings.Repeat("b", 64)
			case "source":
				req.Owner.ExpectedSource = uuid.NewString()
			case "instance":
				req.Owner.ExpectedInstance = uuid.NewString()
			case "missing_source":
				req.Owner.ExpectedSource = ""
			case "missing_fence":
				req.Owner.Fence = ""
			}
			proof, err := s.AITargetOwnership(ctx, req)
			require.Error(t, err, "an absent or unrelated original fact must not bind an AI task")
			require.Zero(t, proof.Revision)
		})
	}
	after, err := s.HistoryProtectionSnapshot(ctx, owner)
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestAITargetOwnershipOfflineReadsRequireOriginalOwnerAndPreserveAllBytes(t *testing.T) {
	s, dir, sc, domain := protectionFixture(t)
	en := entry(t, s, "original.txt")
	_, job := stage(t, s, en, "original pending body")
	owner := protectionRequest(dir, sc)
	before, err := s.HistoryProtectionSnapshot(ctx, owner)
	require.NoError(t, err)
	owner.ExpectedSource, owner.ExpectedInstance = before.Protection.Source, before.Instance
	req := model.AITargetOwnershipRequest{Owner: owner, Target: model.AITarget{MountID: sc.MountID, EntryID: en.ID, JobID: job.ID}}
	want, err := s.AITargetOwnership(ctx, req)
	require.NoError(t, err)
	_, err = ReadAITargetOwnership(ctx, dir, sc, req)
	require.ErrorIs(t, err, ErrLocked, "an unreachable live writer never grants offline database access")
	require.NoError(t, s.Close())
	disk := protectionDiskState(t, dir)
	owned, release, err := platform.AdmitHistoryProtection(ctx, domain, sc.IdentityHash, false)
	require.NoError(t, err)
	defer release()
	limited, cancel := context.WithTimeout(owned, time.Second)
	defer cancel()
	got, err := ReadAITargetOwnership(limited, dir, sc, req)
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.Equal(t, disk, protectionDiskState(t, dir), "offline adoption evidence cannot recover jobs, rebind, change mtime or rotate the original owner")
}

func TestAITargetOwnershipOfflineMissingRootDoesNotInitialize(t *testing.T) {
	_, originalDir, sc, _ := protectionFixture(t)
	dir := filepath.Join(filepath.Dir(originalDir), "missing-original-root")
	owner := protectionRequest(dir, sc)
	owner.ExpectedSource = uuid.NewString()
	req := model.AITargetOwnershipRequest{Owner: owner, Target: model.AITarget{MountID: sc.MountID, EntryID: model.EntryID(uuid.NewString())}}
	before := protectionDiskState(t, dir)
	proof, err := ReadAITargetOwnership(ctx, dir, sc, req)
	require.Error(t, err)
	require.Zero(t, proof.Revision)
	require.Equal(t, before, protectionDiskState(t, dir))
}

func TestAITargetOwnershipNamespaceUsesActualOriginalJournal(t *testing.T) {
	for _, kind := range []string{"rename", "mkdir"} {
		t.Run(kind, func(t *testing.T) {
			s, dir, sc, _ := protectionFixture(t)
			target := model.AITarget{MountID: sc.MountID, DiagnosticCycle: "original-namespace-cycle"}
			op := model.NamespaceOp{Kind: kind, Dst: "new-object"}
			if kind == "rename" {
				en, err := s.ObserveEntry(ctx, Observation{Remote: "original.bin", Kind: model.KindFile, Token: "original-provider-object"})
				require.NoError(t, err)
				op.Src, target.EntryID = "original.bin", en.ID
			}
			op, err := s.PrepareNamespace(ctx, op)
			require.NoError(t, err)
			target.NamespaceID = op.ID
			owner := protectionRequest(dir, sc)
			before, err := s.HistoryProtectionSnapshot(ctx, owner)
			require.NoError(t, err)
			owner.ExpectedSource = before.Protection.Source
			proof, err := s.AITargetOwnership(ctx, model.AITargetOwnershipRequest{Owner: owner, Target: target})
			require.NoError(t, err)
			require.Equal(t, target, proof.OriginalTarget)
			want := target
			want.Type, want.ProfileID = "namespace_op", sc.ProfileID
			require.Equal(t, want, proof.Target)
			require.Equal(t, kind, proof.OperationKind)
			if kind == "mkdir" {
				require.Empty(t, proof.Target.EntryID, "a namespace operation must not acquire a fabricated file target")
				require.Empty(t, proof.ResourceHash)
			}
			after, err := s.HistoryProtectionSnapshot(ctx, owner)
			require.NoError(t, err)
			require.Equal(t, before, after)
		})
	}
}

func TestAITargetOwnershipCommittedMkdirBindsOnlyOriginalResult(t *testing.T) {
	s, dir, sc, _ := protectionFixture(t)
	op, err := s.PrepareNamespace(ctx, model.NamespaceOp{Kind: "mkdir", Dst: "new-folder"})
	require.NoError(t, err)
	_, err = s.SealNamespace(ctx, op.ID)
	require.NoError(t, err)
	folder, err := s.CommitNamespace(ctx, op.ID)
	require.NoError(t, err)
	require.NoError(t, s.FinishNamespace(ctx, op.ID))
	require.NoError(t, s.BeginNamespaceDispatch(ctx, op.ID, "create_folder"))
	require.NoError(t, s.BindNamespaceFolder(ctx, op.ID, "original-created-provider-folder"))
	require.NoError(t, s.ConfirmNamespaceStep(ctx, op.ID, "create_folder"))
	other, err := s.ObserveEntry(ctx, Observation{Remote: "other-folder", Kind: model.KindFolder, Token: "unrelated-provider-folder"})
	require.NoError(t, err)
	owner := protectionRequest(dir, sc)
	before, err := s.HistoryProtectionSnapshot(ctx, owner)
	require.NoError(t, err)
	owner.ExpectedSource = before.Protection.Source
	target := model.AITarget{MountID: sc.MountID, EntryID: folder.ID, NamespaceID: op.ID}
	proof, err := s.AITargetOwnership(ctx, model.AITargetOwnershipRequest{Owner: owner, Target: target})
	require.NoError(t, err, "committed mkdir has ResultID, not Before")
	require.Equal(t, target, proof.OriginalTarget)
	require.Equal(t, folder.ID, proof.Target.EntryID)
	require.Equal(t, "namespace_op", proof.Target.Type)
	require.Equal(t, "mkdir", proof.OperationKind)
	require.Equal(t, model.KindFolder, proof.Kind)
	require.Equal(t, folder.Generation, proof.Generation)
	require.Len(t, proof.ResourceHash, 64)
	target.EntryID = other.ID
	_, err = s.AITargetOwnership(ctx, model.AITargetOwnershipRequest{Owner: owner, Target: target})
	require.Error(t, err, "another live folder cannot replace original ResultID")
	after, err := s.HistoryProtectionSnapshot(ctx, owner)
	require.NoError(t, err)
	require.Equal(t, before, after, "target lookup cannot mutate the original source")
}

func TestAITargetOwnershipResourceIdentitySurvivesLocalIDsWithoutLeakingProviderToken(t *testing.T) {
	var original model.AITargetOwnership
	for _, variation := range []string{"original", "new_local_ids", "different_account", "different_object", "uncreated_object"} {
		t.Run(variation, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			scope := testScope()
			if variation == "different_account" {
				scope.IdentityHash = "another-verified-account"
			}
			s, err := OpenProtected(ctx, filepath.Join(root, "mount"), scope, filepath.Join(root, "domain"), Options{})
			require.NoError(t, err)
			defer s.Close()
			token := "provider-token-must-not-be-published-in-proof"
			if variation == "different_object" {
				token = "different-provider-token"
			}
			if variation == "uncreated_object" {
				token = ""
			}
			en, err := s.ObserveEntry(ctx, Observation{Remote: "same-name.bin", Kind: model.KindFile, Token: token})
			require.NoError(t, err)
			owner := protectionRequest(s.dir, scope)
			history, err := s.HistoryProtectionSnapshot(ctx, owner)
			require.NoError(t, err)
			owner.ExpectedSource = history.Protection.Source
			proof, err := s.AITargetOwnership(ctx, model.AITargetOwnershipRequest{Owner: owner, Target: model.AITarget{MountID: scope.MountID, EntryID: en.ID}})
			require.NoError(t, err)
			raw, err := json.Marshal(proof)
			require.NoError(t, err)
			require.NotContains(t, string(raw), "provider-token")
			switch variation {
			case "original":
				original = proof
			case "new_local_ids":
				require.NotEqual(t, original.Source, proof.Source)
				require.NotEqual(t, original.Target.EntryID, proof.Target.EntryID)
				require.NotEqual(t, original.Target.ProfileID, proof.Target.ProfileID)
				require.Equal(t, original.ResourceHash, proof.ResourceHash)
			case "uncreated_object":
				require.Empty(t, proof.ResourceHash, "no cloud object identity may be invented before creation")
			default:
				require.NotEqual(t, original.ResourceHash, proof.ResourceHash)
			}
		})
	}
}
