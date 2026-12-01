package syncer

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/lib/larkcli"
)

type mkdirDeadlineCloud struct {
	*namespaceRecoveryCloud
	delayFirstList time.Duration
	renameCalls    int
}

func (c *mkdirDeadlineCloud) List(ctx context.Context, parent string) ([]larkcli.DriveItem, error) {
	if delay := c.delayFirstList; delay != 0 {
		c.delayFirstList = 0
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return c.namespaceRecoveryCloud.List(ctx, parent)
}

func (c *mkdirDeadlineCloud) Rename(ctx context.Context, token string, kind model.Kind, name string) error {
	c.renameCalls++
	select {
	case <-time.After(2 * time.Second):
		return c.namespaceRecoveryCloud.Rename(ctx, token, kind, name)
	case <-ctx.Done():
		return errors.Join(model.ErrUnknownResult, ctx.Err())
	}
}

func TestMkdirWithLittleTimeLeftResumesBeforeRenameDispatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, engine, source, _ := setup(t, model.KindFile)
		cloud := &mkdirDeadlineCloud{namespaceRecoveryCloud: &namespaceRecoveryCloud{fixtureCloud: source}, delayFirstList: 8 * time.Second}
		engine.source = cloud
		engine.opt.BackgroundTimeout = 9 * time.Second
		op, folder := finishRecoveryNamespace(t, s, model.NamespaceOp{Kind: "mkdir", Dst: "requested-folder"})
		dispatcher := newBackgroundDispatcher(bg, engine)
		defer dispatcher.close()
		dispatcher.metadataWanted = true
		dispatcher.pump()
		first := <-dispatcher.results
		dispatcher.completed(first)

		work, err := s.NamespaceJournal(bg, op.ID)
		if err != nil || !work.ActionPending || !work.Completed["create_folder"] || work.Dispatched || cloud.folders != 1 || cloud.renameCalls != 0 || work.Online != nil {
			t.Fatalf("short metadata pass left a rename in flight: journal=%+v rename calls=%d err=%v pass=%v", work, cloud.renameCalls, err, first.err)
		}
		if !dispatcher.metadataWanted || dispatcher.metadataActive {
			t.Fatal("background dispatcher did not queue a fresh metadata pass")
		}
		destination, err := s.NamespaceDestinationProof(bg, op.ID)
		if err != nil {
			t.Fatal(err)
		}

		dispatcher.pump()
		second := <-dispatcher.results
		dispatcher.completed(second)
		if second.err != nil {
			t.Fatal(second.err)
		}
		work, err = s.NamespaceJournal(bg, op.ID)
		items, listErr := cloud.List(bg, destination.ParentToken)
		if err != nil || listErr != nil || work.ActionPending || !work.Completed["rename"] || cloud.folders != 1 || cloud.renameCalls != 1 {
			t.Fatalf("fresh pass did not finish the original namespace: %v %v %+v", err, listErr, work)
		}
		current, err := s.Entry(bg, folder.ID)
		if err != nil || current.Token == "" {
			t.Fatal("lost original folder identity", err)
		}
		item, found, err := listedNamespaceResource(items, current.Token, model.KindFolder)
		if err != nil || !found || item.Name != "requested-folder" {
			t.Fatal("original remote folder did not have the requested name", found, err)
		}
	})
}

func TestMkdirRenameWaitsForOriginalNameAndUnoccupiedDestination(t *testing.T) {
	for _, scenario := range []string{"occupied_destination", "original_renamed_elsewhere"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, engine, source, _ := setup(t, model.KindFile)
				cloud := &mkdirDeadlineCloud{namespaceRecoveryCloud: &namespaceRecoveryCloud{fixtureCloud: source}}
				engine.source = cloud
				op, _ := finishRecoveryNamespace(t, s, model.NamespaceOp{Kind: "mkdir", Dst: "requested-folder"})
				cloud.listHook = func() {
					cloud.listHook = nil
					if scenario == "occupied_destination" {
						source.items = append(source.items, larkcli.DriveItem{Token: "external", Name: "requested-folder", Type: "folder", ParentToken: "root"})
						return
					}
					source.items[len(source.items)-1].Name = "external-change"
				}
				if err := engine.syncNamespace(bg); !errors.Is(err, model.ErrVersionChanged) {
					t.Fatalf("conflicting cloud name was not detected: %v", err)
				}
				work, err := s.NamespaceJournal(bg, op.ID)
				if err != nil || !work.ActionPending || work.Dispatched || !work.Completed["create_folder"] || cloud.renameCalls != 0 || cloud.folders != 1 {
					t.Fatalf("namespace conflict changed the original action: work=%+v creates=%d renames=%d err=%v", work, cloud.folders, cloud.renameCalls, err)
				}
				if scenario == "occupied_destination" {
					source.items = source.items[:len(source.items)-1]
				} else {
					source.items[len(source.items)-1].Name = work.TemporaryName
				}
				if err := engine.syncNamespace(bg); err != nil {
					t.Fatal(err)
				}
				work, err = s.NamespaceJournal(bg, op.ID)
				if err != nil || work.ActionPending || !work.Completed["rename"] || cloud.renameCalls != 1 || cloud.folders != 1 {
					t.Fatalf("original action failed to resume: work=%+v creates=%d renames=%d err=%v", work, cloud.folders, cloud.renameCalls, err)
				}
			})
		})
	}
}

func TestMkdirTemporaryNameIsRecordedWithoutReplayingUnknownRename(t *testing.T) {
	for _, wrongName := range []bool{false, true} {
		t.Run(map[bool]string{false: "recorded_temporary_name", true: "different_name"}[wrongName], func(t *testing.T) {
			s, engine, cloud, _, req, _ := mkdirReviewFixture(t, false)
			id := req.Expected.Target.NamespaceID
			before, err := s.NamespaceJournal(bg, id)
			if err != nil || before.TemporaryName == "" || before.Online == nil || before.Online.First == nil {
				t.Fatal("missing original dispatch evidence", err)
			}
			future := time.Now().Add(time.Hour)
			engine.opt.Now = func() time.Time { return future }
			cloud.listErr = nil
			name := before.TemporaryName
			if wrongName {
				name = "changed-separately"
			}
			for i := range cloud.items {
				if cloud.items[i].Token == "created-folder" {
					cloud.items[i].Name = name
				}
			}
			if err := engine.syncNamespace(bg); !errors.Is(err, model.ErrUnknownResult) {
				t.Fatal("still awaiting the original outcome", err)
			}
			after, err := s.NamespaceJournal(bg, id)
			if err != nil || after.Online == nil || after.Online.First == nil || after.Online.Last == nil {
				t.Fatal("expected durable latest observation", err)
			}
			last := after.Online.Last
			want := "mkdir_still_temporary"
			if wrongName {
				want = "unclassified_error"
			}
			if last.Cause != want || last.Outcome != "dispatched_unconfirmed" || before.Online.First.ID != after.Online.First.ID {
				t.Fatal("incorrect observed diagnosis or lost original failure", last.Cause, last.Outcome)
			}
			if !wrongName && (last.Phase != "namespace_verify" || last.Action != "observe_only") {
				t.Fatal("verified temporary name should remain readback-only", last.Phase, last.Action)
			}
			if !after.ActionPending || !after.Dispatched || !after.Completed["create_folder"] || after.Completed["rename"] || cloud.folders != 1 || cloud.renames != 1 {
				t.Fatal("diagnostic altered original operation or replayed a cloud mutation")
			}
		})
	}
}
