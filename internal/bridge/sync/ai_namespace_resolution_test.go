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
	"github.com/rclone/rclone/lib/larkcli"
)

type aiNamespaceProofCloud struct {
	*namespaceRecoveryCloud
	renames int
	moves   int
}

func (c *aiNamespaceProofCloud) Move(_ context.Context, token string, _ model.Kind, parent string) error {
	c.moves++
	for i := range c.items {
		if c.items[i].Token == token {
			c.items[i].ParentToken = parent
		}
	}
	return nil
}

func (c *aiNamespaceProofCloud) Rename(ctx context.Context, token string, kind model.Kind, name string) error {
	c.renames++
	return c.fixtureCloud.Rename(ctx, token, kind, name)
}

func TestAINamespaceOriginalCompletionNeedsExactObservedPostcondition(t *testing.T) {
	for _, scenario := range []string{"rename", "already_at_destination", "still_no_permission", "same_name_replacement", "same_token_wrong_kind", "duplicate_token", "identity_unavailable", "identity_changes_during_read", "unknown_delete"} {
		t.Run(scenario, func(t *testing.T) {
			s, e, base, en := setup(t, model.KindFile)
			source := &aiNamespaceProofCloud{namespaceRecoveryCloud: &namespaceRecoveryCloud{fixtureCloud: base, listErr: larkcli.ErrAuthRequired}}
			e.source = phasedSource{source}
			kind, dst := "rename", "controlled-renamed.md"
			if scenario == "unknown_delete" {
				kind, dst, source.listErr, source.keepDeleted = "delete", "", nil, true
			}
			op, _ := finishRecoveryNamespace(t, s, model.NamespaceOp{Kind: kind, Src: en.Remote, Dst: dst})
			if err := e.syncNamespace(bg); err == nil {
				t.Fatal("controlled original namespace failure missing")
			}
			settings := directoryRecoverySettings(en.MountID)
			e.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }
			capture, err := e.CaptureAI(bg, model.AITarget{MountID: en.MountID, EntryID: en.ID, NamespaceID: op.ID})
			if err != nil {
				t.Fatal(err)
			}
			r := model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: capture.Expected, FailureCause: capture.Failure.Cause, Action: model.AIRecoveryAction{DescriptorID: "retry_not_dispatched", DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: en.ID}}}
			r.ActionHash = ai.RecoveryHash(r)
			if _, err = e.ExecuteAIRecovery(bg, r); !errors.Is(err, model.ErrUnsupportedContent) {
				t.Fatal("namespace was sent through ordinary job retry", err)
			}
			var original model.AIFailure
			for i := 0; i < 20; i++ {
				page, err := s.AIFailuresPage(bg, model.AIFailurePageRequest{MountID: en.MountID, Limit: 100})
				if err != nil {
					t.Fatal(err)
				}
				if page.Indexing {
					continue
				}
				for _, f := range page.Items {
					if f.Target.NamespaceID == op.ID {
						original = f
					}
				}
				break
			}
			if original.SourceBinding == "" {
				t.Fatal("original namespace not in durable failure inventory")
			}
			if _, err = s.AIFailureResolution(bg, original); err == nil {
				t.Fatal("local namespace receipt replaced cloud confirmation")
			}
			source.listErr = nil
			switch scenario {
			case "already_at_destination":
				base.items[0].Name = dst
			case "still_no_permission":
				source.listErr = larkcli.ErrAuthRequired
			case "same_name_replacement":
				base.items = []larkcli.DriveItem{{Token: "another-controlled-resource", Name: dst, Type: "file", ParentToken: "root"}}
			case "same_token_wrong_kind":
				base.items[0].Name, base.items[0].Type = dst, "folder"
			case "duplicate_token":
				base.items[0].Name = dst
				base.items = append(base.items, base.items[0])
			case "identity_unavailable":
				e.deps.CheckIdentity = func(context.Context) error { return model.ErrIdentityChanged }
			case "identity_changes_during_read":
				base.items[0].Name = dst
				source.listHook = func() { e.deps.CheckIdentity = func(context.Context) error { return model.ErrIdentityChanged } }
			case "unknown_delete":
				base.items = nil
			}
			_ = e.syncNamespace(bg)
			proof, err := s.AIFailureResolution(bg, original)
			shouldComplete := scenario == "rename" || scenario == "already_at_destination" || scenario == "unknown_delete"
			if shouldComplete {
				if err != nil || proof.Kind != "namespace_confirmation" || proof.Failure.Target.NamespaceID != op.ID || proof.ProofHash != proof.Digest() {
					t.Fatal("original cloud postcondition cannot close its failure", scenario, err)
				}
			} else if err == nil {
				t.Fatal("unproven or unrelated namespace outcome became completion", scenario)
			}
			if scenario == "already_at_destination" && source.renames != 0 {
				t.Fatal("verified existing destination was needlessly renamed", source.renames)
			}
			if scenario == "unknown_delete" && base.deletes != 1 {
				t.Fatal("unknown original deletion was replayed", base.deletes)
			}
		})
	}
}

