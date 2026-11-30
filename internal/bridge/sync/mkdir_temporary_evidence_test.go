package syncer

import (
	"errors"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
)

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
