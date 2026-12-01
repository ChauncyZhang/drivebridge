package store

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/markdown"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

func TestAIProtectionRetainsOriginalValidationDraft(t *testing.T) {
	s, dir, sc, domain := protectionFixture(t)
	e := entry(t, s, "draft.md")
	c := model.Conflict{ID: model.ConflictID(uuid.NewString()), EntryID: e.ID, Generation: e.Generation, Local: e.Local, Remote: e.Local, Draft: e.Local, Reason: "same_block"}
	require.NoError(t, s.SaveConflict(ctx, c))
	require.NoError(t, s.SaveDraft(ctx, c.ID, strings.NewReader("explicit original draft")))
	conflicts, err := s.Conflicts(ctx)
	require.NoError(t, err)
	original := conflicts[0].Draft
	events, err := s.HistoryEvents(ctx, 0, 100)
	require.NoError(t, err)
	var version string
	for _, event := range events {
		if event.Bodies["draft"] == original {
			version = event.ID
		}
	}
	require.NotEmpty(t, version, "original draft must have a real capture")
	artifact, err := s.PutBlob(ctx, strings.NewReader("fixed artifact"))
	require.NoError(t, err)
	desired, err := s.PutBlob(ctx, strings.NewReader("candidate"))
	require.NoError(t, err)
	v := model.AIValidation{ID: uuid.NewString(), Valid: true, Desired: desired, CandidateHash: string(desired), Expected: model.AIExpected{Target: model.AITarget{EntryID: e.ID}, DraftEdited: true, DraftHash: string(original), Bundle: model.AIBundleRef{ID: string(artifact), CodecVersion: 1, ProjectionVersion: 2}}, ExpiresAt: time.Now().Add(72 * time.Hour)}
	require.NoError(t, s.EnsureAIUpgradeBackup(ctx))
	require.NoError(t, s.SaveAIValidation(ctx, v))
	require.NoError(t, s.SaveDraft(ctx, c.ID, strings.NewReader("new human draft")))
	acknowledgeHistory(t, s)
	protection, err := s.HistoryProtectionSnapshot(ctx, protectionRequest(dir, sc))
	require.NoError(t, err)
	require.Contains(t, protection.Protection.Versions, version, "validation still owns its original draft version")
	_, err = s.GC(ctx, GCOptions{Now: time.Now().Add(48 * time.Hour)})
	require.NoError(t, err)
	require.Equal(t, "explicit original draft", read(t, s, original))
	require.NoError(t, s.Close())
	reopened, err := OpenProtected(ctx, dir, sc, domain, Options{})
	require.NoError(t, err)
	defer reopened.Close()
	require.NoError(t, reopened.Validate(ctx))
	require.Equal(t, "explicit original draft", read(t, reopened, original))
}

func TestAIValidationRefusesMissingOriginalDraftBeforeCommit(t *testing.T) {
	s, _, _ := openTest(t)
	require.NoError(t, s.EnsureAIUpgradeBackup(ctx))
	artifact, err := s.PutBlob(ctx, strings.NewReader("artifact"))
	require.NoError(t, err)
	desired, err := s.PutBlob(ctx, strings.NewReader("candidate"))
	require.NoError(t, err)
	v := model.AIValidation{ID: uuid.NewString(), Valid: true, Desired: desired, CandidateHash: string(desired), Expected: model.AIExpected{DraftEdited: true, DraftHash: strings.Repeat("f", 64), Bundle: model.AIBundleRef{ID: string(artifact), CodecVersion: 1, ProjectionVersion: 2}}, ExpiresAt: time.Now().Add(time.Hour)}
	require.Error(t, s.SaveAIValidation(ctx, v), "acceptance must not introduce a missing original draft edge")
	_, err = s.AIValidation(ctx, v.ID)
	require.ErrorIs(t, err, ErrNotFound)
	_, err = s.AIBundle(ctx, "validation:"+v.ID)
	require.ErrorIs(t, err, ErrNotFound, "rejected validation must not leave a partial owner")
}

