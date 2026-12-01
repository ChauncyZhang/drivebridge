package syncer

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/rclone/rclone/internal/bridge/store"
	"github.com/rclone/rclone/lib/larkcli"
)

func mkdirReviewFixture(t *testing.T, protected bool) (*store.Store, *Engine, *aiMkdirLostRenameCloud, *config.AISettings, model.AIRecoveryRequest, string) {
	t.Helper()
	s, e, base, en := setup(t, model.KindFile)
	domain := ""
	if protected {
		s, domain = protectExistingEngine(t, e, base)
	}
	cloud := &aiMkdirLostRenameCloud{namespaceRecoveryCloud: &namespaceRecoveryCloud{fixtureCloud: base}}
	e.source = phasedSource{cloud}
	op, folder := finishRecoveryNamespace(t, s, model.NamespaceOp{Kind: "mkdir", Dst: "new-folder"})
	if err := e.syncNamespace(bg); !errors.Is(err, model.ErrUnknownResult) {
		t.Fatal(err)
	}
	settings := directoryRecoverySettings(en.MountID)
	e.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }
	req := mkdirReviewRequest(t, e, model.AITarget{MountID: en.MountID, EntryID: folder.ID, NamespaceID: op.ID})
	return s, e, cloud, &settings, req, domain
}

func mkdirReviewRequest(t *testing.T, e *Engine, target model.AITarget) model.AIRecoveryRequest {
	t.Helper()
	capture, err := e.CaptureAI(bg, target)
	if err != nil {
		t.Fatal(err)
	}
	r := model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: capture.Expected, FailureCause: capture.Failure.Cause, Action: model.AIRecoveryAction{DescriptorID: "observe_pending_operation", DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: capture.Expected.Target.EntryID}}}
	r.ActionHash = ai.RecoveryHash(r)
	return r
}

func TestAIMkdirObservationReleasesAccountProtectionDuringNetwork(t *testing.T) {
	s, e, cloud, _, req, domain := mkdirReviewFixture(t, true)
	scope, err := s.Scope(bg)
	if err != nil {
		t.Fatal(err)
	}
	cloud.listErr = nil
	read := false
	cloud.listHook = func() {
		read = true
		ctx, cancel := context.WithTimeout(bg, 150*time.Millisecond)
		defer cancel()
		release, err := platform.AcquireHistoryProtectionAt(ctx, domain, scope.IdentityHash, false)
		if err != nil {
			t.Error("provider read retained account-wide admission", err)
			return
		}
		release()
	}
	result, err := e.ExecuteAIRecovery(bg, req)
	if err != nil || result.Outcome != "completed" || !read {
		t.Fatal(result, read, err)
	}
}

func TestAIMkdirPassiveReceiptHonorsDurableCancellationAdmission(t *testing.T) {
	for _, canceled := range []bool{false, true} {
		t.Run(map[bool]string{false: "off_allowed", true: "offline_canceled"}[canceled], func(t *testing.T) {
			s, e, cloud, settings, req, _ := mkdirReviewFixture(t, false)
			if _, _, err := s.BeginAIRecovery(bg, req); err != nil {
				t.Fatal(err)
			}
			cloud.listErr = nil
			if err := e.syncNamespace(bg); err != nil {
				t.Fatal(err)
			}
			settings.Mode = "off"
			admitted, checked := false, false
			e.deps.AIAdmission = func(_ context.Context, fn func() error) error {
				admitted = true
				defer func() { admitted = false }()
				return fn()
			}
			e.deps.AIRequestAllowed = func(_ context.Context, id string) error {
				checked = true
				if !admitted || id != req.ActionID {
					t.Error("passive publication bypassed original config admission")
				}
				if canceled {
					return context.Canceled
				}
				return nil
			}
			reads := 0
			cloud.listHook = func() { reads++ }
			proof, err := e.AIRecoveryReceipt(bg, req.ActionID)
			if !checked || reads != 0 {
				t.Fatal("passive publication did not honor cancellation fence", checked, reads, err)
			}
			if canceled {
				if err == nil {
					t.Fatal("offline cancellation acquired a new receipt", proof)
				}
				if _, err := s.AIRecoveryReceipt(bg, req.ActionID); !errors.Is(err, model.ErrUnknownResult) {
					t.Fatal("denied publication changed receipt", err)
				}
			} else if err != nil || !ai.RecoveryReceiptMatches(req, proof) {
				t.Fatal(proof, err)
			}
		})
	}
}

