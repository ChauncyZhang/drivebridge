package ai

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"strings"
	"unicode/utf8"

	"github.com/rclone/rclone/internal/bridge/model"
)

func validKind(kind string) bool {
	switch kind {
	case "diagnose", "merge", "convert", "recover", "verify", "learn_rule":
		return true
	}
	return false
}

// The provider uses a stable protocol even when a local persistence struct
// grows program-owned fields. Keep both schema and parser on the same names.
func decisionFieldName(field reflect.StructField) string {
	if field.Tag.Get("ai_response") == "-" {
		return ""
	}
	name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
	if name == "-" {
		return ""
	}
	return name
}

func schemaFor(t reflect.Type) map[string]any {
	if t.Kind() == reflect.Pointer {
		return map[string]any{"anyOf": []any{schemaFor(t.Elem()), map[string]any{"type": "null"}}}
	}
	switch t.Kind() {
	case reflect.Struct:
		properties := map[string]any{}
		required := []string{}
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			name := decisionFieldName(f)
			if name == "" {
				continue
			}
			properties[name] = schemaFor(f.Type)
			required = append(required, name)
		}
		return map[string]any{"type": "object", "properties": properties, "required": required, "additionalProperties": false}
	case reflect.Slice:
		return map[string]any{"type": "array", "items": schemaFor(t.Elem())}
	case reflect.Bool:
		return map[string]any{"type": "boolean"}
	case reflect.Int, reflect.Int64, reflect.Uint32, reflect.Uint64:
		return map[string]any{"type": "integer"}
	default:
		return map[string]any{"type": "string"}
	}
}
func decisionSchema() map[string]any {
	s := schemaFor(reflect.TypeOf(model.AIResponse{}))
	p := s["properties"].(map[string]any)
	p["schema_version"] = map[string]any{"type": "string", "enum": []string{"1"}}
	p["task_kind"] = map[string]any{"type": "string", "enum": []string{"diagnose", "merge", "convert", "recover", "verify", "learn_rule"}}
	p["assessment"] = map[string]any{"type": "string", "enum": []string{"repairable", "needs_observation", "wait_external", "unsupported"}}
	p["assessment"].(map[string]any)["description"] = "Whether this task can proceed to the next allowed planning stage. This is not execution approval."
	p["stop_reason"].(map[string]any)["description"] = "An unresolved blocker that halts the entire task, not a reason for ending this response or completing a phase. Must be null when assessment is repairable; put explanations in summary or decisions instead."
	p["missing_evidence"].(map[string]any)["description"] = "Evidence still required before the next stage can proceed. Use an empty array when the task is repairable from the captured evidence."
	choices := p["decisions"].(map[string]any)["items"].(map[string]any)["properties"].(map[string]any)
	choices["choice"] = map[string]any{"type": "string", "enum": decisionChoices(), "description": "Fixed decision category. For a formatting-only conversion preserving all text use preserved; explain representation loss in reason, never in choice."}
	return s
}

// Reject duplicate keys before unmarshalling; last-key-wins is not an execution
// policy. Require every schema field, including empty arrays and nullable data.
func uniqueJSON(raw []byte) bool {
	return jsonStructuralIssue(raw) == ""
}

func jsonStructuralIssue(raw []byte) string {
	if !utf8.Valid(raw) {
		return "invalid_json"
	}
	issue := "invalid_json"
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var value func() bool
	value = func() bool {
		t, err := d.Token()
		if err != nil {
			return false
		}
		delim, ok := t.(json.Delim)
		if !ok {
			return true
		}
		switch delim {
		case '{':
			seen := map[string]bool{}
			for d.More() {
				key, err := d.Token()
				if err != nil {
					return false
				}
				s, ok := key.(string)
				if !ok {
					return false
				}
				if seen[s] {
					issue = "duplicate_json_key"
					return false
				}
				seen[s] = true
				if !value() {
					return false
				}
			}
			end, err := d.Token()
			return err == nil && end == json.Delim('}')
		case '[':
			for d.More() {
				if !value() {
					return false
				}
			}
			end, err := d.Token()
			return err == nil && end == json.Delim(']')
		}
		return false
	}
	if !value() {
		return issue
	}
	_, err := d.Token()
	if err != io.EOF {
		return "invalid_json"
	}
	return ""
}

func invalidDecision(code, field string, allowed ...string) error {
	return &Error{Code: "invalid_output", Feedback: &model.AIValidationFeedback{Code: code, Field: field, Allowed: allowed}}
}