func aiReferenceObservation(t *testing.T, s *Store, sc Scope, en model.Entry) (model.AIRecoveryRequest, model.Snapshot) {
	t.Helper()
	r := model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: model.AIExpected{Target: model.AITarget{Type: "file_entry", MountID: sc.MountID, ProfileID: sc.ProfileID, EntryID: en.ID}, Generation: en.Generation, IdentityDigest: hashAIFailure([]any{sc, en.ID, en.Token, en.Kind}), InputHash: strings.Repeat("a", 64)}, Action: model.AIRecoveryAction{DescriptorID: "refresh_metadata", DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: en.ID}}}
	r.ActionHash = r.Digest()
	sn := fileSnapshot(t, s, en.Token, "original verified observation")
	observation, err := s.PrepareAIReadObservation(ctx, sn.ID)
	require.NoError(t, err)
	_, started, err := s.BeginAIRecovery(ctx, r, observation)
	require.NoError(t, err)
	require.True(t, started)
	_, err = s.AIRecoveryReceipt(ctx, r.ActionID)
	require.NoError(t, err)
	return r, sn
}

func TestAIProtectionRetainsJoblessObservationAfterRetentionAndRestart(t *testing.T) {
	s, dir, sc, domain := protectionFixture(t)
	en := bind(t, s, entry(t, s, "observed.bin"), "observed-resource")
	r, original := aiReferenceObservation(t, s, sc, en)
	unused := fileSnapshot(t, s, en.Token, "unowned old observation")
	for i := 0; i < MinimumSnapshots+1; i++ {
		fileSnapshot(t, s, en.Token, fmt.Sprintf("new observation %d", i))
	}
	acknowledgeHistory(t, s)
	_, err := s.GC(ctx, GCOptions{Now: time.Now().Add(400 * 24 * time.Hour)})
	require.NoError(t, err)
	_, err = s.VerifiedSnapshot(ctx, original.ID)
	require.NoError(t, err, "completed read receipt still owns actual observation")
	_, err = s.Snapshot(ctx, unused.ID)
	require.ErrorIs(t, err, ErrNotFound, "ordinary unused snapshots must still expire")
	require.NoError(t, s.Close())
	reopened, err := OpenProtected(ctx, dir, sc, domain, Options{})
	require.NoError(t, err)
	defer reopened.Close()
	require.NoError(t, reopened.Validate(ctx))
	proof, err := reopened.AIRecoveryReceipt(ctx, r.ActionID)
	require.NoError(t, err)
	require.Equal(t, r.Expected, proof.Expected)
	require.Equal(t, "original verified observation", read(t, reopened, original.FileData))
}

func TestAIProtectionRejectsDanglingObservationBeforeDeletion(t *testing.T) {
	for _, check := range []string{"validate", "snapshot", "gc"} {
		t.Run(check, func(t *testing.T) {
			s, dir, sc, _ := protectionFixture(t)
			en := bind(t, s, entry(t, s, "observed.bin"), "observed-resource")
			_, original := aiReferenceObservation(t, s, sc, en)
			unowned, err := s.PutBlob(ctx, strings.NewReader("unowned bytes must survive rejected cleanup"))
			require.NoError(t, err)
			acknowledgeHistory(t, s)
			// Fault injection: lose the authoritative snapshot record, retaining its receipt.
			require.NoError(t, s.update(ctx, func(tx *bolt.Tx) error { return tx.Bucket([]byte("snapshots")).Delete([]byte(original.ID)) }))
			switch check {
			case "validate":
				err = s.Validate(ctx)
			case "snapshot":
				_, err = s.HistoryProtectionSnapshot(ctx, protectionRequest(dir, sc))
			case "gc":
				_, err = s.GC(ctx, GCOptions{Now: time.Now().Add(400 * 24 * time.Hour)})
			}
			require.Error(t, err, "dangling AI evidence must fail closed")
			require.FileExists(t, s.blobPath(unowned))
		})
	}
}

