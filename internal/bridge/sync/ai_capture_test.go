package syncer

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
)

func TestAICaptureDoesNotHoldEntryLockDuringModelCall(t *testing.T) {
	s, e, _, en := setup(t, model.KindDocx)
	_, job, err := s.Stage(bg, en.ID, nil, strings.NewReader("local edit\n"))
	if err != nil {
		t.Fatal(err)
	}
	settings := config.DefaultAISettings()
	settings.Mode = "auto"
	settings.PolicyRevision = 1
	settings.AllowedMounts = []model.MountID{en.MountID}
	e.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }
	capture, err := e.CaptureAI(bg, model.AITarget{MountID: en.MountID, EntryID: en.ID, JobID: job.ID, DiagnosticCycle: "cycle"})
	if err != nil {
		t.Fatal(err)
	}
	if len(capture.Sources) < 3 || capture.Expected.Bundle.ID == "" {
		t.Fatalf("incomplete immutable capture: %+v", capture)
	}
	ctx, cancel := context.WithTimeout(bg, time.Second)
	defer cancel()
	unlock, err := e.entryLock(ctx, en.ID)
	if err != nil {
		t.Fatalf("capture kept entry lock while waiting for model: %v", err)
	}
	unlock()
	if _, _, err = s.Stage(ctx, en.ID, nil, strings.NewReader("new human save\n")); err != nil {
		t.Fatal(err)
	}
	if capture.Expected.Generation == 0 {
		t.Fatal("generation not captured")
	}
}
