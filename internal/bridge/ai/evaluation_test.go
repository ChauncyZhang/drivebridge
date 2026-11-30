package ai

import (
	"github.com/rclone/rclone/internal/bridge/model"
	"os"
	"testing"
)

func TestEvaluationCorpusIsExplicitlySynthetic(t *testing.T) {
	f, err := os.Open("testdata/evaluation/synthetic-120.json")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	corpus, err := LoadEvaluationCorpus(f)
	if err != nil {
		t.Fatal(err)
	}
	if len(corpus.Cases) != 120 || corpus.IndependentlyReviewed {
		t.Fatal("synthetic corpus misrepresented as independent production evidence")
	}
}

func TestEvaluationStopDoesNotInflateAutonomousCompletion(t *testing.T) {
	score := ScoreEvaluation(EvaluationCase{WaitExternal: true}, model.AIResponse{Assessment: "wait_external"})
	if score.Completed {
		t.Fatal("required external wait counted as an autonomous repair")
	}
}
func TestEvaluationRuleReuseNeedsIndependentSecondInput(t *testing.T) {
	c := mergeCapture(t, "hello world\n", "hello <mark>world</mark>\n", "hello world\n")
	r := wholePatch(c, "hello world\n")
	r.Kind = "convert"
	r.Decisions = nil
	score := ScoreEvaluation(EvaluationCase{Kind: "convert", Capture: c, Expected: "hello world\n"}, r)
	if score.RuleReusable {
		t.Fatal("first-example inference counted as second-input rule reuse")
	}
}

func TestReleaseEvaluationRejectsUnstratifiedOrMissingStops(t *testing.T) {
	file, err := os.Open("testdata/evaluation/synthetic-120.json")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	corpus, err := LoadEvaluationCorpus(file)
	if err != nil {
		t.Fatal(err)
	}
	corpus.IndependentlyReviewed = true
	corpus.ReviewReference = "test-only-adjudication"
	if err = ValidateReleaseCorpus(corpus); err == nil {
		t.Fatal("a review flag alone satisfied missing strata/execution coverage")
	}
	for i := range corpus.Cases {
		corpus.Cases[i].Category = "merge"
		corpus.Cases[i].Representative = true
	}
	if err = ValidateReleaseCorpus(corpus); err == nil {
		t.Fatal("one category inflated total corpus into release success")
	}
}