func TestAIProtectionGCRejectsIncompleteAIInventory(t *testing.T) {
	for _, fault := range []string{"missing_pins", "zero_pin", "missing_recovery_bucket"} {
		t.Run(fault, func(t *testing.T) {
			s, _, sc, _ := protectionFixture(t)
			en := bind(t, s, entry(t, s, "observed.bin"), "resource")
			aiReferenceObservation(t, s, sc, en)
			unowned, err := s.PutBlob(ctx, strings.NewReader("cleanup must leave bytes on incomplete inventory"))
			require.NoError(t, err)
			require.NoError(t, s.update(ctx, func(tx *bolt.Tx) error {
				switch fault {
				case "missing_pins":
					return tx.DeleteBucket([]byte("ai_pins"))
				case "zero_pin":
					return put(tx, "ai_pins", "damaged-owner", model.AIBundleRef{})
				default:
					return tx.DeleteBucket([]byte("ai_recovery_receipts"))
				}
			}))
			require.NotPanics(t, func() { _, err = s.GC(ctx, GCOptions{Now: time.Now().Add(400 * 24 * time.Hour)}) })
			require.ErrorIs(t, err, ErrIntegrity)
			require.FileExists(t, s.blobPath(unowned))
		})
	}
}

func TestAIProtectionCleanEvictionRetainsJoblessObservation(t *testing.T) {
	s, _, sc := openTest(t)
	en := cleanCacheEntry(t, s, "observed.bin", "reconstructible cache")
	_, original := aiReferenceObservation(t, s, sc, en)
	ageCacheBlobs(t, s)
	acknowledgeHistory(t, s)
	ok, err := s.EvictCleanEntry(ctx, en.ID, en.Generation)
	require.NoError(t, err, "valid AI ownership must be recognized before destructive pruning")
	require.False(t, ok)
	_, err = s.VerifiedSnapshot(ctx, original.ID)
	require.NoError(t, err)
	require.NoError(t, s.Validate(ctx))
}

func aiReferenceDocSnapshot(t *testing.T, s *Store, token string, number int, bundle model.AIBundleRef) model.Snapshot {
	t.Helper()
	body := func(value string) model.BlobID {
		b, err := s.PutBlob(ctx, strings.NewReader(value))
		require.NoError(t, err)
		return b
	}
	sn, err := s.SaveSnapshot(ctx, model.Snapshot{Token: token, Revision: fmt.Sprint(number), Bundle: bundle, XML: body(fmt.Sprintf("<document><paragraph>version %d</paragraph></document>", number)), Markdown: body(fmt.Sprintf("version %d", number)), BlockMap: body(fmt.Sprintf(`{"version":%d}`, number)), DocMedia: map[string]model.BlobID{"image.png": body(fmt.Sprintf("image bytes %d", number))}})
	require.NoError(t, err)
	return sn
}

func TestAIProtectionRetainsOriginalOperationSnapshots(t *testing.T) {
	for _, kind := range []string{"original_journal", "ai_intent"} {
		t.Run(kind, func(t *testing.T) {
			s, _, sc, _ := protectionFixture(t)
			en, err := s.ObserveEntry(ctx, Observation{Remote: "journal.md", Kind: model.KindDocx, Token: "journal-resource"})
			require.NoError(t, err)
			en, job := stage(t, s, en, "original input")
			_, _, err = s.Prepare(ctx, job.ID)
			require.NoError(t, err)
			before := aiReferenceDocSnapshot(t, s, en.Token, 1, model.AIBundleRef{})
			after := aiReferenceDocSnapshot(t, s, en.Token, 2, model.AIBundleRef{})
			payload, err := json.Marshal(struct {
				Before model.SnapshotID `json:"before_snapshot"`
			}{before.ID})
			require.NoError(t, err)
			require.NoError(t, s.RecordPlan(ctx, job.ID, []model.Operation{{ID: "original-operation", Payload: payload}}, job.Local))
			result, err := json.Marshal(struct {
				After model.SnapshotID `json:"after_snapshot"`
			}{after.ID})
			require.NoError(t, err)
			require.NoError(t, s.RecordOperation(ctx, job.ID, 0, result))
			require.NoError(t, s.PauseJob(ctx, job.ID, model.StatusBlocked, "permission_denied"))
			r := model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: model.AIExpected{Target: model.AITarget{Type: "file_entry", MountID: sc.MountID, ProfileID: sc.ProfileID, EntryID: en.ID, JobID: job.ID}, Generation: en.Generation, IdentityDigest: sc.IdentityHash, InputHash: strings.Repeat("a", 64)}, Action: model.AIRecoveryAction{DescriptorID: "observe_pending_operation", DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: en.ID}}}
			r.ActionHash = r.Digest()
			if kind == "ai_intent" {
				_, _, err = s.BeginAIRecovery(ctx, r)
				require.NoError(t, err)
			}
			for i := 3; i < MinimumSnapshots+5; i++ {
				aiReferenceDocSnapshot(t, s, en.Token, i, model.AIBundleRef{})
			}
			acknowledgeHistory(t, s)
			_, err = s.GC(ctx, GCOptions{Now: time.Now().Add(400 * 24 * time.Hour)})
			require.NoError(t, err)
			for _, sn := range []model.Snapshot{before, after} {
				_, err = s.VerifiedSnapshot(ctx, sn.ID)
				require.NoError(t, err, "original journal before/after snapshots must remain available for independent verification")
			}
			if kind == "ai_intent" {
				_, err = s.PrepareAIObservedRecovery(ctx, r.ActionID)
				require.NoError(t, err)
			}
			require.NoError(t, s.Validate(ctx))
		})
	}
}

