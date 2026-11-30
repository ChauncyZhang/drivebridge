package store

import (
	"testing"

	"github.com/rclone/rclone/internal/bridge/model"
)

func TestNamespaceDestinationConfirmationBindsOriginalEntryParentAndRoute(t *testing.T) {
	for _, scenario := range []string{"valid", "wrong_generation", "wrong_token", "wrong_parent_generation", "wrong_parent_token", "wrong_account", "wrong_name", "wrong_original_route", "live_route_changed", "unconfirmed_dispatch", "local_ack_only"} {
		t.Run(scenario, func(t *testing.T) {
			s, _, _ := openTest(t)
			if _, err := s.ObserveEntry(ctx, Observation{Remote: "controlled-parent", Kind: model.KindFolder, Token: "controlled-parent-token"}); err != nil {
				t.Fatal(err)
			}
			en := deletionCleanEntry(t, s)
			op := commitManagedNamespace(t, s, "rename", en.Remote, "controlled-parent/renamed.bin")
			if err := s.RecordNamespaceOnlineFailure(ctx, op.ID, model.OnlineFailure{SchemaVersion: 1, ID: "controlled-namespace-original", Cause: "connection_error", Outcome: "not_dispatched"}); err != nil {
				t.Fatal(err)
			}
			proof, err := s.NamespaceDestinationProof(ctx, op.ID)
			if err != nil {
				t.Fatal(err)
			}
			switch scenario {
			case "wrong_generation":
				proof.Entry.Generation++
			case "wrong_token":
				proof.Entry.Token = "other-controlled-resource"
			case "wrong_parent_generation":
				proof.Parent.Generation++
			case "wrong_parent_token":
				proof.ParentToken = "other-controlled-parent"
			case "wrong_account":
				proof.Scope.IdentityHash = "other-account"
			case "wrong_name":
				proof.Name = "unobserved-name.bin"
			case "wrong_original_route":
				proof.SourceBinding = "not-original-route"
			case "live_route_changed":
				renameRecoveryEntry(t, s, proof.Entry.Remote, "different-target.bin")
			case "unconfirmed_dispatch":
				if err = s.BeginNamespaceDispatch(ctx, op.ID, "move"); err != nil {
					t.Fatal(err)
				}
			case "local_ack_only":
				if err = s.AcknowledgeNamespaceAction(ctx, op.ID); err != nil {
					t.Fatal(err)
				}
			}
			err = s.ConfirmNamespaceDestination(ctx, proof)
			if scenario == "valid" {
				if err != nil {
					t.Fatal("complete original observation rejected", err)
				}
				if err = s.ConfirmNamespaceDestination(ctx, proof); err != nil {
					t.Fatal("repeat original proof was not idempotent", err)
				}
			} else if err == nil {
				t.Fatal("unbound destination proof accepted", scenario)
			}
			work, err := s.NamespaceJournal(ctx, op.ID)
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "valid" {
				if work.ActionPending || work.Dispatched || !work.Completed["observed_destination"] || work.Online == nil || !work.Online.Resolved {
					t.Fatal("original observation not atomically completed")
				}
			} else if work.Completed["observed_destination"] {
				t.Fatal("rejected proof changed completion evidence")
			}
		})
	}
}
