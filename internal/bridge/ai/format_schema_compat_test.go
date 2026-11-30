package ai

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/rclone/rclone/internal/bridge/model"
)

func TestLearnedCompositionDoesNotExpandResponsesV1(t *testing.T) {
	t.Run("published schema keeps persisted operators private", func(t *testing.T) {
		properties := decisionSchema()["properties"].(map[string]any)
		proposal := properties["rule_proposal"].(map[string]any)["anyOf"].([]any)[0].(map[string]any)
		fields := proposal["properties"].(map[string]any)
		required := proposal["required"].([]string)
		if fields["format_steps"] != nil || slices.Contains(required, "format_steps") {
			t.Fatal("program-owned operators appeared in the already deployed v1 Responses schema")
		}
	})
	const rule = `{"id":"rule","version":1,"kind":"format","mount_id":"mount","entry_id":"entry","node_kind":"docx","context":"paragraph","source":"<mark>","opcode":"unwrap_supported_inline_preserve_text","negative_contexts":[],"actions":[]}`
	learn := strings.Replace(goodDecision, `"task_kind":"diagnose"`, `"task_kind":"learn_rule"`, 1)
	t.Run("legacy response remains valid", func(t *testing.T) {
		response := strings.Replace(learn, `"rule_proposal":null`, `"rule_proposal":`+rule, 1)
		got, err := parseDecision([]byte(response), "learn_rule")
		if err != nil || got.Rule == nil || got.Rule.ID != "rule" {
			t.Fatalf("strict v1 rejected an existing provider reply: %v", err)
		}
	})
	t.Run("provider cannot submit persisted operators", func(t *testing.T) {
		withOperators := strings.TrimSuffix(rule, "}") + `,"format_steps":[{"opcode":"opaque","source":"private value"}]}`
		response := strings.Replace(learn, `"rule_proposal":null`, `"rule_proposal":`+withOperators, 1)
		_, err := parseDecision([]byte(response), "learn_rule")
		var rejected *Error
		if !errors.As(err, &rejected) || rejected.Feedback == nil || rejected.Feedback.Code != "unknown_field" ||
			rejected.Feedback.Field != "rule_proposal" || strings.Contains(err.Error(), "private value") {
			t.Fatalf("model-provided operators were accepted or leaked: %v", err)
		}
	})
	t.Run("durable rule still round-trips operators", func(t *testing.T) {
		want := model.AILearnedRule{Version: 2, FormatSteps: []model.AIFormatOperator{{Opcode: "local", Source: "fixed"}}}
		data, err := json.Marshal(want)
		if err != nil {
			t.Fatal(err)
		}
		var got model.AILearnedRule
		if err := json.Unmarshal(data, &got); err != nil || !slices.Equal(got.FormatSteps, want.FormatSteps) {
			t.Fatalf("wire filtering removed durable rule data: %v", err)
		}
	})
}
