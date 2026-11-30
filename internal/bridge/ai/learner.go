package ai

import (
	"bytes"
	"errors"
	"html"
	"strings"

	"github.com/rclone/rclone/internal/bridge/markdown"
	"github.com/rclone/rclone/internal/bridge/model"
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
	operators, err := markdown.ChangedFormatOperators(before, after)
	if err != nil {
		return nil, err
	}
	for _, atom := range operators {
		candidate := verifiedFormatCandidate(mount, entry, 1, atom.Opcode, atom.Source)
		if EvaluateFormatRule(base, candidate, before, after) == nil {
			return []model.AILearnedRule{candidate}, nil
		}
	}
	if len(operators) > 1 {
		steps, source, err := markdown.FormatComposition(operators)
		if err != nil {
			return nil, err
		}
		candidate := verifiedFormatCandidate(mount, entry, 2, markdown.ComposeFormatOperators, source)
		candidate.FormatSteps = steps
		if EvaluateFormatRule(base, candidate, before, after) == nil {
			return []model.AILearnedRule{candidate}, nil
		}
	}
	return nil, errors.New("no verified reusable transformation")
}

func InferPreCreateFormatRules(base markdown.RuleBundle, before, after []byte, mount model.MountID, entry model.EntryID) ([]model.AILearnedRule, error) {
	rule := verifiedFormatCandidate(mount, entry, 1, markdown.CreateListContinuation, markdown.CreateListContinuation)
	rule.Context = markdown.CreateFormatContext
	rule.ID = hashJSON([]any{rule.Kind, mount, entry, rule.Source, rule.Opcode, rule.Context})
	if EvaluateFormatRule(base, rule, before, after) == nil {
		return []model.AILearnedRule{rule}, nil
	}
	return InferFormatRules(base, before, after, mount, entry)
}

func replayLearnedCreateFormat(capture model.AICapture) *model.AIResponse {
	if !capture.PreCreate || capture.CreateFormatRuleID == "" || capture.DraftEdited ||
		capture.Failure.Cause != "unsupported_content" || capture.Failure.Outcome != "not_dispatched" {
		return nil
	}
	for _, source := range capture.Sources {
		if source.Ref != "local" || !source.Complete {
			continue
		}
		codec, err := markdown.NewCodec(markdown.StartupRuleBundle())
		if err != nil {
			return nil
		}
		body, err := codec.ReplayCreateListContinuation(source.Body)
		if err != nil || bytes.Equal(body, source.Body) {
			return nil
		}
		span := model.AISourceRange{SourceRef: "local", End: len(source.Body)}
		return &model.AIResponse{
			SchemaVersion: "1", Kind: "convert", Assessment: "repairable",
			Summary:   "已复用通过回读验证的创建格式规则",
			Patches:   []model.AIPatch{{Range: span, BeforeSHA256: source.SHA256, Replacement: string(body)}},
			Decisions: []model.AIDecision{{Choice: "preserved", Sources: []model.AISourceRange{span}, Reason: "保留正文、代码及编号，移动代码块后的段落"}},
		}
	}
	return nil
}

func verifiedFormatCandidate(mount model.MountID, entry model.EntryID, version uint32, opcode, source string) model.AILearnedRule {
	candidate := model.AILearnedRule{
		Kind: "format", Version: version, Context: "paragraph", NodeKind: "docx",
		MountID: mount, EntryID: entry, Opcode: opcode, Source: source,
		NegativeContexts: []string{"code", "link", "resource", "table"},
	}
	candidate.ID = hashJSON([]any{candidate.Kind, mount, entry, source, opcode, candidate.Context})
	return candidate
}

