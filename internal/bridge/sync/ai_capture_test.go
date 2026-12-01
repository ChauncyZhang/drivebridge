package syncer

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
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
	_, unlock, err := e.entryLock(ctx, en.ID)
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

func TestAIDirectoryCaptureBindsOriginalFailureAndKeepsCooldownStable(t *testing.T) {
	s, e, _, en := setup(t, model.KindFile)
	defer s.Close()
	folder, err := s.ObserveEntry(bg, store.Observation{Remote: "folder", Kind: model.KindFolder, Token: "private-directory-token"})
	if err != nil {
		t.Fatal(err)
	}
	settings := config.DefaultAISettings()
	settings.Mode, settings.AllowedMounts = "auto", []model.MountID{en.MountID}
	e.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }
	e.deps.AIRefreshDirectory = func(context.Context, model.EntryID) error { return nil }
	at := time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC)
	e.opt.Now = func() time.Time { return at }
	failure := model.OnlineFailure{SchemaVersion: 1, ID: "same-observation", Cause: "api_error_unknown", APICode: "1061007", Phase: "metadata_lookup", Outcome: "not_dispatched", At: at, RetryAfterSeconds: 60}
	if err = s.RecordDirectoryOnline(bg, folder, &failure); err != nil {
		t.Fatal(err)
	}
	target := model.AITarget{MountID: en.MountID, EntryID: folder.ID}
	first, err := e.CaptureAI(bg, target)
	if err != nil {
		t.Fatal(err)
	}
	scope, err := s.Scope(bg)
	if err != nil {
		t.Fatal(err)
	}
	if first.ResourceHash != hashAIValue([]any{"drivebridge/ai-resource/v1", scope.IdentityHash, folder.Kind, folder.Token}) {
		t.Fatal("directory capture omitted the original provider object key")
	}
	at = at.Add(5 * time.Second)
	second, err := e.CaptureAI(bg, target)
	if err != nil || first.Expected != second.Expected || first.Failure.RetryAfterSeconds == second.Failure.RetryAfterSeconds {
		t.Fatal("countdown changed authoritative binding or fixture did not advance", err)
	}
	failure.APICode = "99991672"
	if err = s.RecordDirectoryOnline(bg, folder, &failure); err != nil {
		t.Fatal(err)
	}
	third, err := e.CaptureAI(bg, target)
	if err != nil || third.Expected.InputHash == first.Expected.InputHash {
		t.Fatal("API code changed without invalidating old diagnostic plan", err)
	}
	for _, source := range third.Sources {
		if strings.Contains(string(source.Body), "private-directory-token") {
			t.Fatal("private identity leaked into diagnostic facts")
		}
	}
}

func TestAIFormatCaptureProvesNoWriteWasDispatched(t *testing.T) {
	s, e, source, en := setup(t, model.KindDocx)
	defer s.Close()
	settings := config.DefaultAISettings()
	settings.Mode = "auto"
	settings.AllowedMounts = []model.MountID{en.MountID}
	e.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }
	_, job, err := s.Stage(bg, en.ID, nil, strings.NewReader("alpha <mark>formatted</mark>\n\nbeta two\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err = e.SyncEntry(bg, en.ID); err == nil || source.writes != 0 {
		t.Fatal("fixture did not fail before mutation", err, source.writes)
	}
	capture, err := e.CaptureAI(bg, model.AITarget{MountID: en.MountID, EntryID: en.ID, JobID: job.ID})
	if err != nil {
		t.Fatal(err)
	}
	scope, err := s.Scope(bg)
	if err != nil {
		t.Fatal(err)
	}
	wantKey := hashAIValue([]any{"drivebridge/ai-resource/v1", scope.IdentityHash, en.Kind, en.Token})
	if en.Token == "" || capture.ResourceHash != wantKey {
		t.Fatalf("capture omitted the exact original object key, got %q", capture.ResourceHash)
	}
	if capture.Failure.Cause != "unsupported_content" || capture.Failure.Outcome != "not_dispatched" {
		t.Fatalf("preflight evidence mislabeled: %+v", capture.Failure)
	}
}

func TestAICaptureNeverRelabelsAnUnknownWrite(t *testing.T) {
	e, en, apply, source, _ := aiPlanFixture(t)
	defer e.store.Close()
	receipt, err := e.ApplyAIPlan(bg, apply)
	if err != nil {
		t.Fatal(err)
	}
	source.loseResponse = true
	source.applyHook = func() { source.readErr = fmt.Errorf("readback unavailable") }
	_ = e.SyncEntry(bg, en.ID)
	source.readErr = nil
	capture, err := e.CaptureAI(bg, model.AITarget{MountID: en.MountID, EntryID: en.ID, JobID: receipt.JobID})
	if err != nil {
		t.Fatal(err)
	}
	if capture.Failure.Outcome != "dispatched_unconfirmed" {
		t.Fatalf("unknown write downgraded: %+v", capture.Failure)
	}
}
