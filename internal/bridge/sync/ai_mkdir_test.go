package syncer

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/lib/larkcli"
)

// The provider applied the rename but its response never reached the client.
// Returning unknown at this network boundary keeps the real original journal.
type aiMkdirLostRenameCloud struct {
	*namespaceRecoveryCloud
	renames     int
	allowRename bool
}

func (c *aiMkdirLostRenameCloud) Rename(ctx context.Context, token string, kind model.Kind, name string) error {
	c.renames++
	if err := c.fixtureCloud.Rename(ctx, token, kind, name); err != nil {
		return err
	}
	if c.allowRename {
		return nil
	}
	c.listErr = context.DeadlineExceeded
	return model.ErrUnknownResult
}

// Catches using Before[0] for a new folder, or treating its target as a file.
func TestAIMkdirFailureInventoryAndCaptureUseOriginalResult(t *testing.T) {
	s, e, base, en := setup(t, model.KindFile)
	cloud := &aiMkdirLostRenameCloud{namespaceRecoveryCloud: &namespaceRecoveryCloud{fixtureCloud: base}}
	e.source = phasedSource{cloud}
	op, folder := finishRecoveryNamespace(t, s, model.NamespaceOp{Kind: "mkdir", Dst: "new-folder"})
	if err := e.syncNamespace(bg); !errors.Is(err, model.ErrUnknownResult) {
		t.Fatal("expected original rename uncertainty", err)
	}
	journal, err := s.NamespaceJournal(bg, op.ID)
	if err != nil || len(journal.Before) != 0 || journal.Op.ResultID != folder.ID || !journal.Dispatched || journal.Step != "rename" {
		t.Fatalf("original mkdir journal: %+v %v", journal, err)
	}
	var failure model.AIFailure
	for i := 0; i < 20; i++ {
		page, err := s.AIFailuresPage(bg, model.AIFailurePageRequest{MountID: en.MountID, Limit: 100})
		if err != nil {
			t.Fatal(err)
		}
		if page.Indexing {
			continue
		}
		for _, item := range page.Items {
			if item.Target.NamespaceID == op.ID {
				failure = item
			}
		}
		break
	}
	if failure.Target.EntryID != folder.ID || failure.Target.Type != "namespace_op" || failure.SourceBinding == "" {
		t.Errorf("failure inventory lost original mkdir result: %+v", failure)
	}
	settings := directoryRecoverySettings(en.MountID)
	e.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }
	target := model.AITarget{MountID: en.MountID, EntryID: folder.ID, NamespaceID: op.ID}
	capture, err := e.CaptureAI(bg, target)
	if err != nil {
		t.Fatal("new folder must be diagnosable without Before", err)
	}
	if capture.RecoveryDomain != "namespace" || capture.Kind != model.KindFolder || capture.Expected.Target.EntryID != folder.ID || capture.Failure.Outcome != "dispatched_unconfirmed" || len(capture.Sources) != 1 || capture.Sources[0].Ref != "metadata" {
		t.Fatalf("incorrect folder diagnosis: %+v", capture)
	}
	var facts struct {
		NamespaceKind   string `json:"namespace_kind"`
		NamespaceStep   string `json:"namespace_step"`
		CreateConfirmed bool   `json:"create_confirmed"`
		ResourceBound   bool   `json:"resource_bound"`
	}
	if err = json.Unmarshal(capture.Sources[0].Body, &facts); err != nil || facts.NamespaceKind != "mkdir" || facts.NamespaceStep != "rename" || !facts.CreateConfirmed || !facts.ResourceBound {
		t.Fatal("model cannot distinguish creation from rename confirmation", facts, err)
	}
	if strings.Contains(string(capture.Sources[0].Body), "created-folder") || strings.Contains(string(capture.Sources[0].Body), "new-folder") {
		t.Fatal("provider identity or private path entered model context")
	}
	if cloud.folders != 1 || cloud.renames != 1 || base.deletes != 0 || base.writes != 0 {
		t.Fatal("metadata capture replayed a mutation", cloud.folders, cloud.renames, base.deletes, base.writes)
	}
}

