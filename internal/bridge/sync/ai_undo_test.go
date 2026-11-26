package syncer

import (
	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/model"
	"strings"
	"testing"
)

func TestAIUndoPreservesNewEdits(t *testing.T) {
	e, en, apply, source, _ := aiPlanFixture(t)
	defer e.store.Close()
	receipt, err := e.ApplyAIPlan(bg, apply)
	if err != nil {
		t.Fatal(err)
	}
	if err = e.SyncEntry(bg, en.ID); err != nil {
		t.Fatal(err)
	}
	_, _, err = e.store.Stage(bg, en.ID, nil, strings.NewReader("alpha local and remote\n\nbeta two\n\nnew user paragraph\n"))
	if err != nil {
		t.Fatal(err)
	}
	capture, err := e.CaptureAI(bg, model.AITarget{MountID: en.MountID, EntryID: en.ID})
	if err != nil {
		t.Fatal(err)
	}
	request := model.AIUndoRequest{RequestID: uuid.NewString(), OriginalRequestID: receipt.RequestID, Expected: capture.Expected}
	undone, err := e.UndoAIPlan(bg, request)
	if err != nil {
		t.Fatal(err)
	}
	again, err := e.UndoAIPlan(bg, request)
	if err != nil || again != undone {
		t.Fatal("undo duplicate", again, err)
	}
	if err = e.SyncEntry(bg, en.ID); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(source.xml, "alpha local") || strings.Contains(source.xml, "and remote") || !strings.Contains(source.xml, "new user paragraph") {
		t.Fatal(source.xml)
	}
}
