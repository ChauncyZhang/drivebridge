package markdown

import (
	"bytes"
	"encoding/json"
	"html"
	"slices"
	"sort"
	"strings"

	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/yuin/goldmark/ast"
	east "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/text"
)

const ComposeFormatOperators = "compose_format_operators"
const CreateFormatContext = "create_document"

var compoundProtectedContexts = []string{"code", "link", "resource", "table"}

func FormatComposition(steps []model.AIFormatOperator) ([]model.AIFormatOperator, string, error) {
	allowed := map[model.AIFormatOperator]bool{}
	for _, rule := range formatProofRules() {
		allowed[model.AIFormatOperator{Opcode: rule.Opcode, Source: rule.Source}] = true
	}
	if len(steps) < 2 || len(steps) > len(allowed) {
		return nil, "", unsupported("invalid format composition length")
	}
	canonical := slices.Clone(steps)
	sort.Slice(canonical, func(i, j int) bool {
		if canonical[i].Opcode == canonical[j].Opcode {
			return canonical[i].Source < canonical[j].Source
		}
		return canonical[i].Opcode < canonical[j].Opcode
	})
	for i, step := range canonical {
		if !allowed[step] || i > 0 && canonical[i-1] == step {
			return nil, "", unsupported("invalid or duplicate format composition operator")
		}
	}
	raw, err := json.Marshal(canonical)
	if err != nil {
		return nil, "", err
	}
	return canonical, digest(string(raw)), nil
}

func ValidateLearnedRule(rule model.AILearnedRule) error {
	if rule.ID == "" || len(rule.ID) > 128 || rule.Version == 0 || rule.Kind != "format" || len(rule.Source) > 256 {
		return unsupported("invalid learned rule")
	}
	if rule.Opcode == CreateListContinuation {
		if rule.Version != 1 || rule.Source != CreateListContinuation || rule.Context != CreateFormatContext ||
			rule.NodeKind != "docx" || rule.MountID == "" || len(rule.Actions) != 0 || len(rule.FormatSteps) != 0 ||
			!slices.Equal(rule.NegativeContexts, compoundProtectedContexts) {
			return unsupported("unverified creation format rule")
		}
		return nil
	}
	if rule.Context != "paragraph" && rule.Context != "table" && rule.Context != "document" {
		return unsupported("invalid learned rule context")
	}
	if len(rule.FormatSteps) > 0 && rule.Opcode != ComposeFormatOperators {
		return unsupported("format composition steps on a primitive rule")
	}
	switch rule.Opcode {
	case ComposeFormatOperators:
		canonical, source, err := FormatComposition(rule.FormatSteps)
		if err != nil || !slices.Equal(canonical, rule.FormatSteps) || source != rule.Source ||
			rule.Version != 2 || rule.Context != "paragraph" || rule.NodeKind != "docx" ||
			!slices.Equal(rule.NegativeContexts, compoundProtectedContexts) || len(rule.Actions) != 0 {
			return unsupported("unverified format composition")
		}
	case "unwrap_supported_inline_preserve_text":
		if rule.Source != "<mark>" && rule.Source != "<u>" && rule.Source != "<span>" {
			return unsupported("unverified inline rule source")
		}
	case "normalize_break", "preserve_table_cell_break":
		if !isSimpleHTMLBreak([]byte(rule.Source)) {
			return unsupported("invalid break source")
		}
	case "html_paragraph_to_native":
		if rule.Source != "div" && rule.Source != "p" {
			return unsupported("invalid paragraph source")
		}
	case "normalize_list_structure":
		if rule.Source != "• " && rule.Source != "◦ " && rule.Source != "‣ " {
			return unsupported("invalid list source")
		}
	case "escape_literal_text":
		if !rawHTMLToken(rule.Source) {
			return unsupported("invalid literal HTML source")
		}
		for _, forbidden := range []string{"img", "a", "script", "style", "iframe", "object", "embed", "svg", "math", "table", "td", "th", "tr"} {
			tag := strings.ToLower(strings.TrimLeft(strings.TrimSpace(rule.Source), "</"))
			if strings.HasPrefix(tag, forbidden+">") || strings.HasPrefix(tag, forbidden+" ") || strings.HasPrefix(tag, forbidden+"/") {
				return unsupported("protected HTML cannot become literal text")
			}
		}
	default:
		return unsupported("unknown transformation opcode")
	}
	return nil
}

type transformEdit struct {
	start, end  int
	replacement string
}

// ChangedFormatOperators describes only fixed operators whose matching
// presentation disappears from editable nodes in the confirmed result.
func ChangedFormatOperators(before, after []byte) ([]model.AIFormatOperator, error) {
	rules := formatProofRules()
	for i := range rules {
		rules[i].Context = "paragraph"
		rules[i].NegativeContexts = compoundProtectedContexts
	}
	input, err := collectFormatEdits(before, rules)
	if err != nil {
		return nil, err
	}
	output, err := collectFormatEdits(after, rules)
	if err != nil {
		return nil, err
	}
	var steps []model.AIFormatOperator
	for i, rule := range rules {
		if len(input[i]) > 0 && len(output[i]) == 0 {
			steps = append(steps, model.AIFormatOperator{Opcode: rule.Opcode, Source: rule.Source})
		}
	}
	return steps, nil
}

