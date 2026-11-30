package store

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

type legacyAIGCFixture struct {
	SourceCommit     string               `json:"source_commit"`
	OriginalValidate string               `json:"original_validate"`
	Scope            Scope                `json:"scope"`
	Receipt          model.AIApplyReceipt `json:"receipt"`
	OriginalJobID    model.JobID          `json:"original_job_id"`
	OriginalInput    model.BlobID         `json:"original_input"`
	Files            map[string]string    `json:"files"`
}

func TestLegacyAIQuarantineRejectsOriginalProtected6Writer(t *testing.T) {
	binary := os.Getenv("DRIVEBRIDGE_TEST_OLD6_STORE_BINARY")
	if binary == "" {
		t.Skip("requires exact pre-quarantine protected6 writer")
	}
	root, original := unpackLegacyAIGC(t, "legacy_ai_gc_validation_draft_v5.zip")
	domainRoot, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	domain := filepath.Join(domainRoot, "global")
	s, err := OpenProtected(ctx, root, original.Scope, domain, Options{})
	require.NoError(t, err)
	require.NoError(t, s.ValidateForStartup(ctx))
	require.NoError(t, s.Close())
	before, err := os.ReadFile(filepath.Join(root, "store.db"))
	require.NoError(t, err)
	raw, err := json.Marshal(map[string]any{"Root": root, "Scope": original.Scope, "Domain": domain, "Result": filepath.Join(domainRoot, "old6-result.json")})
	require.NoError(t, err)
	file := filepath.Join(domainRoot, "case.json")
	require.NoError(t, os.WriteFile(file, raw, 0600))
	limited, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	command := exec.CommandContext(limited, binary, "-test.run=^TestMergeOldProtectedStoreQuarantineProbe$", "-test.v")
	command.Env = []string{"PATH=" + os.Getenv("PATH"), "TMPDIR=" + os.TempDir(), "DRIVEBRIDGE_TEST_OLD6_STORE_CASE=" + file, "DRIVEBRIDGE_TEST_OLD6_STORE_EXPECT=reject"}
	out, err := command.CombinedOutput()
	require.NoError(t, err, "exact old6 writer must refuse without rewriting original quarantine: %s", out)
	after, err := os.ReadFile(filepath.Join(root, "store.db"))
	require.NoError(t, err)
	require.Equal(t, before, after)
}

// These are actual f829 StageAI/Confirm/CommitPublication/GC output bytes.
// The old GC deleted the aged job and final snapshot while retaining its
// accepted receipt and trace; the original old Validate still passed.
func unpackLegacyAIGC(t *testing.T, fixtureName ...string) (string, legacyAIGCFixture) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	name := "legacy_ai_gc_v5.zip"
	if len(fixtureName) > 0 {
		name = fixtureName[0]
	}
	archive, err := zip.OpenReader(filepath.Join("testdata", name))
	require.NoError(t, err)
	defer archive.Close()
	var fixture legacyAIGCFixture
	for _, file := range archive.File {
		r, err := file.Open()
		require.NoError(t, err)
		raw, err := io.ReadAll(r)
		require.NoError(t, err)
		require.NoError(t, r.Close())
		if file.Name == "fixture.json" {
			require.NoError(t, json.Unmarshal(raw, &fixture))
			continue
		}
		require.True(t, file.Name == "store.db" || strings.HasPrefix(file.Name, "blobs/"))
		require.NotContains(t, file.Name, "..")
		path := filepath.Join(root, filepath.FromSlash(file.Name))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
		require.NoError(t, os.WriteFile(path, raw, 0600))
	}
	require.Equal(t, "f82929ca7e72558129f8fb7e6a6176fbc2f3d4ca", fixture.SourceCommit)
	require.Equal(t, "PASS", fixture.OriginalValidate)
	for path, want := range fixture.Files {
		raw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(path)))
		require.NoError(t, err)
		sum := sha256.Sum256(raw)
		require.Equal(t, want, hex.EncodeToString(sum[:]))
	}
	return root, fixture
}