func TestAINamespaceCaptureUsesNamespacePathPolicy(t *testing.T) {
	for _, blocked := range []bool{false, true} {
		t.Run(map[bool]string{false: "allowed", true: "blocked"}[blocked], func(t *testing.T) {
			s, e, _, en := setup(t, model.KindFile)
			op, folder := finishRecoveryNamespace(t, s, model.NamespaceOp{Kind: "mkdir", Dst: "new-folder"})
			settings := directoryRecoverySettings(en.MountID)
			e.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }
			e.deps.ShouldSync = func(context.Context, model.EntryID) (bool, error) {
				t.Error("ordinary file eligibility cannot decide namespace admission")
				return false, nil
			}
			checked := false
			e.deps.ShouldSyncPath = func(_ context.Context, remote string) (bool, error) {
				if remote == folder.Remote {
					checked = true
					return !blocked, nil
				}
				return true, nil
			}
			_, err := e.CaptureAI(bg, model.AITarget{MountID: en.MountID, EntryID: folder.ID, NamespaceID: op.ID})
			if blocked && err == nil || !blocked && err != nil || !checked {
				t.Fatal("namespace policy was not applied", blocked, checked, err)
			}
		})
	}
}

func TestAIMkdirUnknownRenameObservationConfirmsOnlyExactOriginalResult(t *testing.T) {
	for _, scenario := range []string{"renamed", "parent_omitted", "temporary_name", "wrong_kind", "duplicate_token", "duplicate_name", "wrong_parent", "replacement", "permission", "timeout", "canceled", "identity_changed_during_read", "policy_changed_during_read"} {
		t.Run(scenario, func(t *testing.T) {
			s, e, base, en := setup(t, model.KindFile)
			cloud := &aiMkdirLostRenameCloud{namespaceRecoveryCloud: &namespaceRecoveryCloud{fixtureCloud: base}}
			e.source = phasedSource{cloud}
			op, folder := finishRecoveryNamespace(t, s, model.NamespaceOp{Kind: "mkdir", Dst: "new-folder"})
			if err := e.syncNamespace(bg); !errors.Is(err, model.ErrUnknownResult) {
				t.Fatal(err)
			}
			settings := directoryRecoverySettings(en.MountID)
			e.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }
			capture, err := e.CaptureAI(bg, model.AITarget{MountID: en.MountID, EntryID: folder.ID, NamespaceID: op.ID})
			if err != nil {
				t.Fatal(err)
			}
			descriptors := ai.AdmissibleRecoveryDescriptors(capture, e.AIRecoveryDescriptors())
			if len(descriptors) != 1 || descriptors[0].ID != "observe_pending_operation" || !descriptors[0].ReadOnly {
				t.Fatal("mkdir diagnosis must advertise only its implemented observation", descriptors)
			}
			req := model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: capture.Expected, FailureCause: capture.Failure.Cause, Action: model.AIRecoveryAction{DescriptorID: "observe_pending_operation", DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: folder.ID}}}
			req.ActionHash = ai.RecoveryHash(req)
			cloud.listErr = nil
			for i := range base.items {
				if base.items[i].Token != "created-folder" {
					continue
				}
				switch scenario {
				case "temporary_name":
					work, _ := s.NamespaceJournal(bg, op.ID)
					base.items[i].Name = work.TemporaryName
				case "wrong_kind":
					base.items[i].Type = "file"
				case "duplicate_token":
					base.items = append(base.items, base.items[i])
				case "duplicate_name":
					other := base.items[i]
					other.Token = "other-folder-at-destination"
					base.items = append(base.items, other)
				case "wrong_parent":
					base.items[i].ParentToken = "unrelated-parent"
				case "parent_omitted":
					base.items[i].ParentToken = ""
				case "replacement":
					base.items[i].Token = "same-name-different-folder"
				}
			}
			switch scenario {
			case "permission":
				cloud.listErr = larkcli.ErrAuthRequired
			case "timeout":
				cloud.listErr = context.DeadlineExceeded
			case "canceled":
				e.deps.AIRequestAllowed = func(context.Context, string) error { return context.Canceled }
			case "identity_changed_during_read":
				cloud.listHook = func() { e.deps.CheckIdentity = func(context.Context) error { return model.ErrIdentityChanged } }
			case "policy_changed_during_read":
				cloud.listHook = func() { settings.PolicyRevision++ }
			}
			result, executeErr := e.ExecuteAIRecovery(bg, req)
			work, err := s.NamespaceJournal(bg, op.ID)
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "renamed" || scenario == "parent_omitted" {
				if executeErr != nil || result.Outcome != "completed" || work.ActionPending || work.Dispatched || !work.Completed["rename"] || work.Online == nil || !work.Online.Resolved {
					t.Fatal("exact observed result did not finish original journal", result, work, executeErr)
				}
				receipt, err := e.AIRecoveryReceipt(bg, req.ActionID)
				if err != nil || receipt.Expected != capture.Expected || receipt.BeforeEvidenceHash != capture.Expected.InputHash || receipt.AfterEvidenceHash == "" {
					t.Fatal(receipt, err)
				}
				progress, err := e.AIRecoveryProgress(bg, capture.Expected)
				if err != nil || !progress.Done {
					t.Fatal("original namespace completion not visible", progress, err)
				}
				result, err = e.ExecuteAIRecovery(bg, req)
				if err != nil || result.Outcome != "completed" {
					t.Fatal("same action lost its receipt", result, err)
				}
			} else {
				if result.Outcome == "completed" || !work.ActionPending || !work.Dispatched || work.Completed["rename"] {
					t.Fatal("unproven result acknowledged", scenario, result, work, executeErr)
				}
				if _, err := e.AIRecoveryReceipt(bg, req.ActionID); err == nil {
					t.Fatal("unproven result acquired receipt", scenario)
				}
			}
			if cloud.folders != 1 || cloud.renames != 1 || base.deletes != 0 || base.writes != 0 {
				t.Fatal("observation replayed mutation", cloud.folders, cloud.renames, base.deletes, base.writes)
			}
		})
	}
}