func TestAIMkdirCrashOnlyDispatchCanCompleteWithoutInventingFailure(t *testing.T) {
	s, e, base, en := setup(t, model.KindFile)
	op, folder := finishRecoveryNamespace(t, s, model.NamespaceOp{Kind: "mkdir", Dst: "new-folder"})
	for _, err := range []error{s.BeginNamespaceDispatch(bg, op.ID, "create_folder"), s.BindNamespaceFolder(bg, op.ID, "created-folder"), s.ConfirmNamespaceStep(bg, op.ID, "create_folder"), s.BeginNamespaceDispatch(bg, op.ID, "rename")} {
		if err != nil {
			t.Fatal(err)
		}
	}
	cloud := &namespaceRecoveryCloud{fixtureCloud: base}
	base.items = append(base.items, larkcli.DriveItem{Token: "created-folder", Name: "new-folder", Type: "folder", ParentToken: "root"})
	e.source = phasedSource{cloud}
	settings := directoryRecoverySettings(en.MountID)
	e.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }
	req := mkdirReviewRequest(t, e, model.AITarget{MountID: en.MountID, EntryID: folder.ID, NamespaceID: op.ID})
	result, err := e.ExecuteAIRecovery(bg, req)
	if err != nil || result.Outcome != "completed" {
		t.Fatal("crash-only original dispatch could not be observed", result, err)
	}
	work, err := s.NamespaceJournal(bg, op.ID)
	if err != nil || work.ActionPending || work.Dispatched || work.Online != nil {
		t.Fatal("completion invented a historical failure or lost original proof", work, err)
	}
	progress, err := e.AIRecoveryProgress(bg, req.Expected)
	if err != nil || !progress.Done {
		t.Fatal(progress, err)
	}
}

func TestAIMkdirCancellationPauseDoesNotAdvertiseObservation(t *testing.T) {
	s, e, _, _, req, _ := mkdirReviewFixture(t, false)
	if err := s.RecordNamespaceOnlineFailure(bg, req.Expected.Target.NamespaceID, model.OnlineFailure{Cause: "canceled", Outcome: "dispatched_unconfirmed", CancelOrigin: "user_stop", At: time.Now()}); err != nil {
		t.Fatal(err)
	}
	capture, err := e.CaptureAI(bg, req.Expected.Target)
	if err != nil {
		t.Fatal(err)
	}
	if capture.NamespaceObservation || len(ai.AdmissibleRecoveryDescriptors(capture, e.AIRecoveryDescriptors())) != 0 {
		t.Fatal("cancellation-paused namespace advertised an unusable action", capture.NamespaceObservation)
	}
}

func TestAIMkdirAcceptedSuccessorRenameDoesNotPoisonDiscovery(t *testing.T) {
	s, e, cloud, _, original, _ := mkdirReviewFixture(t, false)
	successor, _ := finishRecoveryNamespace(t, s, model.NamespaceOp{Kind: "rename", Src: "new-folder", Dst: "latest-folder"})
	failedFolder, err := s.ObserveEntry(bg, store.Observation{Remote: "unrelated-failed-folder", Kind: model.KindFolder, Token: "unrelated-token"})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.RecordDirectoryOnline(bg, failedFolder, &model.OnlineFailure{ID: "unrelated", Cause: "connection_error", Outcome: "not_dispatched", At: time.Now()}); err != nil {
		t.Fatal(err)
	}
	found := false
	for i := 0; i < 20; i++ {
		page, er := s.AIFailuresPage(bg, model.AIFailurePageRequest{MountID: original.Expected.Target.MountID, Limit: 100})
		if er != nil {
			t.Fatal("accepted rename poisoned unrelated failure inventory", er)
		}
		if page.Indexing {
			continue
		}
		for _, f := range page.Items {
			if f.Target.EntryID == failedFolder.ID {
				found = true
			}
		}
		break
	}
	if !found {
		t.Fatal("unrelated failure disappeared")
	}
	cloud.listErr = nil
	req := mkdirReviewRequest(t, e, original.Expected.Target)
	result, err := e.ExecuteAIRecovery(bg, req)
	if err != nil || result.Outcome != "completed" || cloud.renames != 1 {
		t.Fatal("original location could not be confirmed after accepted local rename", result, cloud.renames, err)
	}
	cloud.allowRename = true
	if err = e.syncNamespace(bg); err != nil {
		t.Fatal("ordered successor remained blocked", err)
	}
	work, err := s.NamespaceJournal(bg, successor.ID)
	if err != nil || work.ActionPending || cloud.folders != 1 || cloud.renames != 2 {
		t.Fatal("accepted successor did not complete exactly once", work, cloud.folders, cloud.renames, err)
	}
}

