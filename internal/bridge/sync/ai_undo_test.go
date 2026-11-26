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

func TestAIUndoKeepsNewerConflictDraft(t *testing.T) {
	e, en, req, source, _ := aiPlanFixture(t)
	defer e.store.Close()
	receipt, err := e.ApplyAIPlan(bg, req)
	if err != nil {
		t.Fatal(err)
	}
	if err = e.SyncEntry(bg, en.ID); err != nil {
		t.Fatal(err)
	}
	current, _, err := e.store.Stage(bg, en.ID, nil, strings.NewReader("alpha local and remote\n\nbeta two\n"))
	if err != nil {
		t.Fatal(err)
	}
	c := model.Conflict{ID: model.ConflictID(uuid.NewString()), EntryID: en.ID, Generation: current.Generation, Base: current.LocalCheckpoint, Local: current.Local, Remote: current.Local, Draft: current.Local, Reason: "conflict"}
	if err = e.store.SaveConflict(bg, c); err != nil {
		t.Fatal(err)
	}
	if err = e.store.SaveDraft(bg, c.ID, strings.NewReader("alpha local and remote\n\nbeta two\n\ndraft only edit\n")); err != nil {
		t.Fatal(err)
	}
	capture, err := e.CaptureAI(bg, model.AITarget{MountID: en.MountID, EntryID: en.ID, ConflictID: c.ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = e.UndoAIPlan(bg, model.AIUndoRequest{RequestID: uuid.NewString(), OriginalRequestID: receipt.RequestID, Expected: capture.Expected}); err != nil {
		t.Fatal(err)
	}
	if err = e.SyncEntry(bg, en.ID); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(source.xml, "draft only edit") {
		t.Fatal("undo discarded newer draft", source.xml)
	}
	conflicts, err := e.store.Conflicts(bg)
	if err != nil || len(conflicts) != 0 {
		t.Fatal("compensation did not resolve captured conflict", conflicts, err)
	}
}
