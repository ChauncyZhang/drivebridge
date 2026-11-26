package ai

import (
	"bytes"
	"errors"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/rclone/rclone/internal/bridge/model"
)

var ErrContextLimit = errors.New("AI context cannot completely cover the change")

type SourceMapping struct {
	GapOrder         []string
	Original, Masked []byte
	Start, End       int
	Tokens           map[string]string
}
type SourceMap map[string]SourceMapping

func (m SourceMap) Restore(ref string, body []byte) ([]byte, error) {
	s, ok := m[ref]
	if !ok || !utf8.Valid(body) {
		return nil, ErrContextLimit
	}
	remaining := string(body)
	previous := -1
	for _, gap := range s.GapOrder {
		at := strings.Index(remaining, gap)
		if at <= previous {
			return nil, errors.New("shared unchanged windows reordered")
		}
		previous = at
	}
	for marker, literal := range s.Tokens {
		if strings.Count(remaining, marker) != bytes.Count(s.Masked, []byte(marker)) {
			return nil, errors.New("protected resource reference changed")
		}
		_ = literal
	}
	for _, side := range m {
		for marker, literal := range side.Tokens {
			remaining = strings.ReplaceAll(remaining, marker, literal)
		}
	}
	if strings.Contains(remaining, "DBAI_REF_") {
		return nil, errors.New("unknown resource reference")
	}
	result := append([]byte(nil), s.Original[:s.Start]...)
	result = append(result, []byte(remaining)...)
	result = append(result, s.Original[s.End:]...)
	return result, nil
}

func BuildContext(expected model.AIExpected, bodies map[string][]byte, protected []string, limit int) (capture model.AICapture, mapping SourceMap, err error) {
	capture = model.AICapture{Expected: expected, Sources: []model.AISource{}, Coverage: []model.AISourceRange{}, Protected: []model.AISourceRange{}}
	mapping = SourceMap{}
	if limit <= 0 {
		limit = 64 << 10
	}
	protected = append([]string(nil), protected...)
	for _, body := range bodies {
		protected = append(protected, sensitiveDestinations(body)...)
	}
	sort.SliceStable(protected, func(i, j int) bool { return len(protected[i]) > len(protected[j]) })
	refs := make([]string, 0, len(bodies))
	total := 0
	for ref, body := range bodies {
		if !utf8.Valid(body) || bytes.IndexByte(body, 0) >= 0 {
			return capture, nil, ErrContextLimit
		}
		refs = append(refs, ref)
		total += len(body)
	}
	sort.Strings(refs)
	windowed := total > limit
	compressed := map[string][]byte{}
	gaps := map[string]map[string]string{}
	if windowed {
		compressed, gaps, err = contextWindows(bodies)
		if err != nil {
			return capture, nil, err
		}
	}
	total = 0
	for _, ref := range refs {
		original := bodies[ref]
		start, end := 0, len(original)
		if bytes.Contains(original, []byte("DBAI_REF_")) {
			return capture, nil, errors.New("reserved source marker")
		}
		masked := string(original)
		tokens := map[string]string{}
		if windowed {
			masked = string(compressed[ref])
			for marker, literal := range gaps[ref] {
				tokens[marker] = literal
			}
		}
		for _, literal := range protected {
			if len(literal) < 6 || !strings.Contains(masked, literal) {
				continue
			}
			marker := "DBAI_REF_" + hashBytes([]byte(literal))[:24]
			tokens[marker] = literal
			masked = strings.ReplaceAll(masked, literal, marker)
		}
		body := []byte(masked)
		total += len(body)
		if total > limit {
			return capture, nil, ErrContextLimit
		}
		gapOrder := []string{}
		for gap := range gaps[ref] {
			gapOrder = append(gapOrder, gap)
		}
		sort.Slice(gapOrder, func(i, j int) bool { return strings.Index(masked, gapOrder[i]) < strings.Index(masked, gapOrder[j]) })
		mapping[ref] = SourceMapping{GapOrder: gapOrder, Original: bytes.Clone(original), Masked: bytes.Clone(body), Start: start, End: end, Tokens: tokens}
		capture.Sources = append(capture.Sources, model.AISource{Ref: ref, Side: ref, SHA256: hashBytes(body), Body: body, OriginalStart: start, Complete: !windowed})
		capture.Coverage = append(capture.Coverage, model.AISourceRange{SourceRef: ref, Start: 0, End: len(body)})
		for marker := range tokens {
			offset := 0
			for {
				at := strings.Index(masked[offset:], marker)
				if at < 0 {
					break
				}
				at += offset
				capture.Protected = append(capture.Protected, model.AISourceRange{SourceRef: ref, Start: at, End: at + len(marker)})
				offset = at + len(marker)
			}
		}
	}
	return
}