func formatOperatorFixture(step model.AIFormatOperator, value string) (before, after string) {
	switch step.Opcode {
	case "unwrap_supported_inline_preserve_text":
		return "prefix " + step.Source + value + "</" + strings.Trim(step.Source, "<>") + "> suffix", "prefix " + value + " suffix"
	case "html_paragraph_to_native":
		return "<" + step.Source + " style=\"color:red\">" + html.EscapeString(value) + "</" + step.Source + ">", value
	case "normalize_list_structure":
		return step.Source + value, "- " + value
	default:
		return "", ""
	}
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
	if rule.Opcode == markdown.CreateListContinuation {
		return evaluateCreateListContinuation(predecessor, before, after)
	}
	base.Learned = append(append([]model.AILearnedRule(nil), base.Learned...), rule)
	codec, err := markdown.NewCodec(base)
	if err != nil {
		return err
	}
	compound := rule.Opcode == markdown.ComposeFormatOperators
	if compound {
		if _, err := predecessor.CheckTransform(before, after); err != nil {
			return err
		}
	}
	left, leftErr := codec.Encode(before)
	right, rightErr := codec.Encode(after)
	if compound || leftErr != nil || rightErr != nil {
		// Opaque content stays immutable. Compositions also require exact
		// replay to prove that every selected operator was necessary.
		replay, err := codec.Normalize(before)
		if err != nil || bytes.Equal(before, after) || !bytes.Equal(replay, after) {
			return errors.New("learned rule cannot reproduce confirmed result byte-exact")
		}
	} else if !bytes.Equal(left, right) {
		return errors.New("learned rule does not reproduce confirmed output")
	}
	steps := rule.FormatSteps
	if !compound {
		steps = []model.AIFormatOperator{{Opcode: rule.Opcode, Source: rule.Source}}
	}
	var negativeFixtures []string
	for _, value := range []string{"plain text", "中文内容😀", "value 1729", "a & b", "quoted 'value'"} {
		var inputs, outputs []string
		for _, step := range steps {
			input, expected := formatOperatorFixture(step, value)
			if input != "" {
				inputs, outputs = append(inputs, input), append(outputs, expected)
			}
		}
		if len(inputs) == 0 {
			continue
		}
		input := strings.Join(inputs, "\n\n") + "\n"
		expected := strings.Join(outputs, "\n\n") + "\n"
		a, ea := codec.Encode([]byte(input))
		b, eb := codec.Encode([]byte(expected))
		if ea != nil || eb != nil || !bytes.Equal(a, b) {
			return errors.New("learned rule failed independent positive replay")
		}
		if compound {
			for _, partial := range inputs {
				negativeFixtures = append(negativeFixtures, partial+"\n")
			}
			negativeFixtures = append(negativeFixtures, "~~~text\n"+input+"~~~\n")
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
	negativeFixtures = append(negativeFixtures,
		"`"+rule.Source+"secret 927`\n",
		"```html\n"+rule.Source+"secret 927\n```\n",
		"[resource](https://example.invalid/a)\n",
		"![image](opaque.png)\n",
		"| A | B |\n|---|---|\n| protected | 927 |\n",
	)
	for _, sample := range negativeFixtures {
		a, ea := predecessor.Normalize([]byte(sample))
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

func evaluateCreateListContinuation(codec *markdown.Codec, before, after []byte) error {
	replay, err := codec.ReplayCreateListContinuation(before)
	if err != nil || bytes.Equal(before, replay) {
		return errors.New("no reproducible creation-only layout repair")
	}
	proof, err := codec.CheckCreateTransform(before, after)
	if err != nil || !proof.Valid || len(proof.Losses) != 1 {
		return errors.New("creation-only layout repair did not preserve confirmed input")
	}
	left, leftErr := codec.Encode(replay)
	right, rightErr := codec.Encode(after)
	if leftErr != nil || rightErr != nil || !bytes.Equal(left, right) {
		return errors.New("creation-only layout rule cannot reproduce confirmed output")
	}
	const fenced = "1. First\n\n   ```text\n   exact code\n   ```\n\n"
	for _, value := range []string{"plain", "中文😀", "value 1729", "a & b", "[ref](https://example.invalid)"} {
		input := []byte(fenced + "   " + value + "\n1. Next\n")
		want := []byte(fenced + value + "\n\n2. Next\n")
		result, er := codec.ReplayCreateListContinuation(input)
		if er != nil || !bytes.Equal(result, want) {
			return errors.New("creation-only layout rule failed independent replay")
		}
		again, er := codec.ReplayCreateListContinuation(result)
		if er != nil || !bytes.Equal(again, result) {
			return errors.New("creation-only layout replay is not idempotent")
		}
	}
	for _, unrelated := range []string{fenced, fenced + "independent paragraph\n", "`1. inline code`\n", "| A | B |\n| --- | --- |\n| a | b |\n"} {
		result, er := codec.ReplayCreateListContinuation([]byte(unrelated))
		if er != nil || string(result) != unrelated {
			return errors.New("creation-only layout rule changed unrelated structure")
		}
	}
	return nil
}
