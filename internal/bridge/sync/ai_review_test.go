package syncer

import (
	"context"
	"errors"
	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"strings"
	"testing"
)

func TestAIFormatReconcilesIndependentRemoteBeforeAdmission(t *testing.T) {
	for _, kind := range []model.Kind{model.KindDocx, model.KindFile} {
		for _, draft := range []bool{false, true} {
			t.Run(string(kind)+"-"+map[bool]string{false: "local", true: "draft"}[draft], func(t *testing.T) {
				s, e, source, en := setup(t, kind)
				defer s.Close()
				settings := config.DefaultAISettings()
				settings.Mode = "auto"
				settings.PolicyRevision = 1
				settings.AllowedMounts = []model.MountID{en.MountID}
				e.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }
				local := "alpha <mark>changed</mark>\n\nbeta two\n"
				fixed := "alpha changed\n\nbeta two\n"
				if kind == model.KindFile {
					local = "<mark>old</mark>\n"
					fixed = "old\n"
					source.file = []byte("old\n\nremote addition\n")
				} else {
					source.xml += `<p id="c">remote addition</p>`
				}
				source.revision++
				current, job, err := s.Stage(bg, en.ID, nil, strings.NewReader(local))
				if err != nil {
					t.Fatal(err)
				}
				target := model.AITarget{MountID: en.MountID, EntryID: en.ID, JobID: job.ID}
				if draft {
					c := model.Conflict{ID: model.ConflictID(uuid.NewString()), EntryID: en.ID, Generation: current.Generation, Base: current.LocalCheckpoint, Local: current.Local, Remote: current.Local, Draft: current.Local, Reason: "conflict"}
					if err = s.SaveConflict(bg, c); err != nil {
						t.Fatal(err)
					}
					if err = s.SaveDraft(bg, c.ID, strings.NewReader(local)); err != nil {
						t.Fatal(err)
					}
					target.ConflictID = c.ID
				}
				capture, err := e.CaptureAI(bg, target)
				if err != nil {
					t.Fatal(err)
				}
				ref := "local"
				if draft {
					ref = "draft"
				}
				var input model.AISource
				for _, v := range capture.Sources {
					if v.Ref == ref {
						input = v
					}
				}
				response := model.AIResponse{SchemaVersion: "1", Kind: "convert", Assessment: "repairable", Patches: []model.AIPatch{{Range: model.AISourceRange{SourceRef: ref, End: len(input.Body)}, BeforeSHA256: input.SHA256, Replacement: fixed}}}
				v, err := e.ValidateAIPlan(bg, model.AIPlanRequest{Expected: capture.Expected, Response: response})
				if err != nil {
					t.Fatal(err)
				}
				desired, err := e.read(bg, v.Desired)
				if err != nil || !strings.Contains(string(desired), "remote addition") {
					t.Fatal("candidate erased captured remote change", string(desired), err)
				}
				receipt, err := e.ApplyAIPlan(bg, model.AIApplyRequest{RequestID: uuid.NewString(), ValidationID: v.ID, CandidateHash: v.CandidateHash, Expected: v.Expected})
				if err != nil {
					t.Fatal(err)
				}
				if err = e.SyncEntry(bg, en.ID); err != nil {
					t.Fatal(err)
				}
				if _, err = e.CompletedAIRepair(bg, receipt.RequestID); err != nil {
					t.Fatal(err)
				}
				final := source.xml
				if kind == model.KindFile {
					final = string(source.file)
				}
				if !strings.Contains(final, "remote addition") {
					t.Fatal("published remote addition lost", final)
				}
			})
		}
	}
}
func TestAICaptureHonorsEntryAndIdentityBeforeCollectingBodies(t *testing.T) {
	e, en, req, _, _ := aiPlanFixture(t)
	defer e.store.Close()
	e.deps.ShouldSync = func(context.Context, model.EntryID) (bool, error) { return false, nil }
	if c, err := e.CaptureAI(bg, req.Expected.Target); err == nil || len(c.Sources) > 0 {
		t.Fatal("excluded entry exported content", en.ID, err)
	}
	e.deps.ShouldSync = nil
	e.deps.CheckIdentity = func(context.Context) error { return model.ErrIdentityChanged }
	if c, err := e.CaptureAI(bg, req.Expected.Target); err == nil || len(c.Sources) > 0 {
		t.Fatal("changed identity exported cached content", err)
	}
}

