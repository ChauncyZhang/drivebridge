package ai

import (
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