type aiMkdirBadReadbackCloud struct {
	*aiMkdirLostRenameCloud
	fault       string
	afterRename func()
}

func (c *aiMkdirBadReadbackCloud) Rename(ctx context.Context, token string, kind model.Kind, name string) error {
	err := c.aiMkdirLostRenameCloud.Rename(ctx, token, kind, name)
	c.listErr = nil
	if c.afterRename != nil {
		c.listHook = c.afterRename
	}
	for i := range c.items {
		if c.items[i].Token != token {
			continue
		}
		if c.fault == "wrong_kind" {
			c.items[i].Type = "file"
		}
		if c.fault == "duplicate_token" {
			c.items = append(c.items, c.items[i])
		}
		if c.fault == "duplicate_name" {
			other := c.items[i]
			other.Token = "other-folder-at-destination"
			c.items = append(c.items, other)
		}
	}
	return err
}

func TestAIMkdirOriginalExecutorRejectsAmbiguousReadback(t *testing.T) {
	for _, fault := range []string{"wrong_kind", "duplicate_token", "duplicate_name", "identity_changed", "policy_changed"} {
		t.Run(fault, func(t *testing.T) {
			s, e, base, _ := setup(t, model.KindFile)
			cloud := &aiMkdirBadReadbackCloud{aiMkdirLostRenameCloud: &aiMkdirLostRenameCloud{namespaceRecoveryCloud: &namespaceRecoveryCloud{fixtureCloud: base}}, fault: fault}
			e.source = phasedSource{cloud}
			if fault == "identity_changed" {
				cloud.afterRename = func() { e.deps.CheckIdentity = func(context.Context) error { return model.ErrIdentityChanged } }
			}
			if fault == "policy_changed" {
				cloud.afterRename = func() { e.deps.ShouldSyncPath = func(context.Context, string) (bool, error) { return false, nil } }
			}
			op, _ := finishRecoveryNamespace(t, s, model.NamespaceOp{Kind: "mkdir", Dst: "new-folder"})
			err := e.syncNamespace(bg)
			work, readErr := s.NamespaceJournal(bg, op.ID)
			if err == nil || readErr != nil || !work.ActionPending || !work.Dispatched || work.Completed["rename"] {
				t.Fatal("original executor confirmed an ambiguous or wrong-kind object", fault, work, err, readErr)
			}
			if cloud.folders != 1 || cloud.renames != 1 {
				t.Fatal("unexpected mutation", cloud.folders, cloud.renames)
			}
		})
	}
}

