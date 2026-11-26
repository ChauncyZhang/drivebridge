package ai

import (
	"bytes"
	"errors"
	"github.com/rclone/rclone/internal/bridge/markdown"
	"github.com/rclone/rclone/internal/bridge/model"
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
	base.Learned = append(base.Learned, rule)
	codec, err := markdown.NewCodec(base)
	if err != nil {
		return err
	}
	left, err := codec.Encode(before)
	if err != nil {
		return err
	}
	right, err := codec.Encode(after)
	if err != nil || !bytes.Equal(left, right) {
		return errors.New("learned rule does not reproduce confirmed output")
	}
	once, err := codec.Normalize(before)
	if err != nil {
		return err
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
