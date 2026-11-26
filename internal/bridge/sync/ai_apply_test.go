package syncer

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
)

func aiPlanFixture(t *testing.T) (*Engine, model.Entry, model.AIApplyRequest, *fixtureCloud, *config.AISettings) {
	t.Helper()
	s, e, source, en := setup(t, model.KindDocx)
	_, job, err := s.Stage(bg, en.ID, nil, strings.NewReader("alpha local\n\nbeta two\n"))
	if err != nil {
		t.Fatal(err)
	}
	source.xml = `<title id="doc">Title</title><p id="a">alpha remote</p><p id="b">beta two</p>`
	source.revision++
	settings := config.DefaultAISettings()
	settings.Mode = "auto"
	settings.PolicyRevision = 1
	settings.AllowedMounts = []model.MountID{en.MountID}
	e.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }
	capture, err := e.CaptureAI(bg, model.AITarget{MountID: en.MountID, EntryID: en.ID, JobID: job.ID, DiagnosticCycle: "cycle"})
	if err != nil {
		t.Fatal(err)
	}
	var local, remote model.AISource
	for _, s := range capture.Sources {
		if s.Ref == "local" {
			local = s
		}
		if s.Ref == "remote" {
			remote = s
		}
	}
	r := model.AIResponse{SchemaVersion: "1", Kind: "merge", Assessment: "repairable", Patches: []model.AIPatch{{Range: model.AISourceRange{SourceRef: "local", End: len(local.Body)}, BeforeSHA256: local.SHA256, Replacement: "alpha local and remote\n\nbeta two\n"}}, Decisions: []model.AIDecision{{HunkID: "paragraph-a", Choice: "combined", Reason: "preserve complementary edits", Sources: []model.AISourceRange{{SourceRef: "local", End: len(local.Body)}, {SourceRef: "remote", End: len(remote.Body)}}}}}
	id := uuid.NewString()
	v, err := e.ValidateAIPlan(bg, model.AIPlanRequest{Expected: capture.Expected, Response: r, RequestID: id})
	if err != nil {
		t.Fatal(err)
	}
	return e, en, model.AIApplyRequest{RequestID: id, ValidationID: v.ID, CandidateHash: v.CandidateHash, Expected: v.Expected}, source, &settings
}
func TestAIApplyDraftCASAndReceipt(t *testing.T) {
	e, en, req, source, _ := aiPlanFixture(t)
	receipt, err := e.ApplyAIPlan(bg, req)
	if err != nil {
		t.Fatal(err)
	}
	again, err := e.ApplyAIPlan(bg, req)
	if err != nil || again != receipt {
		t.Fatalf("duplicate application changed generation: %+v %v", again, err)
	}
	entry, err := e.store.Entry(bg, en.ID)
	if err != nil {
		t.Fatal(err)
	}
	if entry.Generation != req.Expected.Generation+1 {
		t.Fatalf("unexpected generation: %+v", entry)
	}
	journal, err := e.store.Journal(bg, receipt.JobID)
	if err != nil {
		t.Fatal(err)
	}
	if journal.HumanResolution || journal.ResolutionOrigin != "ai" {
		t.Fatal("AI used human authority")
	}
	if err = e.SyncEntry(bg, en.ID); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(source.xml, "alpha local and remote") {
		t.Fatalf("AI content not synchronized: %s", source.xml)
	}
	// A newer save after validation must remain byte-exact, including the draft.
	e, en, req, _, _ = aiPlanFixture(t)
	if _, _, err = e.store.Stage(bg, en.ID, nil, strings.NewReader("new human save")); err != nil {
		t.Fatal(err)
	}
	if _, err = e.ApplyAIPlan(bg, req); err == nil {
		t.Fatal("stale AI proposal accepted")
	}
	current, _ := e.store.Entry(bg, en.ID)
	body, _ := e.read(bg, current.Local)
	if string(body) != "new human save" {
		t.Fatal("new human content overwritten")
	}
}

func TestAIHistoryRetainsProvenance(t *testing.T) {
	e, _, req, _, _ := aiPlanFixture(t)
	defer e.store.Close()
	receipt, err := e.ApplyAIPlan(bg, req)
	if err != nil {
		t.Fatal(err)
	}
	events, err := e.store.HistoryEvents(bg, 0, 500)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, event := range events {
		if event.AI != nil && event.AI.RequestID == receipt.RequestID {
			found = true
			if event.AI.Origin != "ai" || event.AI.DecisionHash == "" {
				t.Fatal(event.AI)
			}
		}
	}
	if !found {
		t.Fatal("AI acceptance not traced in history")
	}
}

func TestAICancelStopsAdmittedNextMutation(t *testing.T) {
	e, en, req, source, _ := aiPlanFixture(t)
	defer e.store.Close()
	if _, err := e.ApplyAIPlan(bg, req); err != nil {
		t.Fatal(err)
	}
	if err := e.store.CancelAIRequest(bg, req.RequestID); err != nil {
		t.Fatal(err)
	}
	writes := source.writes
	_ = e.SyncEntry(bg, en.ID)
	if source.writes != writes {
		t.Fatal("canceled admitted job wrote remotely")
	}
}
func TestAIPolicyRevocationAndInFlight(t *testing.T) {
	e, en, req, source, settings := aiPlanFixture(t)
	if _, err := e.ApplyAIPlan(bg, req); err != nil {
		t.Fatal(err)
	}
	settings.Mode = "off"
	settings.PolicyRevision++
	_ = e.SyncEntry(bg, en.ID)
	if source.writes != 0 {
		t.Fatal("revoked AI policy dispatched mutation")
	}
}

func TestAIPolicyOffStillVerifiesPreviouslyDispatchedWrite(t *testing.T) {
	e, en, req, source, settings := aiPlanFixture(t)
	defer e.store.Close()
	receipt, err := e.ApplyAIPlan(bg, req)
	if err != nil {
		t.Fatal(err)
	}
	source.applyHook = func() {
		settings.Mode = "off"
		settings.PolicyRevision++
		source.readErr = errors.New("temporarily unavailable readback")
	}
	_ = e.SyncEntry(bg, en.ID)
	writes := source.writes
	if writes != 1 {
		t.Fatal("expected one already-dispatched write", writes)
	}
	source.readErr = nil
	if err = e.SyncEntry(bg, en.ID); err != nil {
		t.Fatal(err)
	}
	if source.writes != writes {
		t.Fatal("disabled mode replayed a write")
	}
	proof, err := e.CompletedAIRepair(bg, receipt.RequestID)
	if err != nil || proof.FinalSnapshot == "" {
		t.Fatal("disabled mode failed to record real readback", proof, err)
	}
}
