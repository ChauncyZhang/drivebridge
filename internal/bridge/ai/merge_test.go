package ai

import (
	"strings"
	"testing"

	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/markdown"
	"github.com/rclone/rclone/internal/bridge/model"
)

func mergeCapture(t *testing.T, base, local, remote string) model.AICapture {
	t.Helper()
	c, _, err := BuildContext(model.AIExpected{}, map[string][]byte{"base": []byte(base), "local": []byte(local), "remote": []byte(remote)}, nil, 64<<10)
	if err != nil {
		t.Fatal(err)
	}
	return c
}
func wholePatch(c model.AICapture, replacement string) model.AIResponse {
	var local model.AISource
	for _, s := range c.Sources {
		if s.Ref == "local" {
			local = s
		}
	}
	return model.AIResponse{SchemaVersion: "1", Kind: "merge", Assessment: "repairable", Patches: []model.AIPatch{{Range: model.AISourceRange{SourceRef: "local", End: len(local.Body)}, BeforeSHA256: local.SHA256, Replacement: replacement}}, Decisions: []model.AIDecision{{HunkID: "conflict", Choice: "selected_local", Sources: []model.AISourceRange{{SourceRef: "local", End: len(local.Body)}}, Discarded: []model.AISourceRange{{SourceRef: "remote", End: len(c.Sources[2].Body)}}}}}
}
func TestAIMergeChoosesExistingFacts(t *testing.T) {
	c := mergeCapture(t, "amount 100\n", "amount 120\n", "amount 110\n")
	if _, err := ValidateProposal(c, wholePatch(c, "amount 115\n"), config.DefaultAISettings()); err == nil {
		t.Fatal("invented compromise accepted")
	}
	got, err := ValidateProposal(c, wholePatch(c, "amount 120\n"), config.DefaultAISettings())
	if err != nil || string(got.Body) != "amount 120\n" {
		t.Fatalf("valid autonomous choice rejected: %+v %v", got, err)
	}
}

func TestAIMergePreservesNewLocalNumericIntent(t *testing.T) {
	c := mergeCapture(t, "amount 100\n", "amount 120\n", "amount 110\n")
	r := wholePatch(c, "amount 110\n")
	r.Decisions[0].Choice = "selected_remote"
	r.Decisions[0].Sources = []model.AISourceRange{{SourceRef: "remote", End: len("amount 110\n")}}
	r.Decisions[0].Discarded = []model.AISourceRange{{SourceRef: "local", End: len("amount 120\n")}}
	if _, err := ValidateProposal(c, r, config.DefaultAISettings()); err == nil {
		t.Fatal("default local-intent policy silently discarded new local amount")
	}
}

func TestAIMergeEditedDraftSupersedesEarlierLocalIntent(t *testing.T) {
	c := mergeCapture(t, "heading\n\namount 100\n", "heading\n\namount 120\n", "heading\n\namount 100\n")
	draft := []byte("heading\n\namount 130\n")
	c.DraftEdited = true
	c.Sources = append(c.Sources, model.AISource{Ref: "draft", Side: "draft", Body: draft, SHA256: hashBytes(draft), Complete: true})
	r := model.AIResponse{SchemaVersion: "1", Kind: "merge", Assessment: "repairable", Patches: []model.AIPatch{{Range: model.AISourceRange{SourceRef: "draft", End: len(draft)}, BeforeSHA256: hashBytes(draft), Replacement: string(draft)}}, Decisions: []model.AIDecision{{HunkID: "edited-draft", Choice: "selected_local", Sources: []model.AISourceRange{{SourceRef: "draft", End: len(draft)}}}}}
	if _, err := ValidateProposal(c, r, config.DefaultAISettings()); err != nil {
		t.Fatal("earlier local value overrode the user's newer draft", err)
	}
}
func TestAIMergePreservesIndependentRemoteChange(t *testing.T) {
	c := mergeCapture(t, "amount 100\n\nold contact\n", "amount 120\n\nold contact\n", "amount 110\n\nnew contact\n")
	response := wholePatch(c, "amount 120\n\nnew contact\n")
	response.Decisions = append(response.Decisions, model.AIDecision{Choice: "preserved", Sources: []model.AISourceRange{{SourceRef: "remote", Start: 12, End: 24}}})
	got, err := ValidateProposal(c, response, config.DefaultAISettings())
	if err != nil || !strings.Contains(string(got.Body), "new contact") {
		t.Fatalf("merge: %+v %v", got, err)
	}
	response.Patches[0].Replacement = "amount 120\n\nold contact\n"
	if _, err = ValidateProposal(c, response, config.DefaultAISettings()); err == nil {
		t.Fatal("independent remote edit silently dropped")
	}
	response = wholePatch(c, "amount 120\n\nnew contact\n")
	response.Patches[0].BeforeSHA256 = "wrong"
	if _, err = ValidateProposal(c, response, config.DefaultAISettings()); err == nil {
		t.Fatal("incorrect source hash accepted")
	}
}

