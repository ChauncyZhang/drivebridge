package store

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

// Catches resolving a mkdir by name, accepting a replaced ResultID, or
// admitting an entry which no longer belongs to the original scope/path.
func TestAINamespaceMkdirRejectsUnrelatedOrDamagedResult(t *testing.T) {
	for _, fault := range []string{"target_entry", "target_profile", "target_mount", "target_type", "job", "conflict", "repository", "missing_result", "missing_entry", "wrong_kind", "wrong_path", "entry_profile", "entry_mount", "tombstone", "journal_id"} {
		t.Run(fault, func(t *testing.T) {
			s, _, sc := openTest(t)
			op, err := s.PrepareNamespace(ctx, model.NamespaceOp{Kind: "mkdir", Dst: "original-folder"})
			require.NoError(t, err)
			_, err = s.SealNamespace(ctx, op.ID)
			require.NoError(t, err)
			folder, err := s.CommitNamespace(ctx, op.ID)
			require.NoError(t, err)
			require.NoError(t, s.FinishNamespace(ctx, op.ID))
			target := model.AITarget{MountID: sc.MountID, EntryID: folder.ID, NamespaceID: op.ID}
			require.NoError(t, s.db.Update(func(tx *bolt.Tx) error {
				rawPut := func(bucket, key string, value any) error {
					raw, err := json.Marshal(value)
					if err != nil {
						return err
					}
					return tx.Bucket([]byte(bucket)).Put([]byte(key), raw)
				}
				switch fault {
				case "target_entry":
					target.EntryID = model.EntryID(uuid.NewString())
				case "target_profile":
					target.ProfileID = model.ProfileID(uuid.NewString())
				case "target_mount":
					target.MountID = model.MountID(uuid.NewString())
				case "target_type":
					target.Type = "file_entry"
				case "job":
					target.JobID = model.JobID(uuid.NewString())
				case "conflict":
					target.ConflictID = model.ConflictID(uuid.NewString())
				case "repository":
					target.RepositoryID = "different-store"
				case "missing_result", "journal_id":
					var r namespaceRecord
					if err := get(tx, "namespace", op.ID, &r); err != nil {
						return err
					}
					if fault == "missing_result" {
						r.Op.ResultID = ""
					} else {
						r.Op.ID = uuid.NewString()
					}
					return rawPut("namespace", op.ID, r)
				case "missing_entry":
					return tx.Bucket([]byte("entries")).Delete([]byte(folder.ID))
				case "wrong_kind", "wrong_path", "entry_profile", "entry_mount":
					if fault == "wrong_kind" {
						folder.Kind = model.KindFile
					}
					if fault == "wrong_path" {
						folder.Remote = "replacement-folder"
					}
					if fault == "entry_profile" {
						folder.ProfileID = model.ProfileID(uuid.NewString())
					}
					if fault == "entry_mount" {
						folder.MountID = model.MountID(uuid.NewString())
					}
					return rawPut("entries", string(folder.ID), folder)
				case "tombstone":
					var m Metadata
					if err := get(tx, "metadata", string(folder.ID), &m); err != nil {
						return err
					}
					m.Tombstone = true
					return rawPut("metadata", string(folder.ID), m)
				}
				return nil
			}))
			before, err := s.NamespaceJournal(ctx, op.ID)
			require.NoError(t, err)
			_, _, err = s.AINamespaceContext(ctx, target)
			require.Error(t, err)
			switch fault {
			case "missing_result", "missing_entry", "wrong_kind", "wrong_path", "entry_profile", "entry_mount", "tombstone", "journal_id":
				_, err = s.NamespaceCreateParent(ctx, op.ID)
				require.Error(t, err, "invalid original result cannot acquire a creation-parent capability")
			}
			after, err := s.NamespaceJournal(ctx, op.ID)
			require.NoError(t, err)
			require.Equal(t, before, after, "failed resolution cannot repair or acknowledge original work")
		})
	}
}

func TestAIMkdirLegacyFailureResolvesWithoutRewritingOriginalTarget(t *testing.T) {
	s, _, scope := openTest(t)
	op, err := s.PrepareNamespace(ctx, model.NamespaceOp{Kind: "mkdir", Dst: "new-folder"})
	require.NoError(t, err)
	_, err = s.SealNamespace(ctx, op.ID)
	require.NoError(t, err)
	_, err = s.CommitNamespace(ctx, op.ID)
	require.NoError(t, err)
	require.NoError(t, s.FinishNamespace(ctx, op.ID))
	require.NoError(t, s.BeginNamespaceDispatch(ctx, op.ID, "create_folder"))
	require.NoError(t, s.BindNamespaceFolder(ctx, op.ID, "original-created-folder"))
	require.NoError(t, s.ConfirmNamespaceStep(ctx, op.ID, "create_folder"))
	require.NoError(t, s.BeginNamespaceDispatch(ctx, op.ID, "rename"))
	require.NoError(t, s.RecordNamespaceOnlineFailure(ctx, op.ID, model.OnlineFailure{ID: "original", Cause: "request_timeout", Outcome: "dispatched_unconfirmed", At: time.Now()}))
	items, _ := allAIFailures(t, s, scope.MountID, 100)
	require.Len(t, items, 1)
	legacy := items[0]
	legacy.Target.EntryID, legacy.Generation = "", 0
	_, err = s.AIFailureResolution(ctx, legacy)
	require.Error(t, err)
	require.NoError(t, s.ConfirmNamespaceStep(ctx, op.ID, "rename"))
	require.NoError(t, s.AcknowledgeNamespaceAction(ctx, op.ID))
	proof, err := s.AIFailureResolution(ctx, legacy)
	require.NoError(t, err, "old namespace-only evidence can use its immutable original ResultID")
	require.Equal(t, legacy, proof.Failure, "completion cannot rewrite old evidence, owner aliases or generation")
	require.Equal(t, "namespace_confirmation", proof.Kind)
}

