package ai

import (
	"bytes"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/pmezard/go-difflib/difflib"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/markdown"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
)

var ErrInvalidProposal = errors.New("AI proposal failed deterministic validation")

type Candidate struct {
	TargetRef          string
	Body               []byte
	Hash, DecisionHash string
	Decisions          []model.AIDecision
}

func sourceTable(c model.AICapture) (map[string]model.AISource, error) {
	out := map[string]model.AISource{}
	for _, s := range c.Sources {
		if _, exists := out[s.Ref]; exists || s.SHA256 != hashBytes(s.Body) || !utf8.Valid(s.Body) {
			return nil, ErrInvalidProposal
		}
		out[s.Ref] = s
	}
	return out, nil
}
func validSourceRange(r model.AISourceRange, sources map[string]model.AISource) bool {
	s, ok := sources[r.SourceRef]
	return ok && r.Start >= 0 && r.End >= r.Start && r.End <= len(s.Body) && utf8.Valid(s.Body[:r.Start]) && utf8.Valid(s.Body[:r.End])
}
func ValidateProposal(c model.AICapture, r model.AIResponse, policy config.AISettings) (candidate Candidate, err error) {
	if r.SchemaVersion != "1" || (r.Kind != "merge" && r.Kind != "convert") || r.Assessment != "repairable" || policy.MergePolicy != "preserve_local_intent" || len(r.Actions) > 0 || r.Rule != nil {
		return candidate, ErrInvalidProposal
	}
	sources, err := sourceTable(c)
	if err != nil {
		return candidate, err
	}
	target := "local"
	if c.DraftEdited {
		target = "draft"
	}
	source, ok := sources[target]
	if !ok {
		return candidate, ErrInvalidProposal
	}
	patches := append([]model.AIPatch(nil), r.Patches...)
	for i := range patches {
		p := &patches[i]
		if p.BeforeText != nil {
			literal := []byte(*p.BeforeText)
			if len(literal) == 0 || p.Range.SourceRef != target || p.BeforeSHA256 != source.SHA256 || bytes.Count(source.Body, literal) != 1 {
				return candidate, ErrInvalidProposal
			}
			at := bytes.Index(source.Body, literal)
			if (p.Range.Start != 0 || p.Range.End != 0) && (p.Range.Start != at || p.Range.End != at+len(literal)) {
				return candidate, ErrInvalidProposal
			}
			p.Range.Start = at
			p.Range.End = at + len(literal)
			p.BeforeSHA256 = hashBytes(literal)
		}
		if p.Range.SourceRef != target || !validSourceRange(p.Range, sources) {
			return candidate, &ValidationError{Feedback: model.AIValidationFeedback{Code: "invalid_patch_range", Field: fmt.Sprintf("patches[%d].range", i)}}
		}
	}
	sort.Slice(patches, func(i, j int) bool { return patches[i].Range.Start < patches[j].Range.Start })
	var body bytes.Buffer
	position := 0
	for _, p := range patches {
		if p.Range.Start < position || p.BeforeSHA256 != hashBytes(source.Body[p.Range.Start:p.Range.End]) || !utf8.ValidString(p.Replacement) || strings.ContainsRune(p.Replacement, 0) {
			return candidate, ErrInvalidProposal
		}
		body.Write(source.Body[position:p.Range.Start])
		body.WriteString(p.Replacement)
		position = p.Range.End
		if body.Len() > markdown.MaxMarkdownBytes {
			return candidate, ErrInvalidProposal
		}
	}
	body.Write(source.Body[position:])
	if body.Len() > markdown.MaxMarkdownBytes {
		return candidate, ErrInvalidProposal
	}
	result := body.Bytes()
	if bytes.Contains(result, []byte("<<<<<<<")) || bytes.Contains(result, []byte(">>>>>>>")) {
		return candidate, ErrInvalidProposal
	}
	for i, d := range r.Decisions {
		if !validDecisionChoice(d.Choice) {
			return candidate, &ValidationError{Feedback: model.AIValidationFeedback{Code: "invalid_decision_choice", Field: fmt.Sprintf("decisions[%d].choice", i), Allowed: decisionChoices()}}
		}
		if len(d.Sources) == 0 || len(d.Reason) > 8000 {
			return candidate, ErrInvalidProposal
		}
		for _, field := range []struct {
			name  string
			spans []model.AISourceRange
		}{{"sources", d.Sources}, {"discarded", d.Discarded}} {
			for j, span := range field.spans {
				if !validSourceRange(span, sources) {
					return candidate, &ValidationError{Feedback: model.AIValidationFeedback{Code: "invalid_decision_source_range", Field: fmt.Sprintf("decisions[%d].%s[%d]", i, field.name, j)}}
				}
			}
		}
	}
	if r.Kind == "merge" && len(r.Decisions) == 0 && (len(patches) > 0 || !bytes.Equal(source.Body, sources["remote"].Body)) {
		return candidate, ErrInvalidProposal
	}
	if !factsHaveSources(result, sources) {
		if r.Kind != "convert" {
			return candidate, ErrInvalidProposal
		}
		// Raw syntax keys change for valid presentation-only conversions.
		// The worker still repeats the proof against unmasked content with
		// the exact captured rule bundle before it can store the proposal.
		codec, err := markdown.NewCodec(markdown.StartupRuleBundle())
		if err != nil {
			return candidate, err
		}
		checkTransform := codec.CheckTransform
		if c.PreCreate {
			checkTransform = codec.CheckCreateTransform
		}
		if _, err := checkTransform(source.Body, result); err != nil {
			return candidate, FormatPreservationError(source.Body, result, err)
		}
	}
	for i, d := range r.Decisions {
		if d.Choice != "selected_local" && d.Choice != "selected_remote" {
			continue
		}
		for j, span := range d.Sources {
			if d.Choice == "selected_local" && span.SourceRef != "local" && span.SourceRef != "draft" {
				return candidate, &ValidationError{Feedback: model.AIValidationFeedback{Code: "decision_source_side_mismatch", Field: fmt.Sprintf("decisions[%d].sources[%d]", i, j), Allowed: []string{"local", "draft"}}}
			}
			if d.Choice == "selected_remote" && span.SourceRef != "remote" {
				return candidate, &ValidationError{Feedback: model.AIValidationFeedback{Code: "decision_source_side_mismatch", Field: fmt.Sprintf("decisions[%d].sources[%d]", i, j), Allowed: []string{"remote"}}}
			}
			for _, fact := range numericFacts(sources[span.SourceRef].Body[span.Start:span.End]) {
				if !bytes.Contains(result, fact) {
					return candidate, ErrInvalidProposal
				}
			}
		}
	}
	if r.Kind == "merge" {
		baseFacts := map[string]bool{}
		if base, ok := sources["base"]; ok {
			for _, fact := range numericFacts(base.Body) {
				baseFacts[string(fact)] = true
			}
		}
		for _, fact := range numericFacts(source.Body) {
			if !baseFacts[string(fact)] && !bytes.Contains(result, fact) {
				return candidate, ErrInvalidProposal
			}
		}
		effective := sources
		if c.DraftEdited {
			effective = make(map[string]model.AISource, len(sources))
			for ref, s := range sources {
				effective[ref] = s
			}
			effective["local"] = sources["draft"]
		}
		if err = checkConflictLedger(effective, result, r.Decisions); err != nil {
			return candidate, err
		}
		if err = preserveIndependent(effective, result); err != nil {
			return candidate, err
		}
	}
	candidate = Candidate{TargetRef: target, Body: bytes.Clone(result), Hash: hashBytes(result), DecisionHash: hashJSON(r.Decisions), Decisions: append([]model.AIDecision(nil), r.Decisions...)}
	return
}