func TestAIProtectionRetainsLegacyRuleProofAfterJobWasPruned(t *testing.T) {
	s, en, job, _ := ruleRetryFixture(t)
	candidates, err := s.AIRuleRetryCandidates(ctx, 16)
	require.NoError(t, err)
	require.Len(t, candidates, 1)
	require.NoError(t, s.AcceptAIRuleRetry(ctx, candidates[0], nil))
	_, _, err = s.Prepare(ctx, job.ID)
	require.NoError(t, err)
	require.NoError(t, s.RecordPlan(ctx, job.ID, nil, job.Local))
	scope, err := s.Scope(ctx)
	require.NoError(t, err)
	op, err := s.PrepareCreate(ctx, job.ID, scope.FolderToken, en.Remote)
	require.NoError(t, err)
	_, err = s.BindCreated(ctx, op.ID, "original-rule-resource", "1")
	require.NoError(t, err)
	require.NoError(t, s.FinishCreate(ctx, op.ID))
	en, err = s.Entry(ctx, en.ID)
	require.NoError(t, err)
	sn := aiReferenceDocSnapshot(t, s, en.Token, 1, candidates[0].To)
	candidate, err := s.Confirm(ctx, job.ID, sn)
	require.NoError(t, err)
	_, err = s.CommitPublication(ctx, candidate)
	require.NoError(t, err)
	before, err := s.AIRuleResolutions(ctx)
	require.NoError(t, err)
	require.Len(t, before, 1)
	require.Equal(t, sn.ID, before[0].FinalSnapshot)
	// Older cleanup explicitly allowed this once its independent final snapshot
	// was recorded. Preserve that supported representation during upgrade.
	require.NoError(t, s.update(ctx, func(tx *bolt.Tx) error { return tx.Bucket([]byte("jobs")).Delete([]byte(job.ID)) }))
	acknowledgeHistory(t, s)
	_, err = s.GC(ctx, GCOptions{Now: time.Now().Add(400 * 24 * time.Hour)})
	require.NoError(t, err)
	after, err := s.AIRuleResolutions(ctx)
	require.NoError(t, err)
	require.Equal(t, before, after)
	_, err = s.VerifiedSnapshot(ctx, sn.ID)
	require.NoError(t, err)
	require.NoError(t, s.Validate(ctx))
}