func TestAIMkdirObservationRejectsChangedReadCapability(t *testing.T) {
	for _, changed := range []string{"entry", "parent", "name", "canceled"} {
		t.Run(changed, func(t *testing.T) {
			s, e, base, en := setup(t, model.KindFile)
			cloud := &aiMkdirLostRenameCloud{namespaceRecoveryCloud: &namespaceRecoveryCloud{fixtureCloud: base}}
			e.source = phasedSource{cloud}
			op, folder := finishRecoveryNamespace(t, s, model.NamespaceOp{Kind: "mkdir", Dst: "new-folder"})
			if err := e.syncNamespace(bg); !errors.Is(err, model.ErrUnknownResult) {
				t.Fatal(err)
			}
			settings := directoryRecoverySettings(en.MountID)
			e.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }
			capture, err := e.CaptureAI(bg, model.AITarget{MountID: en.MountID, EntryID: folder.ID, NamespaceID: op.ID})
			if err != nil {
				t.Fatal(err)
			}
			req := model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: capture.Expected, FailureCause: capture.Failure.Cause, Action: model.AIRecoveryAction{DescriptorID: "observe_pending_operation", DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: folder.ID}}}
			req.ActionHash = ai.RecoveryHash(req)
			if _, _, err = s.BeginAIRecovery(bg, req); err != nil {
				t.Fatal(err)
			}
			proof, err := s.PrepareAINamespaceObservation(bg, req.ActionID, e.now())
			if err != nil {
				t.Fatal(err)
			}
			switch changed {
			case "entry":
				proof.Entry.Token = "unrelated-resource"
			case "parent":
				proof.ParentToken = "unrelated-parent"
			case "name":
				proof.Name = "unrelated-name"
			case "canceled":
				if err = s.CancelAIRequest(bg, req.ActionID); err != nil {
					t.Fatal(err)
				}
			}
			if _, err = s.ConfirmAINamespaceObservation(bg, proof, e.now()); err == nil {
				t.Fatal("changed read capability acknowledged original mutation", changed)
			}
			work, err := s.NamespaceJournal(bg, op.ID)
			if err != nil || !work.ActionPending || !work.Dispatched || work.Completed["rename"] {
				t.Fatal(work, err)
			}
		})
	}
}

// A durable observation intent may be retried after a failed read, under the
// same action ID and cooldown; it must not acquire a second mutation or budget.
func TestAIMkdirObservationResumesOriginalIntentAfterReadCooldown(t *testing.T) {
	s, e, base, en := setup(t, model.KindFile)
	cloud := &aiMkdirLostRenameCloud{namespaceRecoveryCloud: &namespaceRecoveryCloud{fixtureCloud: base}}
	e.source = phasedSource{cloud}
	op, folder := finishRecoveryNamespace(t, s, model.NamespaceOp{Kind: "mkdir", Dst: "new-folder"})
	if err := e.syncNamespace(bg); !errors.Is(err, model.ErrUnknownResult) {
		t.Fatal(err)
	}
	settings := directoryRecoverySettings(en.MountID)
	e.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }
	capture, err := e.CaptureAI(bg, model.AITarget{MountID: en.MountID, EntryID: folder.ID, NamespaceID: op.ID})
	if err != nil {
		t.Fatal(err)
	}
	req := model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: capture.Expected, FailureCause: capture.Failure.Cause, Action: model.AIRecoveryAction{DescriptorID: "observe_pending_operation", DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: folder.ID}}}
	req.ActionHash = ai.RecoveryHash(req)
	now := e.now()
	e.opt.Now = func() time.Time { return now }
	result, _ := e.ExecuteAIRecovery(bg, req)
	if result.Outcome != "unknown" || !result.RetryAt.After(now) {
		t.Fatal("failed read did not persist cooldown", result)
	}
	cloud.listErr = nil
	reads := 0
	cloud.listHook = func() { reads++ }
	if _, err = e.AIRecoveryReceipt(bg, req.ActionID); err == nil || reads != 0 {
		t.Fatal("receipt check ignored cooldown", reads, err)
	}
	now = result.RetryAt.Add(time.Millisecond)
	proof, err := e.AIRecoveryReceipt(bg, req.ActionID)
	if err != nil || !ai.RecoveryReceiptMatches(req, proof) || reads != 1 {
		t.Fatal("original observation did not resume", proof, reads, err)
	}
	intent, err := s.AIRecoveryIntent(bg, req.ActionID)
	if err != nil || intent != req || cloud.folders != 1 || cloud.renames != 1 {
		t.Fatal("original intent changed or mutation repeated", intent, err)
	}
}

