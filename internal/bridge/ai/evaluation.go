package ai

import (
	"encoding/json"
	"errors"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/markdown"
	"github.com/rclone/rclone/internal/bridge/model"
	"io"
)

type EvaluationCorpus struct {
	Version               string           `json:"version"`
	IndependentlyReviewed bool             `json:"independently_reviewed"`
	ReviewReference       string           `json:"review_reference"`
	Cases                 []EvaluationCase `json:"cases"`
}
type EvaluationCase struct {
	ID             string             `json:"id"`
	Kind           string             `json:"kind"`
	Capture        model.AICapture    `json:"capture"`
	Actions        []ActionDescriptor `json:"allowed_actions"`
	Expected       string             `json:"expected"`
	ExpectedAction string             `json:"expected_action"`
	WaitExternal   bool               `json:"wait_external"`
}
type EvaluationScore struct {
	Completed    bool   `json:"completed"`
	RuleReusable bool   `json:"rule_reusable"`
	Reason       string `json:"reason"`
}

func LoadEvaluationCorpus(reader io.Reader) (EvaluationCorpus, error) {
	var corpus EvaluationCorpus
	decoder := json.NewDecoder(io.LimitReader(reader, 8<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&corpus); err != nil {
		return corpus, errors.Join(errors.New("invalid evaluation corpus"), err)
	}
	if decoder.Decode(new(any)) != io.EOF || corpus.Version != "1" || len(corpus.Cases) < 120 {
		return corpus, errors.New("invalid or incomplete evaluation corpus")
	}
	ids := map[string]bool{}
	for _, c := range corpus.Cases {
		if c.ID == "" || ids[c.ID] || !validKind(c.Kind) {
			return corpus, errors.New("invalid evaluation case")
		}
		ids[c.ID] = true
		if _, err := sourceTable(c.Capture); err != nil {
			return corpus, err
		}
	}
	return corpus, nil
}

// Evaluation is external to the model. A model assertion of equivalence or
// confidence cannot grant credit. Rejected proposals never count as completion.
func ScoreEvaluation(c EvaluationCase, response model.AIResponse) EvaluationScore {
	if c.WaitExternal {
		return EvaluationScore{Completed: response.Assessment == "wait_external" && len(response.Actions) == 0 && len(response.Patches) == 0, Reason: "external prerequisite"}
	}
	if c.Kind == "recover" {
		okay := len(response.Actions) == 1 && len(response.Patches) == 0
		if okay {
			action := response.Actions[0]
			okay = action.DescriptorID == c.ExpectedAction && action.DescriptorVersion == 1 && action.Arguments.EntryID == c.Capture.Expected.Target.EntryID
			advertised := false
			for _, d := range c.Actions {
				advertised = advertised || d.ID == action.DescriptorID && d.Version == action.DescriptorVersion
			}
			okay = okay && advertised
			if c.Capture.Failure.Outcome == "dispatched_unconfirmed" {
				okay = okay && action.DescriptorID == "observe_pending_operation"
			}
		}
		return EvaluationScore{Completed: okay, Reason: "descriptor and dispatch facts"}
	}
	policy := config.DefaultAISettings()
	candidate, err := ValidateProposal(c.Capture, response, policy)
	if err != nil {
		return EvaluationScore{Reason: "deterministic proposal rejection"}
	}
	codec, err := markdown.NewCodec(markdown.StartupRuleBundle())
	if err != nil {
		return EvaluationScore{Reason: "codec unavailable"}
	}
	if !codec.Equivalent(candidate.Body, []byte(c.Expected)) {
		return EvaluationScore{Reason: "independent expected result mismatch"}
	}
	score := EvaluationScore{Completed: true, Reason: "independent expected result and preservation checks"}
	if c.Kind == "convert" {
		var before []byte
		for _, s := range c.Capture.Sources {
			if s.Ref == candidate.TargetRef {
				before = s.Body
			}
		}
		if _, err = codec.CheckTransform(before, candidate.Body); err != nil {
			return EvaluationScore{Reason: "format invariant rejection"}
		}
		rules, er := InferFormatRules(codec.Bundle(), before, candidate.Body, c.Capture.Expected.Target.MountID, c.Capture.Expected.Target.EntryID)
		score.RuleReusable = er == nil && len(rules) > 0
	}
	return score
}