func collectFormatEdits(source []byte, rules []model.AILearnedRule) ([][]transformEdit, error) {
	if err := validate(source); err != nil {
		return nil, err
	}
	frontEnd, err := yamlFrontMatterEnd(source)
	if err != nil {
		return nil, err
	}
	root := parser().Parser().Parse(text.NewReader(maskYAMLFrontMatter(source, frontEnd)))
	edits := make([][]transformEdit, len(rules))
	add := func(ruleIndex, start, end int, replacement string) {
		if start >= frontEnd && end >= start && end <= len(source) && string(source[start:end]) != replacement {
			edits[ruleIndex] = append(edits[ruleIndex], transformEdit{start, end, replacement})
		}
	}
	err = ast.Walk(root, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch n.(type) {
		case *ast.CodeSpan, *ast.CodeBlock, *ast.FencedCodeBlock, *ast.Link, *ast.AutoLink, *ast.Image:
			return ast.WalkSkipChildren, nil
		}
		context := "paragraph"
		for parent := n.Parent(); parent != nil; parent = parent.Parent() {
			if _, ok := parent.(*east.TableCell); ok {
				context = "table"
			}
		}
		for ruleIndex, rule := range rules {
			excluded := false
			for _, negative := range rule.NegativeContexts {
				if negative == context {
					excluded = true
					break
				}
			}
			if excluded {
				continue
			}
			if rule.Context != "document" && rule.Context != context {
				continue
			}
			if raw, ok := n.(*ast.RawHTML); ok && raw.Segments.Len() == 1 {
				segment := raw.Segments.At(0)
				value := string(segment.Value(source))
				match := value == rule.Source
				switch rule.Opcode {
				case "unwrap_supported_inline_preserve_text":
					if match || value == "</"+strings.Trim(rule.Source, "<>")+">" {
						add(ruleIndex, segment.Start, segment.Stop, "")
					}
				case "escape_literal_text":
					if match {
						add(ruleIndex, segment.Start, segment.Stop, html.EscapeString(value))
					}
				case "normalize_break", "preserve_table_cell_break":
					if match {
						add(ruleIndex, segment.Start, segment.Stop, "<br/>")
					}
				}
			}
			if rule.Opcode == "normalize_list_structure" {
				if p, ok := n.(*ast.Paragraph); ok {
					for i := 0; i < p.Lines().Len(); i++ {
						line := p.Lines().At(i)
						raw := line.Value(source)
						if bytes.HasPrefix(raw, []byte(rule.Source)) {
							add(ruleIndex, line.Start, line.Start+len(rule.Source), "- ")
						}
					}
				}
			}
			if rule.Opcode == "html_paragraph_to_native" {
				if block, ok := n.(*ast.HTMLBlock); ok && block.Lines().Len() > 0 {
					raw := block.Lines().Value(source)
					nodes, parseErr := parseXML(raw)
					if parseErr != nil || len(nodes) != 1 || nodes[0].tag != rule.Source || !nodes[0].allowed("style", "class") {
						continue
					}
					x := nodes[0]
					if x.attr("id") != "" {
						continue
					}
					x.tag = "p"
					x.attrs = nil
					start := block.Lines().At(0).Start
					end := block.Lines().At(block.Lines().Len() - 1).Stop
					add(ruleIndex, start, end, serialize(x)+"\n")
				}
			}
		}
		return ast.WalkContinue, nil
	})
	if err != nil {
		return nil, err
	}
	return edits, nil
}

func applyRuleSet(source []byte, rules []model.AILearnedRule) ([]byte, error) {
	if len(rules) == 0 {
		return bytes.Clone(source), nil
	}
	var primitives []model.AILearnedRule
	groupEnds := make([]int, 0, len(rules))
	for _, rule := range rules {
		if rule.Context == CreateFormatContext {
			continue
		}
		if rule.Opcode == ComposeFormatOperators {
			for _, step := range rule.FormatSteps {
				primitive := rule
				primitive.Opcode, primitive.Source = step.Opcode, step.Source
				primitive.FormatSteps = nil
				primitives = append(primitives, primitive)
			}
		} else {
			primitives = append(primitives, rule)
		}
		groupEnds = append(groupEnds, len(primitives))
	}
	if len(primitives) == 0 {
		return bytes.Clone(source), nil
	}
	allEdits, err := collectFormatEdits(source, primitives)
	if err != nil {
		return nil, err
	}
	var edits []transformEdit
	start := 0
	for _, end := range groupEnds {
		group := allEdits[start:end]
		start = end
		// Every operator in a composition must independently match the
		// original input before any edits from that group can apply.
		if slices.ContainsFunc(group, func(operatorEdits []transformEdit) bool { return len(operatorEdits) == 0 }) {
			continue
		}
		for _, operatorEdits := range group {
			edits = append(edits, operatorEdits...)
		}
	}
	return applyFormatEdits(source, edits)
}

func applyFormatEdits(source []byte, edits []transformEdit) ([]byte, error) {
	sort.Slice(edits, func(i, j int) bool {
		if edits[i].start == edits[j].start {
			return edits[i].end < edits[j].end
		}
		return edits[i].start < edits[j].start
	})
	var out bytes.Buffer
	position := 0
	var last *transformEdit
	for _, edit := range edits {
		if last != nil && edit == *last {
			continue
		}
		if edit.start < position {
			return nil, unsupported("learned rules overlap")
		}
		out.Write(source[position:edit.start])
		out.WriteString(edit.replacement)
		position = edit.end
		copy := edit
		last = &copy
		if out.Len() > MaxMarkdownBytes {
			return nil, unsupported("learned transform too large")
		}
	}
	out.Write(source[position:])
	if out.Len() > MaxMarkdownBytes {
		return nil, unsupported("learned transform too large")
	}
	return out.Bytes(), nil
}
func (c *Codec) applyLearned(source []byte) ([]byte, error) {
	first, err := applyRuleSet(source, c.bundle.Learned)
	if err != nil {
		return nil, err
	}
	second, err := applyRuleSet(first, c.bundle.Learned)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(first, second) {
		return nil, unsupported("learned transform is not idempotent")
	}
	return first, nil
}