func TestAIMkdirQueuedRenameAndAncestorRenameKeepOriginalIdentity(t *testing.T) {
	for _, scenario := range []string{"rename_before_create", "rename_parent_after_dispatch"} {
		t.Run(scenario, func(t *testing.T) {
			s, e, base, en := setup(t, model.KindFile)
			cloud := &aiMkdirLostRenameCloud{namespaceRecoveryCloud: &namespaceRecoveryCloud{fixtureCloud: base}}
			e.source = phasedSource{cloud}
			dst := "new-folder"
			if scenario == "rename_parent_after_dispatch" {
				if _, err := s.ObserveEntry(bg, store.Observation{Remote: "parent", Kind: model.KindFolder, Token: "parent-token"}); err != nil {
					t.Fatal(err)
				}
				base.items = append(base.items, larkcli.DriveItem{Token: "parent-token", Name: "parent", Type: "folder", ParentToken: "root"})
				dst = "parent/new-folder"
			}
			op, folder := finishRecoveryNamespace(t, s, model.NamespaceOp{Kind: "mkdir", Dst: dst})
			var successor model.NamespaceOp
			if scenario == "rename_before_create" {
				successor, _ = finishRecoveryNamespace(t, s, model.NamespaceOp{Kind: "rename", Src: dst, Dst: "latest-folder"})
			}
			if err := e.syncNamespace(bg); !errors.Is(err, model.ErrUnknownResult) {
				t.Fatal(err)
			}
			if scenario == "rename_parent_after_dispatch" {
				successor, _ = finishRecoveryNamespace(t, s, model.NamespaceOp{Kind: "rename", Src: "parent", Dst: "latest-parent"})
			}
			settings := directoryRecoverySettings(en.MountID)
			e.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }
			cloud.listErr = nil
			req := mkdirReviewRequest(t, e, model.AITarget{MountID: en.MountID, EntryID: folder.ID, NamespaceID: op.ID})
			result, err := e.ExecuteAIRecovery(bg, req)
			if err != nil || result.Outcome != "completed" {
				t.Fatal("original mkdir lost its original location or identity", result, err)
			}
			cloud.allowRename = true
			if err = e.syncNamespace(bg); err != nil {
				t.Fatal("accepted successor could not continue", err)
			}
			work, err := s.NamespaceJournal(bg, successor.ID)
			if err != nil || work.ActionPending || cloud.folders != 1 || cloud.renames != 2 {
				t.Fatal(work, cloud.folders, cloud.renames, err)
			}
		})
	}
}