func TestAIProtectionDocumentResourcesDoNotPinUnrelatedSharedCodecVersions(t *testing.T) {
	s, dir, sc, _ := protectionFixture(t)
	en, err := s.ObserveEntry(ctx, Observation{Remote: "observed-doc.md", Kind: model.KindDocx, Token: "observed-doc"})
	require.NoError(t, err)
	codec, err := markdown.NewCodec(markdown.StartupRuleBundle())
	require.NoError(t, err)
	_, err = s.PutBlob(ctx, strings.NewReader(string(codec.Artifact())))
	require.NoError(t, err)
	require.NoError(t, s.PinAIBundle(ctx, "fixture", codec.Ref()))
	makeSnapshot := func(number int) model.Snapshot { return aiReferenceDocSnapshot(t, s, en.Token, number, codec.Ref()) }
	original := makeSnapshot(1)
	expected := model.AIExpected{Target: model.AITarget{Type: "file_entry", MountID: sc.MountID, ProfileID: sc.ProfileID, EntryID: en.ID}, Generation: en.Generation, IdentityDigest: sc.IdentityHash, InputHash: strings.Repeat("a", 64), Bundle: codec.Ref(), RemoteRevision: original.ConflictVersion()}
	r := model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: expected, Action: model.AIRecoveryAction{DescriptorID: "refresh_document", DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: en.ID}}}
	r.ActionHash = r.Digest()
	observed, err := s.PrepareAIReadObservation(ctx, original.ID)
	require.NoError(t, err)
	_, _, err = s.BeginAIRecovery(ctx, r, observed)
	require.NoError(t, err)
	var originalVersion, unrelatedVersion string
	for i := 1; i <= MinimumSnapshots+3; i++ {
		sn := original
		if i > 1 {
			sn = makeSnapshot(i)
		}
		candidate, err := s.OfferRemote(ctx, en.ID, en.Generation, sn, sn.Markdown)
		require.NoError(t, err)
		en, err = s.CommitPublication(ctx, candidate)
		require.NoError(t, err)
		events, err := s.HistoryEvents(ctx, 0, 100)
		require.NoError(t, err)
		for _, event := range events {
			if event.RemoteSnapshot != nil && event.RemoteSnapshot.ID == sn.ID {
				if i == 1 {
					originalVersion = event.ID
				} else if i == 2 {
					unrelatedVersion = event.ID
				}
			}
		}
	}
	require.NotEmpty(t, originalVersion)
	require.NotEmpty(t, unrelatedVersion)
	acknowledgeHistory(t, s)
	protection, err := s.HistoryProtectionSnapshot(ctx, protectionRequest(dir, sc))
	require.NoError(t, err)
	require.Contains(t, protection.Protection.Versions, originalVersion)
	require.NotContains(t, protection.Protection.Versions, unrelatedVersion, "shared codec artifact alone is not a semantic version pin")
	_, err = s.GC(ctx, GCOptions{Now: time.Now().Add(400 * 24 * time.Hour)})
	require.NoError(t, err)
	_, err = s.VerifiedSnapshot(ctx, original.ID)
	require.NoError(t, err, "XML, projection, block map, image and codec must all survive")
	require.NoError(t, s.Validate(ctx))
}

func TestAIApplyRetirementFencesOnlyAnUnacceptedRequest(t *testing.T) {
	s, _, sc, _ := protectionFixture(t)
	en := bind(t, s, entry(t, s, "retired-apply.md"), "retired-apply-object")
	en, original := stage(t, s, en, "original local input")
	codec, err := markdown.NewCodec(markdown.StartupRuleBundle())
	require.NoError(t, err)
	_, err = s.PutBlob(ctx, strings.NewReader(string(codec.Artifact())))
	require.NoError(t, err)
	require.NoError(t, s.PinAIBundle(ctx, "fixture", codec.Ref()))
	desired, err := s.PutBlob(ctx, strings.NewReader("validated output"))
	require.NoError(t, err)
	remote := fileSnapshot(t, s, en.Token, "observed remote input")
	expected := model.AIExpected{Target: model.AITarget{MountID: sc.MountID, EntryID: en.ID, JobID: original.ID}, Generation: en.Generation,
		IdentityDigest: sc.IdentityHash, InputHash: string(en.Local), RemoteRevision: remote.ConflictVersion(), Bundle: codec.Ref(), PolicyRevision: 1}
	v := model.AIValidation{ID: uuid.NewString(), Valid: true, Desired: desired, CandidateHash: string(desired), Expected: expected, ExpiresAt: time.Now().Add(time.Hour)}
	require.NoError(t, s.SaveAIValidation(ctx, v))
	require.NoError(t, s.SetAIPolicy(ctx, 1, true))
	apply := model.AIApplyRequest{RequestID: uuid.NewString(), ValidationID: v.ID, CandidateHash: string(desired), Expected: expected}
	protected, err := s.HistoryProtection(ctx)
	require.NoError(t, err)
	fenced, err := s.RetireUnacceptedAIApply(ctx, apply)
	require.NoError(t, err)
	require.Equal(t, model.AIUnacceptedApply{Apply: apply, StoreSource: protected.Source}, fenced)
	_, err = s.StageAI(ctx, model.AIStageRequest{Apply: apply, Remote: remote, Bundle: codec.Ref()})
	require.ErrorIs(t, err, model.ErrVersionChanged)
	_, err = s.AIReceiptForApply(ctx, apply)
	require.ErrorIs(t, err, ErrNotFound)
	apply.RequestID = uuid.NewString()
	stage := model.AIStageRequest{Apply: apply, Remote: remote, Bundle: codec.Ref()}
	accepted, err := s.StageAI(ctx, stage)
	require.NoError(t, err)
	_, err = s.RetireUnacceptedAIApply(ctx, apply)
	require.ErrorIs(t, err, model.ErrUnknownResult)
	again, err := s.StageAI(ctx, stage)
	require.NoError(t, err)
	require.Equal(t, accepted, again)
}