var factNumbers = regexp.MustCompile(`[\p{Nd}]+(?:[.,:/-][\p{Nd}]+)*`)
var factURLs = regexp.MustCompile(`(?:https?|file|javascript):[^\s<>"')]+`)

func factsHaveSources(body []byte, sources map[string]model.AISource) bool {
	for _, re := range []*regexp.Regexp{factNumbers, factURLs} {
		known := map[string]bool{}
		for _, source := range sources {
			for _, fact := range re.FindAll(withoutOpaqueMarkers(source.Body), -1) {
				known[string(fact)] = true
			}
		}
		for _, fact := range re.FindAll(withoutOpaqueMarkers(body), -1) {
			if !known[string(fact)] {
				return false
			}
		}
	}
	knownAST := map[string]bool{}
	for _, source := range sources {
		for _, fact := range syntaxFacts(source.Body) {
			knownAST[fact] = true
		}
	}
	for _, fact := range syntaxFacts(body) {
		if !knownAST[fact] {
			return false
		}
	}
	knownCode := map[string]bool{}
	for _, source := range sources {
		for _, code := range fencedCode(source.Body) {
			knownCode[code] = true
		}
	}
	for _, code := range fencedCode(body) {
		if !knownCode[code] {
			return false
		}
	}
	return true
}
func fencedCode(body []byte) []string {
	var result []string
	var block strings.Builder
	var marker byte
	count := 0
	for _, line := range strings.SplitAfter(string(body), "\n") {
		trim := strings.TrimLeft(line, " \t")
		if marker == 0 {
			if len(trim) >= 3 && (trim[0] == '`' || trim[0] == '~') {
				n := 0
				for n < len(trim) && trim[n] == trim[0] {
					n++
				}
				if n >= 3 {
					marker = trim[0]
					count = n
					block.WriteString(line)
				}
			}
			continue
		}
		block.WriteString(line)
		n := 0
		for n < len(trim) && trim[n] == marker {
			n++
		}
		if n >= count && strings.TrimSpace(trim[n:]) == "" {
			result = append(result, block.String())
			block.Reset()
			marker = 0
		}
	}
	if marker != 0 {
		result = append(result, block.String())
	}
	return result
}

