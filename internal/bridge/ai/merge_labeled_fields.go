package ai

import (
	"strings"
	"unicode"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
)

type documentFields struct {
	keys      map[int]string
	positions map[string]int
}

// Only plain top-level Markdown paragraph lines can establish field identity.
// A unique literal label in both inputs is required; code, lists, headings
// and quoted text keep the existing diff behavior.
func scanDocumentFields(lines []string) documentFields {
	body := []byte(strings.Join(lines, ""))
	doc := goldmark.DefaultParser().Parse(text.NewReader(body))
	offsets := make(map[int]int, len(lines))
	offset := 0
	for i, line := range lines {
		offsets[offset] = i
		offset += len(line)
	}
	fields := documentFields{keys: map[int]string{}, positions: map[string]int{}}
	for node := doc.FirstChild(); node != nil; node = node.NextSibling() {
		if node.Kind() != ast.KindParagraph {
			continue
		}
		for i := 0; i < node.Lines().Len(); i++ {
			line, ok := offsets[node.Lines().At(i).Start]
			if !ok {
				continue
			}
			key := explicitFieldKey(lines[line])
			if key == "" {
				continue
			}
			fields.keys[line] = key
			if _, duplicate := fields.positions[key]; duplicate {
				fields.positions[key] = -1
			} else {
				fields.positions[key] = line
			}
		}
	}
	return fields
}

func explicitFieldKey(line string) string {
	index := strings.IndexAny(line, ":：")
	if index < 0 {
		return ""
	}
	label := line[:index]
	if label == "" || label != strings.TrimSpace(label) || len(label) > 96 || strings.Contains(label, "DBAI_REF_") {
		return ""
	}
	// ASCII labels need a separator space so schemes such as https:// do not
	// become field identities. The full-width separator is explicit on its own.
	value := line[index+1:]
	if line[index] != ':' {
		value = line[index+len("："):]
	} else if !strings.HasPrefix(value, " ") {
		return ""
	}
	if strings.TrimSpace(value) == "" {
		return ""
	}
	for i, r := range label {
		if unicode.IsLetter(r) || i > 0 && (unicode.IsMark(r) || unicode.IsDigit(r) || r == ' ' || r == '_' || r == '-') {
			continue
		}
		return ""
	}
	return label
}

func labeledReplacementEdits(base, changed []string, left, right documentFields, first, last, start, end int) ([]sourceEdit, bool) {
	var edits []sourceEdit
	cursor := start
	for i := first; i < last; i++ {
		key := left.keys[i]
		match, found := right.positions[key]
		if key == "" || left.positions[key] != i || !found || match < cursor || match >= end {
			return nil, false
		}
		if cursor < match {
			edits = append(edits, sourceEdit{i, i, strings.Join(changed[cursor:match], ""), cursor, match})
		}
		if base[i] != changed[match] {
			edits = append(edits, sourceEdit{i, i + 1, changed[match], match, match + 1})
		}
		cursor = match + 1
	}
	if cursor < end {
		edits = append(edits, sourceEdit{last, last, strings.Join(changed[cursor:end], ""), cursor, end})
	}
	return edits, true
}
