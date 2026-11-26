package ai

import (
	"strings"
	"testing"

	"github.com/rclone/rclone/internal/bridge/config"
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
func TestAIMergePreservesIndependentRemoteChange(t *testing.T) {
	c := mergeCapture(t, "amount 100\n\nold contact\n", "amount 120\n\nold contact\n", "amount 110\n\nnew contact\n")
	response := wholePatch(c, "amount 120\n\nnew contact\n")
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