func TestAIMkdirCrossParentQueuedRenameUsesOriginalCreationParent(t *testing.T) {
	s, e, base, en := setup(t, model.KindFile)
	if _, err := s.ObserveEntry(bg, store.Observation{Remote: "destination", Kind: model.KindFolder, Token: "destination-token"}); err != nil {
		t.Fatal(err)
	}
	base.items = append(base.items, larkcli.DriveItem{Token: "destination-token", Name: "destination", Type: "folder", ParentToken: "root"})
	cloud := &aiMkdirLostRenameCloud{namespaceRecoveryCloud: &namespaceRecoveryCloud{fixtureCloud: base}}
	e.source = phasedSource{cloud}
	op, folder := finishRecoveryNamespace(t, s, model.NamespaceOp{Kind: "mkdir", Dst: "new-folder"})
	successor, _ := finishRecoveryNamespace(t, s, model.NamespaceOp{Kind: "rename", Src: "new-folder", Dst: "destination/latest-folder"})
	if err := e.syncNamespace(bg); !errors.Is(err, model.ErrUnknownResult) {
		t.Fatal(err)
	}
	for _, item := range base.items {
		if item.Token == "created-folder" && item.ParentToken != "root" {
			t.Fatal("mkdir dispatched under successor's parent before its original outcome was confirmed", item.ParentToken)
		}
	}
	settings := directoryRecoverySettings(en.MountID)
	e.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }
	cloud.listErr = nil
	req := mkdirReviewRequest(t, e, model.AITarget{MountID: en.MountID, EntryID: folder.ID, NamespaceID: op.ID})
	result, err := e.ExecuteAIRecovery(bg, req)
	if err != nil || result.Outcome != "completed" {
		t.Fatal(result, err)
	}
	moving := &aiNamespaceProofCloud{namespaceRecoveryCloud: cloud.namespaceRecoveryCloud}
	e.source = phasedSource{moving}
	if err = e.syncNamespace(bg); err != nil {
		t.Fatal(err)
	}
	work, err := s.NamespaceJournal(bg, successor.ID)
	if err != nil || work.ActionPending || moving.moves != 1 || moving.renames != 1 || cloud.folders != 1 || cloud.renames != 1 {
		t.Fatal(work, moving.moves, moving.renames, cloud.folders, cloud.renames, err)
	}
}

func TestAIMkdirDoesNotAdvertiseAnUnprovenParent(t *testing.T) {
	s, e, _, en := setup(t, model.KindFile)
	finishRecoveryNamespace(t, s, model.NamespaceOp{Kind: "mkdir", Dst: "unbound-parent"})
	op, folder := finishRecoveryNamespace(t, s, model.NamespaceOp{Kind: "mkdir", Dst: "unbound-parent/child"})
	for _, err := range []error{s.BeginNamespaceDispatch(bg, op.ID, "create_folder"), s.BindNamespaceFolder(bg, op.ID, "retained-child-token"), s.ConfirmNamespaceStep(bg, op.ID, "create_folder"), s.BeginNamespaceDispatch(bg, op.ID, "rename")} {
		if err != nil {
			t.Fatal(err)
		}
	}
	settings := directoryRecoverySettings(en.MountID)
	e.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }
	capture, err := e.CaptureAI(bg, model.AITarget{MountID: en.MountID, EntryID: folder.ID, NamespaceID: op.ID})
	if err != nil {
		t.Fatal(err)
	}
	if capture.NamespaceObservation || len(ai.AdmissibleRecoveryDescriptors(capture, e.AIRecoveryDescriptors())) != 0 {
		t.Fatal("incomplete legacy parent identity advertised an action that cannot be admitted")
	}
}