// Paths and allowed values come only from the application schema. Unknown
// incoming keys and values are never echoed into trusted feedback or prompts.
func decisionShape(raw json.RawMessage, t reflect.Type, path string) error {
	field := path
	if field == "" {
		field = "response"
	}
	if t.Kind() == reflect.Pointer {
		if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return nil
		}
		return decisionShape(raw, t.Elem(), path)
	}
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return invalidDecision("invalid_field_type", field)
	}
	switch t.Kind() {
	case reflect.Struct:
		var object map[string]json.RawMessage
		if json.Unmarshal(raw, &object) != nil || object == nil {
			return invalidDecision("invalid_field_type", field)
		}
		known := map[string]reflect.Type{}
		var names []string
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			name := decisionFieldName(f)
			if name == "" {
				continue
			}
			known[name] = f.Type
			names = append(names, name)
		}
		for name := range object {
			if _, ok := known[name]; !ok {
				return invalidDecision("unknown_field", field, names...)
			}
		}
		for _, name := range names {
			child := name
			if path != "" {
				child = path + "." + name
			}
			value, ok := object[name]
			if !ok {
				return invalidDecision("missing_field", child)
			}
			if err := decisionShape(value, known[name], child); err != nil {
				return err
			}
		}
	case reflect.Slice:
		var items []json.RawMessage
		if json.Unmarshal(raw, &items) != nil {
			return invalidDecision("invalid_field_type", field)
		}
		for i, item := range items {
			if err := decisionShape(item, t.Elem(), fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
	default:
		if json.Unmarshal(raw, reflect.New(t).Interface()) != nil {
			return invalidDecision("invalid_field_type", field)
		}
	}
	return nil
}
func requiredJSON(raw json.RawMessage, t reflect.Type) bool {
	if t.Kind() == reflect.Pointer {
		if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return true
		}
		return requiredJSON(raw, t.Elem())
	}
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return false
	}
	if t.Kind() == reflect.Struct {
		var object map[string]json.RawMessage
		if json.Unmarshal(raw, &object) != nil || object == nil {
			return false
		}
		expected := 0
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			name := decisionFieldName(f)
			if name == "" {
				continue
			}
			expected++
			r, ok := object[name]
			if !ok || !requiredJSON(r, f.Type) {
				return false
			}
		}
		return len(object) == expected
	}
	if t.Kind() == reflect.Slice {
		var items []json.RawMessage
		if json.Unmarshal(raw, &items) != nil {
			return false
		}
		for _, item := range items {
			if !requiredJSON(item, t.Elem()) {
				return false
			}
		}
	}
	return true
}
func parseDecision(raw []byte, kind string) (r model.AIResponse, err error) {
	if code := jsonStructuralIssue(raw); code != "" {
		return r, invalidDecision(code, "response")
	}
	if err := decisionShape(raw, reflect.TypeOf(r), ""); err != nil {
		return r, err
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(&r) != nil {
		return r, invalidDecision("invalid_field_type", "response")
	}
	if r.SchemaVersion != "1" {
		return r, invalidDecision("invalid_schema_version", "schema_version", "1")
	}
	if r.Kind != kind || !validKind(r.Kind) {
		return r, invalidDecision("task_kind_mismatch", "task_kind", kind)
	}
	if len(r.Summary) > 8000 {
		return r, invalidDecision("field_too_long", "summary")
	}
	switch r.Assessment {
	case "repairable", "needs_observation", "wait_external", "unsupported":
	default:
		return r, invalidDecision("invalid_assessment", "assessment", "repairable", "needs_observation", "wait_external", "unsupported")
	}
	if r.Assessment == "repairable" && r.StopReason != nil {
		return r, invalidDecision("invalid_stop_reason", "stop_reason", "null")
	}
	if (kind == "diagnose" || kind == "verify") && (len(r.Patches) > 0 || len(r.Actions) > 0 || r.Rule != nil) {
		return r, invalidDecision("forbidden_diagnostic_action", "response")
	}
	if kind == "learn_rule" && (len(r.Patches) > 0 || len(r.Actions) > 0) {
		return r, invalidDecision("forbidden_learning_action", "response")
	}
	if (kind == "merge" || kind == "convert") && (len(r.Actions) > 0 || r.Rule != nil) {
		return r, invalidDecision("forbidden_content_action", "response")
	}
	if kind == "recover" && (len(r.Patches) > 0 || r.Rule != nil) {
		return r, invalidDecision("forbidden_recovery_content", "response")
	}
	return r, nil
}