type sourceEdit struct {
	start, end             int
	text                   string
	sourceStart, sourceEnd int
}

func lineEdits(base, changed []string) ([]sourceEdit, error) {
	prefix := 0
	for prefix < len(base) && prefix < len(changed) && base[prefix] == changed[prefix] {
		prefix++
	}
	a, b := len(base), len(changed)
	for a > prefix && b > prefix && base[a-1] == changed[b-1] {
		a--
		b--
	}
	if a == prefix && b == prefix {
		return nil, nil
	}
	if a == prefix || b == prefix {
		return []sourceEdit{{prefix, a, strings.Join(changed[prefix:b], ""), prefix, b}}, nil
	}
	if int64(a-prefix)*int64(b-prefix) > 4_000_000 {
		return nil, ErrContextLimit
	}
	matcher := difflib.NewMatcherWithJunk(base[prefix:a], changed[prefix:b], false, nil)
	var out []sourceEdit
	var baseFields, changedFields documentFields
	for _, op := range matcher.GetOpCodes() {
		if op.Tag != 'e' {
			// Equal-length replacements still contain independent line edits.
			// Keeping them grouped would let a conflict on the first line hide
			// an unrelated remote update on the next line.
			if op.Tag == 'r' && op.I2-op.I1 == op.J2-op.J1 {
				for offset := 0; offset < op.I2-op.I1; offset++ {
					out = append(out, sourceEdit{prefix + op.I1 + offset, prefix + op.I1 + offset + 1, changed[prefix+op.J1+offset], prefix + op.J1 + offset, prefix + op.J1 + offset + 1})
				}
				continue
			}
			if op.Tag == 'r' && op.I2-op.I1 > 1 && op.J2-op.J1 > 1 {
				if baseFields.keys == nil {
					baseFields, changedFields = scanDocumentFields(base), scanDocumentFields(changed)
				}
				if refined, ok := labeledReplacementEdits(base, changed, baseFields, changedFields,
					prefix+op.I1, prefix+op.I2, prefix+op.J1, prefix+op.J2); ok {
					out = append(out, refined...)
					continue
				}
			}
			out = append(out, sourceEdit{prefix + op.I1, prefix + op.I2, strings.Join(changed[prefix+op.J1:prefix+op.J2], ""), prefix + op.J1, prefix + op.J2})
		}
	}
	return out, nil
}
func editsOverlap(a, b sourceEdit) bool {
	if a.start == a.end && b.start == b.end {
		return a.start == b.start
	}
	if a.start == a.end {
		return b.start < a.start && a.start < b.end
	}
	if b.start == b.end {
		return a.start < b.start && b.start < a.end
	}
	return a.start < b.end && b.start < a.end
}
func preserveIndependent(sources map[string]model.AISource, result []byte) error {
	base, hasBase := sources["base"]
	local, hasLocal := sources["local"]
	remote, hasRemote := sources["remote"]
	if !hasLocal || !hasRemote {
		return ErrInvalidProposal
	}
	if !hasBase {
		for _, s := range []model.AISource{local, remote} {
			for _, paragraph := range strings.Split(string(s.Body), "\n\n") {
				if strings.TrimSpace(paragraph) != "" && !bytes.Contains(result, []byte(paragraph)) {
					return ErrInvalidProposal
				}
			}
		}
		return nil
	}
	lines := strings.SplitAfter(string(base.Body), "\n")
	left, err := lineEdits(lines, strings.SplitAfter(string(local.Body), "\n"))
	if err != nil {
		return err
	}
	right, err := lineEdits(lines, strings.SplitAfter(string(remote.Body), "\n"))
	if err != nil {
		return err
	}
	available := map[string]int{}
	for _, line := range strings.Split(string(result), "\n") {
		available[line]++
	}
	preserve := func(part string) bool {
		if !bytes.Contains(result, []byte(part)) {
			return false
		}
		for _, line := range strings.Split(part, "\n") {
			if strings.TrimSpace(line) == "" {
				continue
			}
			available[line]--
			if available[line] < 0 {
				return false
			}
		}
		return true
	}
	type baseChange struct {
		start, end int
		text       string
	}
	preservedEdits := map[baseChange]bool{}
	preserveEdit := func(edit sourceEdit) bool {
		// The same change on both sides at the same original range is one
		// occurrence. The same text at another range is a separate edit.
		key := baseChange{edit.start, edit.end, edit.text}
		if preservedEdits[key] {
			return true
		}
		preservedEdits[key] = true
		return preserve(edit.text)
	}
	for _, pair := range [][2][]sourceEdit{{left, right}, {right, left}} {
		for _, edit := range pair[0] {
			conflict := false
			for _, other := range pair[1] {
				if !editsOverlap(edit, other) || edit.start == other.start && edit.end == other.end && edit.text == other.text {
					continue
				}
				if edit.text == "" && other.text != "" && !preserveEdit(other) {
					return ErrInvalidProposal
				}
				conflict = true
				break
			}
			if conflict {
				continue
			}
			if edit.text != "" {
				if !preserveEdit(edit) {
					return ErrInvalidProposal
				}
			} else {
				removed := strings.Join(lines[edit.start:edit.end], "")
				if removed != "" && bytes.Contains(result, []byte(removed)) {
					return ErrInvalidProposal
				}
			}
		}
	}
	// Count unchanged source occurrences separately, so a single occurrence
	// cannot satisfy both the original and a later independent addition.
	all := append(append([]sourceEdit(nil), left...), right...)
	sort.Slice(all, func(i, j int) bool { return all[i].start < all[j].start })
	position := 0
	for _, edit := range all {
		if edit.start > position {
			unchanged := strings.Join(lines[position:edit.start], "")
			if strings.TrimSpace(unchanged) != "" && !preserve(unchanged) {
				return ErrInvalidProposal
			}
		}
		if edit.end > position {
			position = edit.end
		}
	}
	if position < len(lines) {
		unchanged := strings.Join(lines[position:], "")
		if strings.TrimSpace(unchanged) != "" && !preserve(unchanged) {
			return ErrInvalidProposal
		}
	}
	return nil
}