func TestAIMkdirReceiptKeepsImmutableIdentityAfterOriginalCompletion(t *testing.T) {
	for _, changed := range []string{"successor_path", "parent_cache"} {
		t.Run(changed, func(t *testing.T) {
			s, e, base, en := setup(t, model.KindFile)
			parent, err := s.ObserveEntry(bg, store.Observation{Remote: "parent", Kind: model.KindFolder, Token: "parent-token"})
			if err != nil {
				t.Fatal(err)
			}
			base.items = append(base.items, larkcli.DriveItem{Token: "parent-token", Name: "parent", Type: "folder", ParentToken: "root"})
			cloud := &aiMkdirLostRenameCloud{namespaceRecoveryCloud: &namespaceRecoveryCloud{fixtureCloud: base}}
			e.source = phasedSource{cloud}
			op, folder := finishRecoveryNamespace(t, s, model.NamespaceOp{Kind: "mkdir", Dst: "parent/new-folder"})
			if err = e.syncNamespace(bg); !errors.Is(err, model.ErrUnknownResult) {
				t.Fatal(err)
			}
			settings := directoryRecoverySettings(en.MountID)
			e.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }
			req := mkdirReviewRequest(t, e, model.AITarget{MountID: en.MountID, EntryID: folder.ID, NamespaceID: op.ID})
			if _, _, err = s.BeginAIRecovery(bg, req); err != nil {
				t.Fatal(err)
			}
			if changed == "successor_path" {
				finishRecoveryNamespace(t, s, model.NamespaceOp{Kind: "rename", Src: "parent/new-folder", Dst: "parent/latest-folder"})
			}
			cloud.listErr, cloud.allowRename = nil, true
			if err = e.syncNamespace(bg); err != nil {
				t.Fatal(err)
			}
			if changed == "parent_cache" {
				if err = s.RecordCloudName(bg, parent.ID, parent.Token, "new-cached-parent-name"); err != nil {
					t.Fatal(err)
				}
			}
			reads := 0
			cloud.listHook = func() { reads++ }
			proof, err := e.AIRecoveryReceipt(bg, req.ActionID)
			if err != nil || !ai.RecoveryReceiptMatches(req, proof) || reads != 0 {
				t.Fatal("mutable local path or cached parent metadata replaced original namespace identity", changed, reads, err)
			}
		})
	}
}

func TestAIMkdirConcurrentCompletionReturnsOriginalReceipt(t *testing.T) {
	for _, completedBy := range []string{"original_executor", "same_action"} {
		t.Run(completedBy, func(t *testing.T) {
			s, e, cloud, _, req, _ := mkdirReviewFixture(t, false)
			ctx, cancel := context.WithTimeout(bg, 5*time.Second)
			defer cancel()
			cloud.listErr = nil
			cloud.listHook = func() {
				cloud.listHook = nil
				if completedBy == "original_executor" {
					if err := e.syncNamespace(ctx); err != nil {
						t.Fatal(err)
					}
				} else {
					result, err := e.ExecuteAIRecovery(ctx, req)
					if err != nil || result.Outcome != "completed" {
						t.Fatal(result, err)
					}
				}
			}
			result, err := e.ExecuteAIRecovery(ctx, req)
			if err != nil || result.Outcome != "completed" {
				t.Fatal("concurrent original completion became a stale dead end", completedBy, result, err)
			}
			proof, err := s.AIRecoveryReceipt(bg, req.ActionID)
			if err != nil || !ai.RecoveryReceiptMatches(req, proof) || cloud.folders != 1 || cloud.renames != 1 {
				t.Fatal(proof, cloud.folders, cloud.renames, err)
			}
		})
	}
}

func TestAIMkdirPublicationFallbackReleasesEntryGate(t *testing.T) {
	s, e, cloud, _, req, _ := mkdirReviewFixture(t, true)
	ctx, cancel := context.WithTimeout(bg, 5*time.Second)
	defer cancel()
	cloud.listErr = nil
	readObserved, probed := false, false
	cloud.listHook = func() { readObserved = true }
	e.deps.AIAdmission = func(admitted context.Context, fn func() error) error {
		work, err := s.NamespaceJournal(admitted, req.Expected.Target.NamespaceID)
		if err != nil {
			return err
		}
		if readObserved && work.ActionPending {
			proof, err := s.NamespaceDestinationProof(admitted, work.Op.ID)
			if err != nil {
				return err
			}
			if err = s.ConfirmNamespaceDestination(admitted, proof); err != nil {
				return err
			}
		} else if readObserved && !work.ActionPending {
			// Another metadata operation must be able to acquire the entry
			// gate while the passive original completion is being published.
			_, release, err := e.entryLock(admitted, req.Expected.Target.EntryID)
			if err != nil {
				return err
			}
			release()
			probed = true
		}
		return fn()
	}
	result, err := e.ExecuteAIRecovery(ctx, req)
	if err != nil || result.Outcome != "completed" || !probed {
		t.Fatal("publication retained its entry gate into passive fallback", result, probed, err)
	}
}
