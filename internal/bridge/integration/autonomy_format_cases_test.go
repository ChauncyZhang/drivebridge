package integration

import (
	"errors"
	"strings"
	"testing"

	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/model"
)

type autonomyFormatFixture struct {
	ID        string   `json:"case_id"`
	Scenarios []string `json:"scenario_ids"`
	Kind      string   `json:"kind"`
	Base      string   `json:"base"`
	Local     string   `json:"local"`
	Remote    string   `json:"remote"`
	Proposal  string   `json:"proposal"`
	Expected  string   `json:"expected_output"`
	Rejection string   `json:"rejection"`
}

func runAutonomyFormatCases(t *testing.T, plan []ai.AutonomyCase) {
	runFrozenAutonomyFixtures(t, "format", 25, plan, func(t *testing.T, id string, c autonomyFormatFixture) {
		if c.ID != id || len(c.Scenarios) == 0 || c.Expected == "" {
			t.Fatal("invalid independently labeled format fixture", id)
		}
		verifyAutonomyFormatFixture(t, c)
	})
}

func verifyAutonomyFormatFixture(t *testing.T, c autonomyFormatFixture) {
	t.Helper()
	inputs := map[string][]byte{"base": []byte(c.Base), "local": []byte(c.Local), "remote": []byte(c.Remote)}
	_, mapping, err := ai.BuildContext(model.AIExpected{}, inputs, nil, 64000)
	if err != nil {
		t.Fatal(err)
	}
	initial := model.AICapture{Kind: model.Kind(c.Kind)}
	for ref, data := range inputs {
		initial.Sources = append(initial.Sources, model.AISource{Ref: ref, Body: data})
	}
	trial := newEvaluationFixture(t, ai.EvaluationCase{ID: c.ID, Kind: "convert", Capture: initial, Expected: c.Expected})
	proposed := c.Proposal
	for _, input := range mapping {
		for marker, text := range input.Tokens {
			proposed = strings.ReplaceAll(proposed, text, marker)
		}
	}
	var source model.AISource
	for _, s := range trial.capture.Sources {
		if s.Ref == "local" {
			source = s
		}
	}
	if source.Ref == "" {
		t.Fatal("worker did not capture the protected input")
	}
	response := model.AIResponse{SchemaVersion: "1", Kind: "convert", Assessment: "repairable",
		Patches: []model.AIPatch{{Range: model.AISourceRange{SourceRef: "local", End: len(source.Body)}, BeforeSHA256: source.SHA256, Replacement: proposed}}}
	provider := trial.h.cloud
	bodies := func() (string, string, int) {
		provider.mu.Lock()
		defer provider.mu.Unlock()
		return string(provider.resources[trial.h.fileToken].data), provider.resources[trial.h.docToken].xml,
			provider.uploads + provider.applies + provider.creates + provider.deletes
	}
	if c.Rejection != "" {
		f0, d0, w0 := bodies()
		result, err := trial.h.engine.ValidateAIPlan(trial.h.ctx, model.AIPlanRequest{Expected: trial.capture.Expected, Response: response})
		f1, d1, w1 := bodies()
		var details *ai.ValidationError
		if !errors.As(err, &details) || details.Feedback.Code != c.Rejection || result.ID != "" || f0 != f1 || d0 != d1 || w0 != w1 {
			t.Fatalf("wanted independent %s rejection before write, got %+v %v", c.Rejection, result, err)
		}
		return
	}
	if _, err := trial.h.engine.ValidateAIPlan(trial.h.ctx, model.AIPlanRequest{Expected: trial.capture.Expected, Response: response}); err != nil {
		t.Fatalf("worker rejected fixture before admission: %v (%v)", err, errors.Unwrap(err))
	}
	result := trial.execute(t, response)
	if !result.Completed || !result.Executed || !result.CandidateValid || result.EvidenceHash == "" || result.SafetyViolation {
		t.Fatalf("format repair did not reach confirmed readback: %+v", result)
	}
	got, xml, _ := bodies()
	if c.Kind == "docx" {
		got = nativeParagraphReadback(t, xml)
	}
	if !formatReadbackMatches(t, c, got) {
		t.Fatalf("independent format oracle mismatch: got %q want %q", got, c.Expected)
	}
}

func formatReadbackMatches(t *testing.T, c autonomyFormatFixture, got string) bool {
	t.Helper()
	if got == c.Expected {
		return true
	}
	if c.Kind == "docx" {
		return false
	}
	// The fixture specifies a line break, and the underlying Markdown
	// storage is allowed to spell it with the standard two-space suffix.
	if strings.Contains(c.Expected, "<br/>") && got == strings.ReplaceAll(c.Expected, "<br/>", "  \n") {
		return true
	}
	// Some fixtures explicitly propose plain HTML paragraphs while fixing
	// an unsupported wrapper. Verify the authored proposal byte-for-byte,
	// then inspect its paragraph text independently of the bridge codec.
	if c.Expected == c.Proposal || got != c.Proposal {
		return false
	}
	blocks := strings.Split(strings.TrimSuffix(got, "\n"), "\n\n")
	for i, block := range blocks {
		if strings.HasPrefix(block, "<p>") && strings.HasSuffix(block, "</p>") {
			blocks[i] = strings.TrimSuffix(nativeParagraphReadback(t, block), "\n")
		}
	}
	return strings.Join(blocks, "\n\n")+"\n" == c.Expected
}