func TestLegacyPrunedAISnapshotAndDraftKeepOnlyStartupAvailable(t *testing.T) {
	for _, name := range []string{"legacy_ai_gc_rule_snapshot_v5.zip", "legacy_ai_gc_validation_draft_v5.zip"} {
		t.Run(name, func(t *testing.T) {
			root, original := unpackLegacyAIGC(t, name)
			domainRoot, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			s, err := OpenProtected(ctx, root, original.Scope, filepath.Join(domainRoot, "global"), Options{})
			require.NoError(t, err, "actual original GC output must be safely adoptable")
			defer s.Close()
			require.NoError(t, s.ValidateForStartup(ctx), "available old content may mount despite sealed missing AI references")
			snapshot, err := s.HistoryProtectionSnapshot(ctx, protectionRequest(root, original.Scope))
			require.NoError(t, err)
			require.Equal(t, 2, snapshot.SchemaVersion)
			require.Empty(t, snapshot.Protection.Versions, "an incomplete source must not pretend to protect the full graph")
			require.Error(t, s.Validate(ctx), "destructive lifecycle audit remains strict even when no job is missing")
			_, err = s.CleanCacheCandidates(ctx)
			require.Error(t, err, "a partial source cannot authorize cache retirement")
			_, err = s.HistoryProtection(ctx)
			require.Error(t, err)
			unowned, err := s.PutBlob(ctx, strings.NewReader("preserve all available bytes until references are reconciled"))
			require.NoError(t, err)
			_, err = s.GC(ctx, GCOptions{Now: time.Now().Add(400 * 24 * time.Hour)})
			require.Error(t, err)
			require.Equal(t, "preserve all available bytes until references are reconciled", read(t, s, unowned))
			en, err := s.EnsureEntry(ctx, "new-ordinary.bin", model.KindFile)
			require.NoError(t, err)
			_, _, err = s.Stage(ctx, en.ID, nil, strings.NewReader("new ordinary content"))
			require.NoError(t, err)
			require.NoError(t, s.ValidateForStartup(ctx))
		})
	}
}

func TestLegacyAIQuarantineOfflineReadAndBackupPreserveIncompleteProof(t *testing.T) {
	root, original := unpackLegacyAIGC(t, "legacy_ai_gc_validation_draft_v5.zip")
	domainRoot, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	domain := filepath.Join(domainRoot, "global")
	s, err := OpenProtected(ctx, root, original.Scope, domain, Options{})
	require.NoError(t, err)
	defer s.Close()
	proof, err := s.HistoryProtectionSnapshot(ctx, protectionRequest(root, original.Scope))
	require.NoError(t, err)
	copyDir := filepath.Join(domainRoot, "independent-backup")
	_, err = s.BackupAIUpgrade(ctx, copyDir)
	require.NoError(t, err, "a standalone backup must retain the original quarantine anchor")
	require.NoError(t, s.Close())
	request := protectionRequest(root, original.Scope)
	request.ExpectedSource = proof.Protection.Source
	before, err := os.ReadFile(filepath.Join(root, "store.db"))
	require.NoError(t, err)
	offline, err := ReadHistoryProtectionSnapshot(ctx, root, original.Scope, request)
	require.NoError(t, err)
	require.Equal(t, 2, offline.SchemaVersion)
	require.Equal(t, proof.Protection.Source, offline.Protection.Source)
	after, err := os.ReadFile(filepath.Join(root, "store.db"))
	require.NoError(t, err)
	require.Equal(t, before, after, "offline observation must not rewrite the source")
	restored, err := OpenProtected(ctx, copyDir, original.Scope, domain, Options{})
	require.NoError(t, err)
	defer restored.Close()
	require.NoError(t, restored.ValidateForStartup(ctx))
	_, err = restored.HistoryProtection(ctx)
	require.Error(t, err, "copying a source is not proof that lost references were repaired")
}

