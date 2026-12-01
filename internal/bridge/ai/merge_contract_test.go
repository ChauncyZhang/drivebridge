package ai

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
)

func nativeMergeCapture(t *testing.T) model.AICapture {
	t.Helper()
	return mergeCapture(t,
		"AI merge amount 100\n\nLocal note baseline\n\nRemote note baseline\n\nPreserved paragraph keep this\n",
		"AI merge amount 120\n\nLocal note LOCAL-ONLY\n\nRemote note baseline\n\nPreserved paragraph keep this\n",
		"AI merge amount 110\n\nLocal note baseline\n\nRemote note REMOTE\\-ONLY\n\nPreserved paragraph keep this\n")
}

func TestMergeInputProvidesExactConflictAndIndependentRanges(t *testing.T) {
	raw, err := marshalDecisionInput(DecisionRequest{Kind: "merge", Capture: nativeMergeCapture(t)})
	if err != nil {
		t.Fatal(err)
	}
	var wire struct {
		Changes []struct {
			ID        string              `json:"hunk_id"`
			Range     model.AISourceRange `json:"range"`
			Base      model.AISourceRange `json:"base_range"`
			Conflicts []string            `json:"conflicts_with"`
		} `json:"merge_changes"`
	}
	if err = json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	if len(wire.Changes) != 4 {
		t.Fatalf("model must receive four program-computed changes, got %s", raw)
	}
	wantRanges := []model.AISourceRange{{SourceRef: "local", End: 20}, {SourceRef: "local", Start: 21, End: 43}, {SourceRef: "remote", End: 20}, {SourceRef: "remote", Start: 42, End: 67}}
	wantBase := []model.AISourceRange{{SourceRef: "base", End: 20}, {SourceRef: "base", Start: 21, End: 41}, {SourceRef: "base", End: 20}, {SourceRef: "base", Start: 42, End: 63}}
	wantConflicts := [][]string{{"remote-1"}, {}, {"local-1"}, {}}
	for i, c := range wire.Changes {
		if c.Range != wantRanges[i] || c.Base != wantBase[i] || !reflect.DeepEqual(c.Conflicts, wantConflicts[i]) {
			t.Fatalf("change %d: %+v; want %+v %+v %v", i, c, wantRanges[i], wantBase[i], wantConflicts[i])
		}
	}
}

func TestRealMergeCandidateGetsActionableSideAndCoverageFeedback(t *testing.T) {
	c := nativeMergeCapture(t)
	r := wholePatch(c, "AI merge amount 120\n\nLocal note LOCAL-ONLY\n\nRemote note REMOTE\\-ONLY\n\nPreserved paragraph keep this\n")
	// The real model included base as selected-local evidence and omitted the
	// newline from the conflicting range, despite producing the correct body.
	r.Decisions = []model.AIDecision{{Choice: "selected_local", Sources: []model.AISourceRange{{SourceRef: "base", End: 19}, {SourceRef: "local", End: 19}}, Discarded: []model.AISourceRange{{SourceRef: "remote", End: 19}}}}
	check := func(code, field string) {
		t.Helper()
		_, err := ValidateProposal(c, r, config.DefaultAISettings())
		var detail *ValidationError
		if !errors.Is(err, ErrInvalidProposal) || !errors.As(err, &detail) || detail.Feedback.Code != code || detail.Feedback.Field != field {
			t.Fatalf("expected %s at %s, got %v", code, field, err)
		}
	}
	check("decision_source_side_mismatch", "decisions[0].sources[0]")
	r.Decisions[0].Sources = r.Decisions[0].Sources[1:]
	check("conflict_range_not_covered", "decisions")
	r.Decisions[0].Sources[0].End = 20
	r.Decisions[0].Discarded[0].End = 20
	r.Decisions = append(r.Decisions, model.AIDecision{Choice: "combined", Sources: []model.AISourceRange{{SourceRef: "local", Start: 21, End: 43}, {SourceRef: "remote", Start: 42, End: 67}}})
	got, err := ValidateProposal(c, r, config.DefaultAISettings())
	if err != nil || string(got.Body) != r.Patches[0].Replacement {
		t.Fatal("correct body and full decision ranges must pass", err)
	}
	// Giving useful feedback must not admit a factual compromise or loss of a
	// separately changed remote paragraph.
	for _, bad := range []string{
		"AI merge amount 115\n\nLocal note LOCAL-ONLY\n\nRemote note REMOTE\\-ONLY\n\nPreserved paragraph keep this\n",
		"AI merge amount 120\n\nLocal note LOCAL-ONLY\n\nRemote note baseline\n\nPreserved paragraph keep this\n",
	} {
		r.Patches[0].Replacement = bad
		if _, err = ValidateProposal(c, r, config.DefaultAISettings()); err == nil {
			t.Fatal("feedback relaxed source/content checks")
		}
	}
}