func TestAIMkdirUnavailableResultDoesNotBlockUnrelatedFailureInventory(t *testing.T) {
	s, _, scope := openTest(t)
	op, err := s.PrepareNamespace(ctx, model.NamespaceOp{Kind: "mkdir", Dst: "new-folder"})
	require.NoError(t, err)
	_, err = s.SealNamespace(ctx, op.ID)
	require.NoError(t, err)
	folder, err := s.CommitNamespace(ctx, op.ID)
	require.NoError(t, err)
	require.NoError(t, s.FinishNamespace(ctx, op.ID))
	require.NoError(t, s.RecordNamespaceOnlineFailure(ctx, op.ID, model.OnlineFailure{ID: "original", Cause: "connection_error", Outcome: "not_dispatched", At: time.Now()}))
	other, err := s.ObserveEntry(ctx, Observation{Remote: "unrelated-folder", Kind: model.KindFolder, Token: "unrelated-token"})
	require.NoError(t, err)
	failure := directoryFailure("unrelated")
	require.NoError(t, s.RecordDirectoryOnline(ctx, other, &failure))
	require.NoError(t, s.db.Update(func(tx *bolt.Tx) error { return tx.Bucket([]byte("entries")).Delete([]byte(folder.ID)) }))
	items, _ := allAIFailures(t, s, scope.MountID, 100)
	foundNamespace, foundOther := false, false
	for _, f := range items {
		if f.Target.NamespaceID == op.ID {
			foundNamespace = true
		}
		if f.Target.EntryID == other.ID {
			foundOther = true
		}
	}
	require.True(t, foundNamespace, "unavailable original outcome cannot disappear as success")
	require.True(t, foundOther, "one unavailable namespace result cannot poison the whole account scan")
}

func TestNamespaceCreateParentLegacyHistoryKeepsOriginalUncreatedParent(t *testing.T) {
	s, _, _ := openTest(t)
	finish := func(op model.NamespaceOp) (model.NamespaceOp, model.Entry) {
		t.Helper()
		op, err := s.PrepareNamespace(ctx, op)
		require.NoError(t, err)
		_, err = s.SealNamespace(ctx, op.ID)
		require.NoError(t, err)
		en, err := s.CommitNamespace(ctx, op.ID)
		require.NoError(t, err)
		require.NoError(t, s.FinishNamespace(ctx, op.ID))
		return op, en
	}
	parentOp, parent := finish(model.NamespaceOp{Kind: "mkdir", Dst: "original-parent"})
	childOp, child := finish(model.NamespaceOp{Kind: "mkdir", Dst: "original-parent/child"})
	require.NoError(t, s.db.Update(func(tx *bolt.Tx) error {
		var r namespaceRecord
		if err := get(tx, "namespace", childOp.ID, &r); err != nil {
			return err
		}
		r.CreateParent = nil // Exact pre-upgrade journal shape.
		raw, err := json.Marshal(r)
		if err != nil {
			return err
		}
		return tx.Bucket([]byte("namespace")).Put([]byte(childOp.ID), raw)
	}))
	require.NoError(t, s.BeginNamespaceDispatch(ctx, parentOp.ID, "create_folder"))
	require.NoError(t, s.BindNamespaceFolder(ctx, parentOp.ID, "original-parent-token"))
	require.NoError(t, s.ConfirmNamespaceStep(ctx, parentOp.ID, "create_folder"))
	require.NoError(t, s.BeginNamespaceDispatch(ctx, parentOp.ID, "rename"))
	require.NoError(t, s.ConfirmNamespaceStep(ctx, parentOp.ID, "rename"))
	require.NoError(t, s.AcknowledgeNamespaceAction(ctx, parentOp.ID))
	finish(model.NamespaceOp{Kind: "rename", Src: "original-parent", Dst: "latest-parent"})
	replacement, err := s.ObserveEntry(ctx, Observation{Remote: "original-parent", Kind: model.KindFolder, Token: "replacement-parent-token"})
	require.NoError(t, err)
	require.NotEqual(t, parent.ID, replacement.ID)
	got, err := s.NamespaceCreateParent(ctx, childOp.ID)
	require.NoError(t, err)
	require.Equal(t, NamespaceDeleteParent{ID: parent.ID, Token: "original-parent-token"}, got, "today's same-name occupant cannot replace the original parent")
	require.NoError(t, s.db.Update(func(tx *bolt.Tx) error {
		bucket := tx.Bucket([]byte("history_events"))
		var remove [][]byte
		if err := bucket.ForEach(func(k, raw []byte) error {
			var ev model.HistoryEvent
			if err := json.Unmarshal(raw, &ev); err != nil {
				return err
			}
			if ev.Entry.ID == child.ID && ev.Entry.FrozenBy == childOp.ID {
				remove = append(remove, append([]byte(nil), k...))
			}
			return nil
		}); err != nil {
			return err
		}
		for _, key := range remove {
			if err := bucket.Delete(key); err != nil {
				return err
			}
		}
		return nil
	}))
	_, err = s.NamespaceCreateParent(ctx, childOp.ID)
	require.Error(t, err, "missing original provenance must not fall back to today's same-name parent")
}