func TestAIMergePreservesAdjacentRemoteEdit(t *testing.T) {
	c := mergeCapture(t, "amount 100\nold contact\n", "amount 120\nold contact\n", "amount 110\nnew contact\n")
	if _, err := ValidateProposal(c, wholePatch(c, "amount 120\nold contact\n"), config.DefaultAISettings()); err == nil {
		t.Fatal("adjacent but independent remote line lost")
	}
}

func TestAIMergeChoiceMustMatchItsSource(t *testing.T) {
	c := mergeCapture(t, "amount 100\n", "amount 120\n", "amount 110\n")
	if _, err := ValidateProposal(c, wholePatch(c, "amount 110\n"), config.DefaultAISettings()); err == nil {
		t.Fatal("selected_local decision published the remote factual value")
	}
}

func TestAILearnsMinimalFormatWithOpaqueResource(t *testing.T) {
	before := []byte("hello <mark>world</mark>\n\n![asset](opaque-resource.png)\n")
	after := []byte("hello world\n\n![asset](opaque-resource.png)\n")
	rules, err := InferFormatRules(markdown.StartupRuleBundle(), before, after, "mount", "entry")
	if err != nil || len(rules) != 1 {
		t.Fatal("known repair was not reusable with byte-exact resource", rules, err)
	}
	if err = EvaluateFormatRule(markdown.StartupRuleBundle(), rules[0], before, []byte("hello world\n\n![asset](other.png)\n")); err == nil {
		t.Fatal("changed resource accepted by learned rule")
	}
}

func TestAIMergeDeleteVersusEditAndBoundaryInsertions(t *testing.T) {
	for _, tc := range []struct{ base, local, remote, bad, good string }{
		{"title\nold\n", "title\n", "title\nnew prose\n", "title\n", "title\nnew prose\n"},
		{"title\nold\n", "title\nnew prose\n", "title\n", "title\n", "title\nnew prose\n"},
		{"old\ntail\n", "local\ntail\n", "extra\nold\ntail\n", "local\ntail\n", "extra\nlocal\ntail\n"},
	} {
		c := mergeCapture(t, tc.base, tc.local, tc.remote)
		if _, err := ValidateProposal(c, wholePatch(c, tc.bad), config.DefaultAISettings()); err == nil {
			t.Errorf("accepted lost edit: %q", tc.bad)
		}
		response := wholePatch(c, tc.good)
		if strings.HasPrefix(tc.remote, "extra\n") {
			response.Decisions = append(response.Decisions, model.AIDecision{Choice: "preserved", Sources: []model.AISourceRange{{SourceRef: "remote", End: 6}}})
		}
		if _, err := ValidateProposal(c, response, config.DefaultAISettings()); err != nil {
			t.Errorf("rejected preserved edit: %q: %v", tc.good, err)
		}
	}
	c := mergeCapture(t, "old\n", "local\n", "remote\n")
	r := model.AIResponse{SchemaVersion: "1", Kind: "merge", Assessment: "repairable"}
	if _, err := ValidateProposal(c, r, config.DefaultAISettings()); err == nil {
		t.Fatal("unaccounted conflict accepted")
	}
}

func TestAIMergeCannotInventInlineCodeOrNonHTTPDestinations(t *testing.T) {
	c := mergeCapture(t, "base\n", "local\n", "remote\n")
	for _, extra := range []string{"`inventedCommand()`", "[contact](mailto:attacker@example.invalid)", "[asset](../private/unknown)", "<script>newCode()</script>"} {
		if _, err := ValidateProposal(c, wholePatch(c, "local\n\n"+extra+"\n"), config.DefaultAISettings()); err == nil {
			t.Fatal("invented protected fact accepted", extra)
		}
	}
}

func TestAIMergeConflictLedgerCannotReferenceUnrelatedContext(t *testing.T) {
	c := mergeCapture(t, "stable\n\nold\n", "stable\n\nlocal choice\n", "stable\n\nremote choice\n")
	r := wholePatch(c, "stable\n\nlocal choice\n")
	r.Decisions[0].Sources = []model.AISourceRange{{SourceRef: "local", End: len("stable\n")}}
	r.Decisions[0].Discarded = nil
	if _, err := ValidateProposal(c, r, config.DefaultAISettings()); err == nil {
		t.Fatal("unrelated paragraph laundered an unaccounted conflict")
	}
}

func TestAIOpaqueReferenceDigitsCannotAuthorizeInventedFacts(t *testing.T) {
	literal := "private-opaque-reference"
	c, _, err := BuildContext(model.AIExpected{}, map[string][]byte{"base": []byte("base " + literal + "\n"), "local": []byte("local " + literal + "\n"), "remote": []byte("remote " + literal + "\n")}, []string{literal}, 64000)
	if err != nil {
		t.Fatal(err)
	}
	var local []byte
	for _, s := range c.Sources {
		if s.Ref == "local" {
			local = s.Body
		}
	}
	number := factNumbers.Find(local)
	if len(number) == 0 {
		t.Fatal("fixture marker lacks numeric hash segment")
	}
	r := wholePatch(c, string(local)+"\namount "+string(number)+"\n")
	if _, err = ValidateProposal(c, r, config.DefaultAISettings()); err == nil {
		t.Fatal("opaque hash digit treated as a sourced business fact")
	}
}