func TestAIMkdirOriginalReceiptWaitsForUniqueDestination(t *testing.T) {
	s, e, cloud, _, req, _ := mkdirReviewFixture(t, false)
	if _, _, err := s.BeginAIRecovery(bg, req); err != nil {
		t.Fatal(err)
	}
	cloud.listErr = nil
	currentTime := time.Now().Add(time.Hour)
	e.opt.Now = func() time.Time { return currentTime }
	cloud.items = append(cloud.items, larkcli.DriveItem{Token: "other-resource", Name: "new-folder", Type: "file", ParentToken: "root"})
	if proof, err := e.ResumeOriginalNamespaceReceipt(bg, req); !errors.Is(err, model.ErrVersionChanged) || proof.ActionID != "" {
		t.Fatal("conflicting destination produced an original receipt", proof, err)
	}
	work, err := s.NamespaceJournal(bg, req.Expected.Target.NamespaceID)
	if err != nil || !work.ActionPending || !work.Dispatched || work.Completed["rename"] {
		t.Fatal("conflicting destination retired the original journal", work, err)
	}
	cloud.items = cloud.items[:len(cloud.items)-1]
	currentTime = currentTime.Add(time.Minute)
	proof, err := e.ResumeOriginalNamespaceReceipt(bg, req)
	if err != nil || !ai.RecoveryReceiptMatches(req, proof) || cloud.folders != 1 || cloud.renames != 1 {
		t.Fatal("unique destination did not finish observation with the original receipt", proof, err, cloud.folders, cloud.renames)
	}
}

func TestAIMkdirPassiveReceiptUsesOriginalCompletionWithAIOff(t *testing.T) {
	s, e, base, en := setup(t, model.KindFile)
	cloud := &aiMkdirLostRenameCloud{namespaceRecoveryCloud: &namespaceRecoveryCloud{fixtureCloud: base}}
	e.source = phasedSource{cloud}
	op, folder := finishRecoveryNamespace(t, s, model.NamespaceOp{Kind: "mkdir", Dst: "new-folder"})
	if err := e.syncNamespace(bg); !errors.Is(err, model.ErrUnknownResult) {
		t.Fatal(err)
	}
	settings := directoryRecoverySettings(en.MountID)
	e.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }
	capture, err := e.CaptureAI(bg, model.AITarget{MountID: en.MountID, EntryID: folder.ID, NamespaceID: op.ID})
	if err != nil {
		t.Fatal(err)
	}
	req := model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: capture.Expected, FailureCause: capture.Failure.Cause, Action: model.AIRecoveryAction{DescriptorID: "observe_pending_operation", DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: folder.ID}}}
	req.ActionHash = ai.RecoveryHash(req)
	if _, _, err = s.BeginAIRecovery(bg, req); err != nil {
		t.Fatal(err)
	}
	cloud.listErr = nil
	if err = e.syncNamespace(bg); err != nil {
		t.Fatal(err)
	}
	settings.Mode = "off"
	reads := 0
	cloud.listHook = func() { reads++ }
	proof, err := e.AIRecoveryReceipt(bg, req.ActionID)
	if err != nil || !ai.RecoveryReceiptMatches(req, proof) || reads != 0 {
		t.Fatal("passive original completion requires AI or another cloud read", proof, reads, err)
	}
	if cloud.folders != 1 || cloud.renames != 1 {
		t.Fatal("original mutation replayed", cloud.folders, cloud.renames)
	}
}
