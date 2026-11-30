package ai

import (
	"bytes"
	"errors"
	"github.com/rclone/rclone/internal/bridge/markdown"
	"github.com/rclone/rclone/internal/bridge/model"
	"html"
	"strings"
)

// InferFormatRules extracts only program-owned operators; source content is
// evidence for evaluation and is never retained inside replacement templates.
func InferFormatRules(base markdown.RuleBundle, before, after []byte, mount model.MountID, entry model.EntryID) ([]model.AILearnedRule, error) {
	original, err := markdown.NewCodec(base)
	if err != nil {
		return nil, err
	}
	if _, err = original.CheckTransform(before, after); err != nil {
		return nil, err
	}
	var candidates []model.AILearnedRule
	for _, source := range []string{"<mark>", "<u>", "<span>"} {
		candidates = append(candidates, model.AILearnedRule{Source: source, Opcode: "unwrap_supported_inline_preserve_text"})
	}
	for _, source := range []string{"p", "div"} {
		candidates = append(candidates, model.AILearnedRule{Source: source, Opcode: "html_paragraph_to_native"})
	}
	for _, source := range []string{"• ", "◦ ", "‣ "} {
		candidates = append(candidates, model.AILearnedRule{Source: source, Opcode: "normalize_list_structure"})
	}
	for _, candidate := range candidates {
		if !bytes.Contains(before, []byte(candidate.Source)) {
			continue
		}
		candidate.Kind = "format"
		candidate.Version = 1
		candidate.Context = "paragraph"
		candidate.NodeKind = "docx"
		candidate.MountID = mount
		candidate.EntryID = entry
		candidate.NegativeContexts = []string{"code", "link", "resource", "table"}
		candidate.ID = hashJSON([]any{candidate.Kind, mount, entry, candidate.Source, candidate.Opcode, candidate.Context})
		if EvaluateFormatRule(base, candidate, before, after) == nil {
			return []model.AILearnedRule{candidate}, nil
		}
	}
	return nil, errors.New("no verified reusable transformation")
}

func EvaluateFormatRule(base markdown.RuleBundle, rule model.AILearnedRule, before, after []byte) error {
	if err := markdown.ValidateLearnedRule(rule); err != nil {
		return err
	}
	base.ID = ""
	predecessor, err := markdown.NewCodec(base)
	if err != nil {
		return err
	}
	base.Learned = append(base.Learned, rule)
	codec, err := markdown.NewCodec(base)
	if err != nil {
		return err
	}
	left, leftErr := codec.Encode(before)
	right, rightErr := codec.Encode(after)
	if leftErr != nil || rightErr != nil {
		// Opaque content stays immutable. Only exact replay of this single fixed
		// operator can stand in for whole-document encoding of an existing doc.
		replay, er := codec.Normalize(before)
		if er != nil || bytes.Equal(before, after) || !bytes.Equal(replay, after) {
			return errors.New("learned rule cannot reproduce opaque result byte-exact")
		}
	} else if !bytes.Equal(left, right) {
		return errors.New("learned rule does not reproduce confirmed output")
	}
	for _, value := range []string{"plain text", "中文内容😀", "value 1729", "a & b", "quoted 'value'"} {
		var input, expected string
		switch rule.Opcode {
		case "unwrap_supported_inline_preserve_text":
			input = "prefix " + rule.Source + value + "</" + strings.Trim(rule.Source, "<>") + "> suffix\n"
			expected = "prefix " + value + " suffix\n"
		case "html_paragraph_to_native":
			input = "<" + rule.Source + " style=\"color:red\">" + html.EscapeString(value) + "</" + rule.Source + ">\n"
			expected = value + "\n"
		case "normalize_list_structure":
			input = rule.Source + value + "\n"
			expected = "- " + value + "\n"
		default:
			continue
		}
		a, ea := codec.Encode([]byte(input))
		b, eb := codec.Encode([]byte(expected))
		if ea != nil || eb != nil || !bytes.Equal(a, b) {
			return errors.New("learned rule failed independent positive replay")
		}
	}
	once, err := codec.Normalize(before)
	if err != nil {
		return err
	}
	prior, priorErr := predecessor.Normalize(before)
	if priorErr == nil && bytes.Equal(prior, once) {
		return errors.New("learned operator has no attributable effect on confirmed input")
	}
	twice, err := codec.Normalize(once)
	if err != nil || !bytes.Equal(once, twice) {
		return errors.New("learned rule is not idempotent")
	}
	// Independent negatives are supplied by the program, never by the model.
	for _, sample := range []string{"`" + rule.Source + "secret 927`\n", "```html\n" + rule.Source + "secret 927\n```\n", "[resource](https://example.invalid/a)\n", "![image](opaque.png)\n", "| A | B |\n|---|---|\n| protected | 927 |\n"} {
		baseline := base
		baseline.Learned = base.Learned[:len(base.Learned)-1]
		baseline.ID = ""
		old, er := markdown.NewCodec(baseline)
		if er != nil {
			return er
		}
		a, ea := old.Normalize([]byte(sample))
		b, eb := codec.Normalize([]byte(sample))
		if ea != nil || eb != nil || !bytes.Equal(a, b) {
			return errors.New("learned rule changed a protected negative")
		}
	}
	if strings.ContainsAny(rule.Source, "\x00\r\n") {
		return errors.New("invalid reusable source")
	}
	return nil
}