var sensitiveMachinePath = regexp.MustCompile(`(?:[A-Za-z]:\\|/(?:Users|home|private|Volumes|tmp)/)[^\s<>"')]+`)
var sensitiveURI = regexp.MustCompile(`(?i)(?:https?://|file:///|mailto:|data:)[^\s<>"')]+`)

func sensitiveDestinations(body []byte) []string {
	out := sensitiveURI.FindAllString(string(body), -1)
	out = append(out, sensitiveMachinePath.FindAllString(string(body), -1)...)
	root := goldmark.DefaultParser().Parse(text.NewReader(body))
	_ = ast.Walk(root, func(n ast.Node, enter bool) (ast.WalkStatus, error) {
		if !enter {
			return ast.WalkContinue, nil
		}
		switch v := n.(type) {
		case *ast.Link:
			out = append(out, string(v.Destination))
		case *ast.Image:
			out = append(out, string(v.Destination))
		case *ast.AutoLink:
			out = append(out, string(v.URL(body)))
		}
		return ast.WalkContinue, nil
	})
	return out
}

// Shared paragraph runs may be represented by immutable reversible markers.
// Every omitted byte is identical across every input, including edited drafts;
// all changed regions and two surrounding paragraph units remain explicit.
func contextWindows(bodies map[string][]byte) (map[string][]byte, map[string]map[string]string, error) {
	base, ok := bodies["base"]
	if !ok || bodies["local"] == nil || bodies["remote"] == nil {
		return nil, nil, ErrContextLimit
	}
	refs := []string{}
	units := map[string][]string{}
	unique := map[string]map[string]int{}
	different := false
	for ref, body := range bodies {
		refs = append(refs, ref)
		different = different || !bytes.Equal(base, body)
		parts := strings.SplitAfter(string(body), "\n\n")
		if len(parts) > 20000 {
			return nil, nil, ErrContextLimit
		}
		units[ref] = parts
		index := map[string]int{}
		for i, part := range parts {
			if _, exists := index[part]; exists {
				index[part] = -1
			} else {
				index[part] = i
			}
		}
		unique[ref] = index
	}
	if !different {
		return nil, nil, ErrContextLimit
	}
	sort.Strings(refs)
	type run struct {
		starts map[string]int
		length int
	}
	runs := []run{}
	var current *run
	for i, part := range units["base"] {
		positions := map[string]int{}
		shared := strings.TrimSpace(part) != ""
		for _, ref := range refs {
			at, exists := unique[ref][part]
			if !exists || at < 0 {
				shared = false
				break
			}
			positions[ref] = at
		}
		if !shared {
			current = nil
			continue
		}
		consecutive := current != nil
		if consecutive {
			for _, ref := range refs {
				if positions[ref] != current.starts[ref]+current.length {
					consecutive = false
					break
				}
			}
		}
		if !consecutive {
			runs = append(runs, run{starts: positions})
			current = &runs[len(runs)-1]
		}
		current.length++
		_ = i
	}
	out := map[string][]byte{}
	tokens := map[string]map[string]string{}
	cursors := map[string]int{}
	interior := 0
	omitted := false
	for _, ref := range refs {
		tokens[ref] = map[string]string{}
	}
	for _, run := range runs {
		if run.length <= 6 {
			continue
		}
		start := run.starts["base"]
		if start > 0 && start+run.length < len(units["base"]) {
			interior++
			if interior >= 8 {
				return nil, nil, ErrContextLimit
			}
		}
		literal := strings.Join(units["base"][start+2:start+run.length-2], "")
		marker := "DBAI_REF_" + hashBytes([]byte("gap:" + literal))[:24]
		omitted = true
		for _, ref := range refs {
			a := run.starts[ref] + 2
			b := run.starts[ref] + run.length - 2
			out[ref] = append(out[ref], []byte(strings.Join(units[ref][cursors[ref]:a], ""))...)
			out[ref] = append(out[ref], []byte(marker+"\n\n")...)
			tokens[ref][marker+"\n\n"] = literal
			cursors[ref] = b
		}
	}
	if !omitted {
		return nil, nil, ErrContextLimit
	}
	for _, ref := range refs {
		out[ref] = append(out[ref], []byte(strings.Join(units[ref][cursors[ref]:], ""))...)
	}
	return out, tokens, nil
}