func TestLegacyPrunedAIJobAllowsMountWithoutInventingCompletion(t *testing.T) {
	root, original := unpackLegacyAIGC(t)
	domainRoot, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	domain := filepath.Join(domainRoot, "global")
	s, err := OpenProtected(ctx, root, original.Scope, domain, Options{})
	require.NoError(t, err, "valid original GC output must remain mountable")
	defer s.Close()
	require.NoError(t, s.ValidateForStartup(ctx), "available original bytes must remain usable")
	got, err := s.AIReceipt(ctx, original.Receipt.RequestID)
	require.NoError(t, err)
	require.Equal(t, original.Receipt, got)
	_, err = s.Job(ctx, original.Receipt.JobID)
	require.ErrorIs(t, err, ErrNotFound, "migration cannot recreate an unknown original job")
	require.Equal(t, "original local input", read(t, s, original.OriginalInput))
	_, err = s.HistoryProtection(ctx)
	require.Error(t, err, "an incomplete old source is not a complete maintenance proof")
	unowned, err := s.PutBlob(ctx, strings.NewReader("must survive incomplete-source GC"))
	require.NoError(t, err)
	_, err = s.GC(ctx, GCOptions{Now: time.Now().Add(400 * 24 * time.Hour)})
	require.Error(t, err, "unknown old references must block destructive maintenance")
	require.Equal(t, "must survive incomplete-source GC", read(t, s, unowned))
	require.Error(t, s.Validate(ctx), "the lifecycle removal audit must remain strict")
	observed, err := s.HistoryProtectionSnapshot(ctx, protectionRequest(root, original.Scope))
	require.NoError(t, err, "source binding may report an explicit incomplete protocol")
	require.Equal(t, 2, observed.SchemaVersion, "never expose an incomplete source as schema1")
	require.NotEmpty(t, observed.Protection.Source)
	current, err := s.Entry(ctx, original.Receipt.EntryID)
	require.NoError(t, err)
	_, _, err = s.Stage(ctx, current.ID, nil, strings.NewReader("new ordinary local save"))
	require.NoError(t, err, "quarantining old AI work must not disable ordinary saves")
	require.NoError(t, s.ValidateForStartup(ctx))
	require.NoError(t, s.Close())
	s, err = OpenProtected(ctx, root, original.Scope, domain, Options{})
	require.NoError(t, err)
	defer s.Close()
	require.NoError(t, s.ValidateForStartup(ctx))
	got, err = s.AIReceipt(ctx, original.Receipt.RequestID)
	require.NoError(t, err)
	require.Equal(t, original.Receipt, got)
	_, err = s.Job(ctx, original.Receipt.JobID)
	require.ErrorIs(t, err, ErrNotFound)
}

