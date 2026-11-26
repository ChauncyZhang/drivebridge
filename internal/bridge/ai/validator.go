package ai

import (
	"bytes"
	"errors"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/pmezard/go-difflib/difflib"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/markdown"
	"github.com/rclone/rclone/internal/bridge/model"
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
	}
	sort.Slice(patches, func(i, j int) bool { return patches[i].Range.Start < patches[j].Range.Start })
	var body bytes.Buffer
	position := 0
	for _, p := range patches {
		if p.Range.SourceRef != target || !validSourceRange(p.Range, sources) || p.Range.Start < position || p.BeforeSHA256 != hashBytes(source.Body[p.Range.Start:p.Range.End]) || !utf8.ValidString(p.Replacement) || strings.ContainsRune(p.Replacement, 0) {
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
	for _, d := range r.Decisions {
		switch d.Choice {
		case "preserved", "combined", "selected_local", "selected_remote", "deduplicated", "deleted_by_policy":
		default:
			return candidate, ErrInvalidProposal
		}
		if len(d.Sources) == 0 || len(d.Reason) > 8000 {
			return candidate, ErrInvalidProposal
		}
		for _, span := range append(append([]model.AISourceRange(nil), d.Sources...), d.Discarded...) {
			if !validSourceRange(span, sources) {
				return candidate, ErrInvalidProposal
			}
		}
	}
	if len(patches) > 0 && r.Kind == "merge" && len(r.Decisions) == 0 {
		return candidate, ErrInvalidProposal
	}
	if !factsHaveSources(result, sources) {
		return candidate, ErrInvalidProposal
	}
	for _, d := range r.Decisions {
		if d.Choice != "selected_local" && d.Choice != "selected_remote" {
			continue
		}
		for _, span := range d.Sources {
			if d.Choice == "selected_local" && span.SourceRef != "local" && span.SourceRef != "draft" {
				return candidate, ErrInvalidProposal
			}
			if d.Choice == "selected_remote" && span.SourceRef != "remote" {
				return candidate, ErrInvalidProposal
			}
			for _, fact := range factNumbers.FindAll(sources[span.SourceRef].Body[span.Start:span.End], -1) {
				if !bytes.Contains(result, fact) {
					return candidate, ErrInvalidProposal
				}
			}
		}
	}
	if r.Kind == "merge" {
		baseFacts := map[string]bool{}
		if base, ok := sources["base"]; ok {
			for _, fact := range factNumbers.FindAll(base.Body, -1) {
				baseFacts[string(fact)] = true
			}
		}
		for _, fact := range factNumbers.FindAll(source.Body, -1) {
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
			for _, fact := range re.FindAll(source.Body, -1) {
				known[string(fact)] = true
			}
		}
		for _, fact := range re.FindAll(body, -1) {
			if !known[string(fact)] {
				return false
			}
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
	start, end int
	text       string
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
		return []sourceEdit{{prefix, a, strings.Join(changed[prefix:b], "")}}, nil
	}
	if int64(a-prefix)*int64(b-prefix) > 4_000_000 {
		return nil, ErrContextLimit
	}
	matcher := difflib.NewMatcherWithJunk(base[prefix:a], changed[prefix:b], false, nil)
	var out []sourceEdit
	for _, op := range matcher.GetOpCodes() {
		if op.Tag != 'e' {
			// Equal-length replacements still contain independent line edits.
			// Keeping them grouped would let a conflict on the first line hide
			// an unrelated remote update on the next line.
			if op.Tag == 'r' && op.I2-op.I1 == op.J2-op.J1 {
				for offset := 0; offset < op.I2-op.I1; offset++ {
					out = append(out, sourceEdit{prefix + op.I1 + offset, prefix + op.I1 + offset + 1, changed[prefix+op.J1+offset]})
				}
				continue
			}
			out = append(out, sourceEdit{prefix + op.I1, prefix + op.I2, strings.Join(changed[prefix+op.J1:prefix+op.J2], "")})
		}
	}
	return out, nil
}
func editsOverlap(a, b sourceEdit) bool {
	if a.start == a.end || b.start == b.end {
		return a.start <= b.end && b.start <= a.end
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
	for _, pair := range [][2][]sourceEdit{{left, right}, {right, left}} {
		for _, edit := range pair[0] {
			conflict := false
			for _, other := range pair[1] {
				if editsOverlap(edit, other) {
					conflict = true
					break
				}
			}
			if conflict {
				continue
			}
			if edit.text != "" {
				if !bytes.Contains(result, []byte(edit.text)) {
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
	// Outside all changed source hunks, preserve the exact original context.
	all := append(append([]sourceEdit(nil), left...), right...)
	sort.Slice(all, func(i, j int) bool { return all[i].start < all[j].start })
	position := 0
	for _, edit := range all {
		if edit.start > position {
			unchanged := strings.Join(lines[position:edit.start], "")
			if strings.TrimSpace(unchanged) != "" && !bytes.Contains(result, []byte(unchanged)) {
				return ErrInvalidProposal
			}
		}
		if edit.end > position {
			position = edit.end
		}
	}
	if position < len(lines) {
		unchanged := strings.Join(lines[position:], "")
		if strings.TrimSpace(unchanged) != "" && !bytes.Contains(result, []byte(unchanged)) {
			return ErrInvalidProposal
		}
	}
	return nil
}
