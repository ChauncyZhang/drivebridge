package markdown

import (
	"bytes"
	"errors"
	"strings"

	"github.com/rclone/rclone/internal/bridge/model"
)

type TransformProof struct {
	Valid                 bool `json:"valid"`
	BeforeHash, AfterHash string
	Losses                []string
}

func projectionXML(nodes []*xnode) string {
	var out strings.Builder
	for _, n := range nodes {
		if n.tag == "" {
			out.WriteString(esc(n.text))
			continue
		}
		switch n.tag {
		case "b", "em", "i", "u", "span":
			out.WriteString(projectionXML(n.kids))
			continue
		}
		out.WriteString("<" + n.tag)
		for _, a := range n.attrs {
			if a.Name.Local != "id" {
				out.WriteString(" " + a.Name.Local + "=\"" + esc(a.Value) + "\"")
			}
		}
		out.WriteString(">")
		out.WriteString(projectionXML(n.kids))
		out.WriteString("</" + n.tag + ">")
	}
	return out.String()
}
func (c *Codec) formatSignature(source []byte) (string, error) {
	xml, err := c.Encode(source)
	if err != nil {
		return "", err
	}
	nodes, err := parseXML(xml)
	if err != nil {
		return "", err
	}
	return digest(projectionXML(nodes)), nil
}
func (c *Codec) CheckTransform(before, after []byte) (proof TransformProof, err error) {
	proof.Losses = []string{}
	afterHash, err := c.formatSignature(after)
	if err != nil {
		// Unsupported opaque nodes can remain only when the entire result is
		// reproduced byte-for-byte by fixed content-preserving DSL operators.
		if !matchesProvenFormatReplay(before, after) {
			return proof, errors.New("format conversion cannot prove opaque content unchanged")
		}
		proof.Valid = true
		proof.BeforeHash = digest(string(before))
		proof.AfterHash = digest(string(after))
		proof.Losses = append(proof.Losses, "unsupported presentation converted; opaque content preserved byte-exact")
		return proof, nil
	}
	beforeHash, beforeErr := c.formatSignature(before)
	if beforeErr != nil {
		// Only program-defined, content-preserving representation changes may
		// explain unsupported input; an AI assertion is never an equivalence proof.
		normalized, normalizeErr := ReplayFixedPresentation(before)
		if normalizeErr != nil {
			return proof, normalizeErr
		}
		beforeHash, beforeErr = c.formatSignature(normalized)
		proof.Losses = append(proof.Losses, "unsupported presentation converted to native representation")
	}
	if beforeErr == nil && beforeHash != afterHash && matchesProvenFormatReplay(before, after) {
		// Custom bullets may encode as literal paragraph text. An exact
		// replay of fixed operators establishes their intended structure.
		beforeHash = afterHash
		proof.Losses = append(proof.Losses, "fixed presentation operators replayed byte-exact")
	}
	if beforeErr != nil || beforeHash != afterHash {
		return proof, errors.New("format conversion changed content or structure")
	}
	proof.Valid = true
	if len(proof.Losses) == 0 {
		left, _ := c.Encode(before)
		right, _ := c.Encode(after)
		if string(left) != string(right) {
			proof.Losses = append(proof.Losses, "supported inline styling changed")
		}
	}
	proof.BeforeHash = beforeHash
	proof.AfterHash = afterHash
	return proof, nil
}

func matchesProvenFormatReplay(before, after []byte) bool {
	if bytes.Equal(before, after) {
		return false
	}
	if normalized, err := ReplayFixedPresentation(before); err == nil && bytes.Equal(normalized, after) {
		return true
	}
	steps, err := ChangedFormatOperators(before, after)
	if err != nil || len(steps) == 0 {
		return false
	}
	// For byte-exact opaque replay infer only the changed operators, so
	// a supported presentation elsewhere may remain intact.
	var changed []model.AILearnedRule
	for _, step := range steps {
		changed = append(changed, model.AILearnedRule{
			Opcode: step.Opcode, Source: step.Source, Context: "paragraph",
			NegativeContexts: compoundProtectedContexts,
		})
	}
	normalized, err := applyRuleSet(before, changed)
	return err == nil && bytes.Equal(normalized, after)
}

// ReplayFixedPresentation applies only the built-in, content-preserving rules.
func ReplayFixedPresentation(source []byte) ([]byte, error) {
	return applyRuleSet(source, formatProofRules())
}

func formatProofRules() []model.AILearnedRule {
	var rules []model.AILearnedRule
	for _, tag := range []string{"<mark>", "<u>", "<span>"} {
		rules = append(rules, model.AILearnedRule{ID: tag, Version: 1, Kind: "format", Context: "document", Source: tag, Opcode: "unwrap_supported_inline_preserve_text"})
	}
	for _, tag := range []string{"p", "div"} {
		rules = append(rules, model.AILearnedRule{ID: tag, Version: 1, Kind: "format", Context: "document", Source: tag, Opcode: "html_paragraph_to_native"})
	}
	for _, bullet := range []string{"• ", "◦ ", "‣ "} {
		rules = append(rules, model.AILearnedRule{ID: bullet, Version: 1, Kind: "format", Context: "document", Source: bullet, Opcode: "normalize_list_structure"})
	}

	return rules
}