func TestLegacyAIQuarantineNeverCoversNewOrChangedMissingReferences(t *testing.T) {
	for _, scenario := range []string{"new_missing_job", "new_missing_snapshot", "new_missing_blob", "changed_original_receipt", "forged_seal", "removed_seal", "lower_floor"} {
		t.Run(scenario, func(t *testing.T) {
			root, original := unpackLegacyAIGC(t)
			domainRoot, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			domain := filepath.Join(domainRoot, "global")
			s, err := OpenProtected(ctx, root, original.Scope, domain, Options{})
			require.NoError(t, err)
			defer s.Close()
			require.NoError(t, s.ValidateForStartup(ctx))
			if scenario == "new_missing_snapshot" {
				en := bind(t, s, entry(t, s, "new-observation.bin"), "new-observation-resource")
				_, sn := aiReferenceObservation(t, s, original.Scope, en)
				require.NoError(t, s.ValidateForStartup(ctx))
				require.NoError(t, s.db.Update(func(tx *bolt.Tx) error { return tx.Bucket([]byte("snapshots")).Delete([]byte(sn.ID)) }))
			}
			if scenario == "new_missing_job" || scenario == "new_missing_blob" || scenario == "forged_seal" {
				current, err := s.Entry(ctx, original.Receipt.EntryID)
				require.NoError(t, err)
				current, job, err := s.Stage(ctx, current.ID, nil, strings.NewReader("new protected work"))
				require.NoError(t, err)
				old, err := s.AIValidation(ctx, original.Receipt.ValidationID)
				require.NoError(t, err)
				v := model.AIValidation{ID: uuid.NewString(), Valid: true, Desired: current.Local, CandidateHash: string(current.Local), ExpiresAt: time.Now().Add(time.Hour), Expected: model.AIExpected{Target: model.AITarget{EntryID: current.ID, JobID: job.ID}, Bundle: old.Expected.Bundle}}
				require.NoError(t, s.SaveAIValidation(ctx, v))
				require.NoError(t, s.ValidateForStartup(ctx))
				if scenario == "new_missing_blob" {
					require.NoError(t, os.Remove(s.blobPath(current.Local)))
				} else {
					require.NoError(t, s.db.Update(func(tx *bolt.Tx) error { return tx.Bucket([]byte("jobs")).Delete([]byte(job.ID)) }))
				}
			}
			require.NoError(t, s.db.Update(func(tx *bolt.Tx) error {
				if scenario == "lower_floor" {
					return tx.Bucket([]byte("meta")).Put([]byte("schema_version"), []byte("6"))
				}
				if scenario == "changed_original_receipt" {
					r := original.Receipt
					r.Generation++
					return put(tx, "ai_receipts", r.RequestID, r)
				}
				if scenario == "forged_seal" || scenario == "removed_seal" {
					var record protectionUpgradeRecord
					if err := get(tx, "meta", "history_protection_upgrade", &record); err != nil {
						return err
					}
					record.LegacyAIReferencesSHA256 = ""
					if scenario == "forged_seal" {
						refs, err := legacyAIReferenceAuditTx(ctx, tx, s.dir)
						if err != nil {
							return err
						}
						record.LegacyAIReferencesSHA256 = legacyAIReferencesHash(refs)
					}
					return put(tx, "meta", "history_protection_upgrade", record)
				}
				return nil
			}))
			require.Error(t, s.ValidateForStartup(ctx))
			_, err = s.HistoryProtectionSnapshot(ctx, protectionRequest(root, original.Scope))
			require.Error(t, err)
			if scenario == "forged_seal" || scenario == "removed_seal" || scenario == "lower_floor" {
				require.NoError(t, s.Close())
				before, err := os.ReadFile(filepath.Join(root, "store.db"))
				require.NoError(t, err)
				reopened, err := OpenProtected(ctx, root, original.Scope, domain, Options{})
				if reopened != nil {
					reopened.Close()
				}
				require.Error(t, err, "original independent backup must reject a forged baseline")
				after, err := os.ReadFile(filepath.Join(root, "store.db"))
				require.NoError(t, err)
				require.Equal(t, before, after)
			}
		})
	}
}

func TestLegacyAIQuarantineDoesNotHidePresentBlobCorruption(t *testing.T) {
	root, original := unpackLegacyAIGC(t)
	db, err := bolt.Open(filepath.Join(root, "store.db"), 0600, &bolt.Options{ReadOnly: true})
	require.NoError(t, err)
	var validation model.AIValidation
	require.NoError(t, db.View(func(tx *bolt.Tx) error { return get(tx, "ai_validations", original.Receipt.ValidationID, &validation) }))
	require.NoError(t, db.Close())
	path := (&Store{dir: root}).blobPath(model.BlobID(validation.Expected.Bundle.ID))
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, []byte(strings.Repeat("x", len(raw))), 0600))
	domainRoot, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	s, err := OpenProtected(ctx, root, original.Scope, filepath.Join(domainRoot, "global"), Options{})
	if err == nil {
		defer s.Close()
		require.Error(t, s.ValidateForStartup(ctx), "only original absence can be quarantined; present checksum corruption must refuse startup")
	}
}