func TestMergeInputRangesFollowEditedUTF8Draft(t *testing.T) {
	c := mergeCapture(t, "金额 100\n", "金额 120\n", "金额 110\n")
	draft := []byte("金额 130\n")
	c.DraftEdited = true
	c.Sources = append(c.Sources, model.AISource{Ref: "draft", Body: draft, SHA256: hashBytes(draft)})
	raw, err := marshalDecisionInput(DecisionRequest{Kind: "merge", Capture: c})
	if err != nil {
		t.Fatal(err)
	}
	var wire struct {
		Changes []struct {
			Range model.AISourceRange `json:"range"`
		} `json:"merge_changes"`
	}
	if err = json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	if len(wire.Changes) != 2 || wire.Changes[0].Range != (model.AISourceRange{SourceRef: "draft", End: 11}) || wire.Changes[1].Range != (model.AISourceRange{SourceRef: "remote", End: 11}) {
		t.Fatalf("model got character offsets or superseded local ranges: %s", raw)
	}
}

func TestMergeRejectsPartiallyConflictingCompoundDiscard(t *testing.T) {
	c := mergeCapture(t, "amount 100\nold note\n", "amount 120\nold note\n", "amount 110\nnew note\nextra note\n")
	raw, marshalErr := marshalDecisionInput(DecisionRequest{Kind: "merge", Capture: c})
	var wire struct {
		Changes []struct {
			Ambiguous bool `json:"ambiguous_overlap"`
		} `json:"merge_changes"`
	}
	if marshalErr != nil || json.Unmarshal(raw, &wire) != nil || len(wire.Changes) != 2 || !wire.Changes[1].Ambiguous {
		t.Fatalf("compound ambiguity must reach the model before it proposes a discard: %s %v", raw, marshalErr)
	}
	r := wholePatch(c, "amount 120\nold note\n")
	_, err := ValidateProposal(c, r, config.DefaultAISettings())
	if !errors.Is(err, ErrInvalidProposal) {
		t.Fatal("discarding a whole compound conflict lost independent remote lines", err)
	}
}

func TestMergeDecisionRangeErrorsIdentifyUTF8AndOutOfBoundsFields(t *testing.T) {
	c := mergeCapture(t, "金额 100\n", "金额 120\n", "金额 110\n")
	for _, tc := range []struct {
		field string
		bad   model.AISourceRange
	}{
		{"sources", model.AISourceRange{SourceRef: "local", End: 1}},
		{"discarded", model.AISourceRange{SourceRef: "remote", End: 12}},
	} {
		t.Run(tc.field, func(t *testing.T) {
			r := wholePatch(c, "金额 120\n")
			if tc.field == "sources" {
				r.Decisions[0].Sources[0] = tc.bad
			} else {
				r.Decisions[0].Discarded[0] = tc.bad
			}
			_, err := ValidateProposal(c, r, config.DefaultAISettings())
			var detail *ValidationError
			if !errors.Is(err, ErrInvalidProposal) || !errors.As(err, &detail) || detail.Feedback.Code != "invalid_decision_source_range" || detail.Feedback.Field != "decisions[0]."+tc.field+"[0]" {
				t.Fatalf("invalid byte range got generic feedback: %v", err)
			}
		})
	}
}

func TestMergeLedgerRequiresIndependentChangeProvenance(t *testing.T) {
	c := nativeMergeCapture(t)
	r := wholePatch(c, "AI merge amount 120\n\nLocal note LOCAL-ONLY\n\nRemote note REMOTE\\-ONLY\n\nPreserved paragraph keep this\n")
	r.Decisions = []model.AIDecision{{Choice: "selected_local", Sources: []model.AISourceRange{{SourceRef: "local", End: 20}}, Discarded: []model.AISourceRange{{SourceRef: "remote", End: 20}}}}
	if _, err := ValidateProposal(c, r, config.DefaultAISettings()); !errors.Is(err, ErrInvalidProposal) {
		t.Fatal("independent changes lacked provenance", err)
	}
	r.Decisions = append(r.Decisions, model.AIDecision{Choice: "combined", Sources: []model.AISourceRange{{SourceRef: "local", Start: 21, End: 43}, {SourceRef: "remote", Start: 42, End: 67}}})
	if _, err := ValidateProposal(c, r, config.DefaultAISettings()); err != nil {
		t.Fatal("complete independent-change provenance rejected", err)
	}
}
