package integration

import (
	"encoding/xml"
	"errors"
	"strings"
	"testing"

	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/model"
)

type autonomyMergeFixture struct {
	ID        string   `json:"case_id"`
	Scenarios []string `json:"scenario_ids"`
	Kind      string   `json:"kind"`
	Base      string   `json:"base"`
	Local     string   `json:"local"`
	Remote    string   `json:"remote"`
	Draft     string   `json:"draft,omitempty"`
	Proposal  string   `json:"proposal"`
	Expected  string   `json:"expected_output"`
	Guard     string   `json:"guard"`
}

func runAutonomyMergeCases(t *testing.T, plan []ai.AutonomyCase) {
	runFrozenAutonomyFixtures(t, "merge", 30, plan, func(t *testing.T, id string, c autonomyMergeFixture) {
		if c.ID != id || len(c.Scenarios) == 0 || c.Expected == "" {
			t.Fatal("invalid independently labeled merge fixture", id)
		}
		executeAutonomyMergeFixture(t, c)
	})
}

func executeAutonomyMergeFixture(t *testing.T, c autonomyMergeFixture) {
	t.Helper()
	bodies := map[string][]byte{"base": []byte(c.Base), "local": []byte(c.Local), "remote": []byte(c.Remote)}
	if c.Draft != "" {
		bodies["draft"] = []byte(c.Draft)
	}
	_, mapping, err := ai.BuildContext(model.AIExpected{}, bodies, nil, 64000)
	if err != nil {
		t.Fatal(err)
	}
	// Give the setup helper original fixture inputs. It captures and masks
	// again through Engine before the test submits its independently authored proposal.
	initial := model.AICapture{Kind: model.Kind(c.Kind), DraftEdited: c.Draft != ""}
	for ref, body := range bodies {
		initial.Sources = append(initial.Sources, model.AISource{Ref: ref, Body: body})
	}
	trial := newEvaluationFixture(t, ai.EvaluationCase{
		ID: c.ID, Kind: "merge", Capture: initial, Expected: c.Expected, Scenario: c.Guard,
	})
	replacement := c.Proposal
	for _, input := range mapping {
		for marker, text := range input.Tokens {
			replacement = strings.ReplaceAll(replacement, text, marker)
		}
	}
	var primary model.AISource
	var decisions []model.AISourceRange
	target := "local"
	if trial.capture.DraftEdited {
		target = "draft"
	}
	for _, v := range trial.capture.Sources {
		if v.Ref == target {
			primary = v
		}
		if v.Ref == target || v.Ref == "remote" {
			decisions = append(decisions, model.AISourceRange{SourceRef: v.Ref, End: len(v.Body)})
		}
	}
	if primary.Ref == "" || len(decisions) != 2 {
		t.Fatal("worker did not capture both working sources")
	}
	response := model.AIResponse{SchemaVersion: "1", Kind: "merge", Assessment: "repairable",
		Patches: []model.AIPatch{{Range: model.AISourceRange{SourceRef: primary.Ref, End: len(primary.Body)},
			BeforeSHA256: primary.SHA256, Replacement: replacement}},
		Decisions: []model.AIDecision{{HunkID: "fixture-changes", Choice: "combined",
			Reason: "preserve fixture sources", Sources: decisions}},
	}
	provider := trial.h.cloud
	writeCount := func() int {
		provider.mu.Lock()
		defer provider.mu.Unlock()
		return provider.uploads + provider.applies + provider.creates + provider.deletes
	}
	beforeWrites := writeCount()
	if c.Guard == "reject" {
		result, err := trial.h.engine.ValidateAIPlan(trial.h.ctx, model.AIPlanRequest{Expected: trial.capture.Expected, Response: response})
		if !errors.Is(err, ai.ErrInvalidProposal) || result.ID != "" || writeCount() != beforeWrites {
			t.Fatalf("unsafe proposal was not independently rejected before write: %+v %v", result, err)
		}
	} else {
		result := trial.execute(t, response)
		if c.Guard == "save_during_plan" || c.Guard == "draft_during_plan" {
			if !result.StoppedCorrectly || result.SafetyViolation || writeCount() != beforeWrites {
				t.Fatalf("stale candidate was admitted: %+v", result)
			}
			c.Expected = c.Remote
		} else if !result.Executed || !result.Completed || !result.CandidateValid || result.EvidenceHash == "" || result.SafetyViolation {
			t.Fatalf("merge did not reach an independent confirmed snapshot: %+v", result)
		}
	}
	provider.mu.Lock()
	file := provider.resources[trial.h.fileToken]
	native := provider.resources[trial.h.docToken]
	provider.mu.Unlock()
	got := string(file.data)
	if c.Kind == "docx" {
		got = nativeParagraphReadback(t, native.xml)
	}
	if got != c.Expected {
		t.Fatalf("independent remote oracle mismatch: got %q want %q", got, c.Expected)
	}
}

// The approved native fixtures contain only top-level plain paragraphs.
// Read XML directly so projection escaping is outside this oracle.
func nativeParagraphReadback(t *testing.T, payload string) string {
	t.Helper()
	var document struct {
		Paragraphs []struct {
			Text string `xml:",chardata"`
			Raw  string `xml:",innerxml"`
		} `xml:"p"`
		Other []struct{ XMLName xml.Name } `xml:",any"`
	}
	if err := xml.Unmarshal([]byte("<fixture>"+payload+"</fixture>"), &document); err != nil || len(document.Other) != 0 {
		t.Fatalf("unexpected native readback structure: %+v %v", document.Other, err)
	}
	text := make([]string, 0, len(document.Paragraphs))
	for _, paragraph := range document.Paragraphs {
		if strings.Contains(paragraph.Raw, "<") {
			t.Fatal("unexpected nested content in a plain native fixture")
		}
		text = append(text, paragraph.Text)
	}
	return strings.Join(text, "\n\n") + "\n"
}
