package ai

import (
	"context"
	"fmt"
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

func TestAIRetentionCompactsSuccessfulModelBodiesAndPassiveQueue(t *testing.T) {
	ctx := context.Background()
	r, err := OpenRepository(pipelineDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	task, err := r.Enqueue(ctx, model.AITarget{EntryID: "old"}, "x", "a")
	if err != nil {
		t.Fatal(err)
	}
	task.State = "completed"
	task.Receipt = &model.AIApplyReceipt{RequestID: "undo-ref"}
	task.Capture = &model.AICapture{Sources: []model.AISource{{Body: []byte("private business text")}}}
	task.Response = &model.AIResponse{Patches: []model.AIPatch{{Replacement: "private candidate"}}, Summary: "explanation"}
	task, err = r.SaveTask(ctx, task)
	if err != nil {
		t.Fatal(err)
	}
	if err = r.Prune(ctx, time.Now().Add(8*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	compact, err := r.Task(ctx, task.ID)
	if err != nil || compact.Receipt == nil || compact.Capture != nil || len(compact.Response.Patches) != 0 {
		t.Fatal("successful history retained full model bodies or lost undo", err)
	}
	for i := 0; i < 20; i++ {
		p, er := r.EnqueueWithLimit(ctx, model.AITarget{EntryID: model.EntryID(fmt.Sprint(i))}, "x", fmt.Sprint(i), 20)
		if er != nil {
			t.Fatal(er)
		}
		p.State = "verifying"
		p.Apply = &model.AIApplyRequest{RequestID: "pending"}
		if _, er = r.SaveTask(ctx, p); er != nil {
			t.Fatal(er)
		}
	}
	if _, err = r.EnqueueWithLimit(ctx, model.AITarget{EntryID: "new"}, "x", "new", 20); err != nil {
		t.Fatal("passive readback exhausted active queue", err)
	}
}
