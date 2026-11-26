package ai

import (
	"context"
	"github.com/rclone/rclone/internal/bridge/model"
	"testing"
	"time"
)

func TestAIRetentionCannotDeleteActiveEvidence(t *testing.T) {
	ctx := context.Background()
	r, err := OpenRepository(pipelineDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	old, _ := r.Enqueue(ctx, model.AITarget{EntryID: "old"}, "x", "a")
	old.State = "stopped"
	old, _ = r.SaveTask(ctx, old)
	active, _ := r.Enqueue(ctx, model.AITarget{EntryID: "active"}, "x", "b")
	protected, _ := r.Enqueue(ctx, model.AITarget{EntryID: "confirmed"}, "x", "c")
	protected.State = "completed"
	protected.Receipt = &model.AIApplyReceipt{RequestID: "protected"}
	protected, _ = r.SaveTask(ctx, protected)
	if err = r.Prune(ctx, time.Now().Add(8*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err = r.Task(ctx, old.ID); err != ErrNotFound {
		t.Fatal("unreferenced terminal task retained", err)
	}
	for _, id := range []string{active.ID, protected.ID} {
		if _, err = r.Task(ctx, id); err != nil {
			t.Fatal("protected evidence deleted", id, err)
		}
	}
}