func syntaxFacts(body []byte) []string {
	out := []string{}
	root := goldmark.DefaultParser().Parse(text.NewReader(body))
	_ = ast.Walk(root, func(n ast.Node, enter bool) (ast.WalkStatus, error) {
		if !enter {
			return ast.WalkContinue, nil
		}
		switch v := n.(type) {
		case *ast.Link:
			out = append(out, "link:"+string(v.Destination))
		case *ast.Image:
			out = append(out, "image:"+string(v.Destination))
		case *ast.AutoLink:
			out = append(out, "link:"+string(v.URL(body)))
		case *ast.CodeSpan:
			out = append(out, "code:"+string(v.Text(body)))
		case *ast.HTMLBlock:
			out = append(out, "htmlblock:"+string(v.Text(body)))
		case *ast.RawHTML:
			for i := 0; i < v.Segments.Len(); i++ {
				seg := v.Segments.At(i)
				out = append(out, "html:"+string(seg.Value(body)))
			}
		}
		return ast.WalkContinue, nil
	})
	return out
}

func checkConflictLedger(sources map[string]model.AISource, result []byte, decisions []model.AIDecision) error {
	base, ok := sources["base"]
	if !ok {
		return nil
	}
	baseLines := strings.SplitAfter(string(base.Body), "\n")
	local, remote := sources["local"], sources["remote"]
	left, err := lineEdits(baseLines, strings.SplitAfter(string(local.Body), "\n"))
	if err != nil {
		return err
	}
	right, err := lineEdits(baseLines, strings.SplitAfter(string(remote.Body), "\n"))
	if err != nil {
		return err
	}
	if err := checkOverlappingLines(baseLines, left, right, result); err != nil {
		return err
	}
	covers := func(span model.AISourceRange, source model.AISource, edit sourceEdit) bool {
		if span.SourceRef != source.Ref {
			return false
		}
		lines := strings.SplitAfter(string(source.Body), "\n")
		start, end := 0, 0
		for i, line := range lines {
			if i < edit.sourceStart {
				start += len(line)
			}
			if i < edit.sourceEnd {
				end += len(line)
			}
		}
		return span.Start <= start && span.End >= end
	}
	for _, pair := range []struct {
		source       model.AISource
		edits, other []sourceEdit
		choice       string
	}{{local, left, right, "selected_local"}, {remote, right, left, "selected_remote"}} {
		for _, edit := range pair.edits {
			if ambiguousCompoundOverlap(edit, pair.other) {
				return &ValidationError{Feedback: model.AIValidationFeedback{Code: "compound_conflict_requires_finer_evidence", Field: "decisions"}}
			}
			conflicting := false
			for _, other := range pair.other {
				if editsOverlap(edit, other) && edit.text != other.text {
					conflicting = true
					break
				}
			}
			covered := false
			for _, decision := range decisions {
				for _, span := range decision.Sources {
					if covers(span, pair.source, edit) {
						covered = true
						if decision.Choice == pair.choice && !bytes.Contains(result, []byte(edit.text)) {
							return ErrInvalidProposal
						}
					}
				}
				if conflicting {
					for _, span := range decision.Discarded {
						covered = covered || covers(span, pair.source, edit)
					}
				}
			}
			if !covered {
				if !conflicting {
					return &ValidationError{Feedback: model.AIValidationFeedback{Code: "independent_change_not_accounted", Field: "decisions"}}
				}
				return &ValidationError{Feedback: model.AIValidationFeedback{Code: "conflict_range_not_covered", Field: "decisions"}}
			}
		}
	}
	return nil
}

var opaqueFactMarker = regexp.MustCompile(`DBAI_REF_[a-f0-9]{24}`)

func withoutOpaqueMarkers(body []byte) []byte { return opaqueFactMarker.ReplaceAll(body, nil) }
func numericFacts(body []byte) [][]byte       { return factNumbers.FindAll(withoutOpaqueMarkers(body), -1) }
