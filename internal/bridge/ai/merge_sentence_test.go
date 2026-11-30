package ai

import (
	"errors"
	"testing"

	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
)

func TestAIMergeRequiresIdentifiablePhrasesForNewOverlappingLine(t *testing.T) {
	for _, tc := range []struct {
		name, base, local, remote, candidate string
		valid                                bool
	}{
		{"preserve both phrases", "Run locally", "Run locally with audit", "Run locally in staging", "Run locally in staging with audit", true},
		{"preserve both Chinese phrases", "服务待处理", "服务需要审计", "服务需要复查", "服务需要审计与复查", true},
		{"retain exact source", "Rollout is scheduled.", "Rollout is approved.", "Rollout is not approved until review.", "Rollout is approved.", true},
		{"change approval timeline", "Rollout is scheduled.", "Rollout is approved.", "Rollout is not approved until review.", "Rollout is approved, with a review afterward.", false},
		{"separate approval from condition", "Rollout is scheduled.", "Rollout is approved.", "Rollout is not approved until review.", "Rollout is approved and not approved until review.", false},
		{"move negation into other phrase", "System is active.", "System is offline.", "System is not stable.", "System is not offline stable.", false},
		{"drop both changes", "Rollout is scheduled.", "Rollout is approved.", "Rollout is not approved until review.", "Rollout is scheduled.", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			capture := mergeCapture(t, tc.base+"\n", tc.local+"\n", tc.remote+"\n")
			response := wholePatch(capture, tc.candidate+"\n")
			response.Decisions = []model.AIDecision{{Choice: "combined", Sources: []model.AISourceRange{
				{SourceRef: "local", End: len(tc.local) + 1}, {SourceRef: "remote", End: len(tc.remote) + 1},
			}}}
			got, err := ValidateProposal(capture, response, config.DefaultAISettings())
			if tc.valid {
				if err != nil || string(got.Body) != tc.candidate+"\n" {
					t.Fatalf("verified line was rejected: %v", err)
				}
				return
			}
			var feedback *ValidationError
			if !errors.As(err, &feedback) || feedback.Feedback.Code != "overlapping_line_requires_source_phrases" || got.Hash != "" {
				t.Fatalf("unproved line was accepted or returned the wrong feedback: %v", err)
			}
		})
	}
}