func TestAINamespaceProgressCannotUseFileJoblessCompletion(t *testing.T) {
	s, e, base, en := setup(t, model.KindFile)
	source := &namespaceRecoveryCloud{fixtureCloud: base, keepDeleted: true}
	e.source = phasedSource{source}
	op, _ := finishRecoveryNamespace(t, s, model.NamespaceOp{Kind: "delete", Src: en.Remote})
	if err := e.syncNamespace(bg); !errors.Is(err, model.ErrUnknownResult) {
		t.Fatal(err)
	}
	settings := directoryRecoverySettings(en.MountID)
	e.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }
	capture, err := e.CaptureAI(bg, model.AITarget{MountID: en.MountID, EntryID: en.ID, NamespaceID: op.ID})
	if err != nil {
		t.Fatal(err)
	}
	progress, err := e.AIRecoveryProgress(bg, capture.Expected)
	if progress.Done {
		t.Fatal("jobless shortcut falsely completed unknown namespace", err)
	}
	if base.deletes != 1 {
		t.Fatal("progress check repeated namespace deletion", base.deletes)
	}
}

func TestAINamespaceParentDependencyKeepsOriginalFailureUntilParentReady(t *testing.T) {
	s, e, base, en := setup(t, model.KindFile)
	source := &aiNamespaceProofCloud{namespaceRecoveryCloud: &namespaceRecoveryCloud{fixtureCloud: base}}
	e.source = phasedSource{source}
	parentOp, _ := finishRecoveryNamespace(t, s, model.NamespaceOp{Kind: "mkdir", Dst: "controlled-new-parent"})
	op, _ := finishRecoveryNamespace(t, s, model.NamespaceOp{Kind: "rename", Src: en.Remote, Dst: "controlled-new-parent/note.md"})
	if err := e.namespaceAction(bg, op, time.Time{}); !errors.Is(err, errParentPending) {
		t.Fatal("unbound parent lost its dependency classification", err)
	}
	work, err := s.NamespaceJournal(bg, op.ID)
	if err != nil || work.Online == nil || work.Online.Last == nil || work.Online.Last.Cause != "parent_pending" || source.moves != 0 || source.renames != 0 {
		t.Fatal("parent dependency dispatched or became login error", err)
	}
	var original model.AIFailure
	for i := 0; i < 20; i++ {
		page, err := s.AIFailuresPage(bg, model.AIFailurePageRequest{MountID: en.MountID, Limit: 100})
		if err != nil {
			t.Fatal(err)
		}
		if page.Indexing {
			continue
		}
		for _, f := range page.Items {
			if f.Target.NamespaceID == op.ID {
				original = f
			}
		}
		break
	}
	if original.SourceBinding == "" {
		t.Fatal("dependency missing from durable inventory")
	}
	if _, err = s.AIFailureResolution(bg, original); err == nil {
		t.Fatal("unbound parent was a complete original move")
	}
	if err = e.syncNamespace(bg); err != nil {
		t.Fatal("ready parent did not resume original dependent move", err)
	}
	parent, err := s.NamespaceJournal(bg, parentOp.ID)
	if err != nil || parent.ActionPending || source.folders != 1 || source.moves != 1 {
		t.Fatal("dependency created duplicate folder/move", err, source.folders, source.moves)
	}
	proof, err := s.AIFailureResolution(bg, original)
	if err != nil || proof.Kind != "namespace_confirmation" {
		t.Fatal("ready original dependency has no final proof", err)
	}
}