func TestAIFormatConflictReturnsToAutonomousSemanticPlanning(t *testing.T) {
	s, e, source, en := setup(t, model.KindDocx)
	defer s.Close()
	settings := config.DefaultAISettings()
	settings.Mode = "auto"
	settings.PolicyRevision = 1
	settings.AllowedMounts = []model.MountID{en.MountID}
	e.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }
	_, job, err := s.Stage(bg, en.ID, nil, strings.NewReader("alpha <mark>local choice</mark>\n\nbeta two\n"))
	if err != nil {
		t.Fatal(err)
	}
	source.xml = `<title id="doc">Title</title><p id="a">alpha remote choice</p><p id="b">beta two</p>`
	source.revision++
	capture, err := e.CaptureAI(bg, model.AITarget{MountID: en.MountID, EntryID: en.ID, JobID: job.ID})
	if err != nil {
		t.Fatal(err)
	}
	var local, remote model.AISource
	for _, v := range capture.Sources {
		if v.Ref == "local" {
			local = v
		}
		if v.Ref == "remote" {
			remote = v
		}
	}
	response := model.AIResponse{SchemaVersion: "1", Kind: "convert", Assessment: "repairable", Patches: []model.AIPatch{{Range: model.AISourceRange{SourceRef: "local", End: len(local.Body)}, BeforeSHA256: local.SHA256, Replacement: "alpha local choice\n\nbeta two\n"}}}
	if _, err = e.ValidateAIPlan(bg, model.AIPlanRequest{Expected: capture.Expected, Response: response}); !errors.Is(err, model.ErrAIFormatNeedsMerge) {
		t.Fatal("format/content overlap did not request semantic replanning", err)
	}
	response.Kind = "merge"
	response.Patches[0].Replacement = "alpha local choice and remote choice\n\nbeta two\n"
	response.Decisions = []model.AIDecision{{HunkID: "overlap", Choice: "combined", Reason: "preserve both source choices", Sources: []model.AISourceRange{{SourceRef: "local", End: len(local.Body)}, {SourceRef: "remote", End: len(remote.Body)}}}}
	v, err := e.ValidateAIPlan(bg, model.AIPlanRequest{Expected: capture.Expected, Response: response})
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Losses) == 0 {
		t.Fatal("presentation conversion in merged native target not recorded")
	}
	receipt, err := e.ApplyAIPlan(bg, model.AIApplyRequest{RequestID: uuid.NewString(), ValidationID: v.ID, CandidateHash: v.CandidateHash, Expected: v.Expected})
	if err != nil {
		t.Fatal(err)
	}
	if err = e.SyncEntry(bg, en.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = e.CompletedAIRepair(bg, receipt.RequestID); err != nil || !strings.Contains(source.xml, "local choice and remote choice") {
		t.Fatal("combined repair did not reach actual readback", source.xml, err)
	}
}

func TestAIProtectedReferenceRejectionRequestsCandidateRebuild(t *testing.T) {
	s, e, source, en := plainFileSetup(t, "protected.md", "base ![asset](opaque.png)\n")
	defer s.Close()
	settings := config.DefaultAISettings()
	settings.Mode = "auto"
	settings.PolicyRevision = 1
	settings.AllowedMounts = []model.MountID{en.MountID}
	e.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }
	_, job, err := s.Stage(bg, en.ID, nil, strings.NewReader("local ![asset](opaque.png)\n"))
	if err != nil {
		t.Fatal(err)
	}
	source.file = []byte("remote ![asset](opaque.png)\n")
	capture, err := e.CaptureAI(bg, model.AITarget{MountID: en.MountID, EntryID: en.ID, JobID: job.ID})
	if err != nil {
		t.Fatal(err)
	}
	var local, remote model.AISource
	for _, v := range capture.Sources {
		if v.Ref == "local" {
			local = v
		}
		if v.Ref == "remote" {
			remote = v
		}
	}
	response := model.AIResponse{SchemaVersion: "1", Kind: "merge", Assessment: "repairable", Patches: []model.AIPatch{{Range: model.AISourceRange{SourceRef: "local", End: len(local.Body)}, BeforeSHA256: local.SHA256, Replacement: "local and remote\n"}}, Decisions: []model.AIDecision{{HunkID: "overlap", Choice: "combined", Sources: []model.AISourceRange{{SourceRef: "local", End: len(local.Body)}, {SourceRef: "remote", End: len(remote.Body)}}}}}
	if _, err = e.ValidateAIPlan(bg, model.AIPlanRequest{Expected: capture.Expected, Response: response}); !errors.Is(err, ai.ErrInvalidProposal) {
		t.Fatal("lost resource was misclassified as a worker outage", err)
	}
}