func TestAIProtectionRetainsAcceptedJobBeyondOrdinaryPruning(t *testing.T) {
	s, _, sc, _ := protectionFixture(t)
	en := bind(t, s, entry(t, s, "accepted.md"), "accepted-resource")
	en, original := stage(t, s, en, "original local input")
	codec, err := markdown.NewCodec(markdown.StartupRuleBundle())
	require.NoError(t, err)
	_, err = s.PutBlob(ctx, strings.NewReader(string(codec.Artifact())))
	require.NoError(t, err)
	require.NoError(t, s.PinAIBundle(ctx, "fixture", codec.Ref()))
	desired, err := s.PutBlob(ctx, strings.NewReader("AI merged input"))
	require.NoError(t, err)
	remote := fileSnapshot(t, s, en.Token, "observed remote input")
	expected := model.AIExpected{Target: model.AITarget{MountID: sc.MountID, EntryID: en.ID, JobID: original.ID}, Generation: en.Generation, IdentityDigest: sc.IdentityHash, InputHash: string(en.Local), RemoteRevision: remote.ConflictVersion(), Bundle: codec.Ref(), PolicyRevision: 1}
	v := model.AIValidation{ID: uuid.NewString(), Valid: true, Desired: desired, CandidateHash: string(desired), Expected: expected, ExpiresAt: time.Now().Add(time.Hour)}
	require.NoError(t, s.SaveAIValidation(ctx, v))
	require.NoError(t, s.SetAIPolicy(ctx, 1, true))
	r, err := s.StageAI(ctx, model.AIStageRequest{Apply: model.AIApplyRequest{RequestID: uuid.NewString(), ValidationID: v.ID, CandidateHash: string(desired), Expected: expected}, Remote: remote, Bundle: codec.Ref()})
	require.NoError(t, err)
	_, _, err = s.Prepare(ctx, r.JobID)
	require.NoError(t, err)
	final := fileSnapshot(t, s, en.Token, "AI merged input")
	candidate, err := s.Confirm(ctx, r.JobID, final)
	require.NoError(t, err)
	en, err = s.CommitPublication(ctx, candidate)
	require.NoError(t, err)
	for i := 0; i < MinimumSnapshots+1; i++ {
		var j model.Job
		en, j = stage(t, s, en, fmt.Sprintf("later independent edit %d", i))
		_, _, err = s.Prepare(ctx, j.ID)
		require.NoError(t, err)
		sn := fileSnapshot(t, s, en.Token, fmt.Sprintf("later independent edit %d", i))
		c, er := s.Confirm(ctx, j.ID, sn)
		require.NoError(t, er)
		en, err = s.CommitPublication(ctx, c)
		require.NoError(t, err)
	}
	acknowledgeHistory(t, s)
	_, err = s.GC(ctx, GCOptions{Now: time.Now().Add(400 * 24 * time.Hour)})
	require.NoError(t, err)
	_, err = s.Job(ctx, r.JobID)
	require.NoError(t, err, "accepted AI receipt must retain original executor journal")
	_, err = s.VerifiedSnapshot(ctx, final.ID)
	require.NoError(t, err, "original F3 snapshot must remain verifiable")
	input, err := s.AIOriginalInput(ctx, r.RequestID)
	require.NoError(t, err)
	require.Equal(t, "original local input", read(t, s, input))
	require.NoError(t, s.Validate(ctx))
}
