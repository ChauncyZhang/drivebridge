package markdown

import (
	"bytes"
	"errors"
	"strconv"

	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
)

// ReplayCreateListContinuation builds a minimal Markdown rewrite from source
// positions and checks it against the independently expected creation XML.
func (c *Codec) ReplayCreateListContinuation(source []byte) ([]byte, error) {
	encoded, err := c.Encode(source)
	if err != nil {
		return nil, err
	}
	layoutErr := ValidateCreateXML(encoded)
	if layoutErr == nil {
		return bytes.Clone(source), nil
	}
	var layout *ContentError
	if !errors.As(layoutErr, &layout) || layout.Detail != CreateListContinuation {
		return nil, layoutErr
	}
	frontEnd, err := yamlFrontMatterEnd(source)
	if err != nil {
		return nil, err
	}
	root := parser().Parser().Parse(text.NewReader(maskYAMLFrontMatter(source, frontEnd)))
	var edits []transformEdit
	for node := root.FirstChild(); node != nil; node = node.NextSibling() {
		list, ok := node.(*ast.List)
		if !ok || !list.IsOrdered() {
			continue
		}
		ordinal := list.Start
		for itemNode := list.FirstChild(); itemNode != nil; itemNode, ordinal = itemNode.NextSibling(), ordinal+1 {
			item := itemNode.(*ast.ListItem)
			firstParagraph := trailingListParagraph(item)
			if firstParagraph == nil {
				continue
			}
			for paragraph := firstParagraph; paragraph != nil; paragraph = paragraph.NextSibling() {
				lines := paragraph.Lines()
				for i := 0; i < lines.Len(); i++ {
					line := lines.At(i)
					start := sourceLineStart(source, line.Start)
					end := start + item.Offset
					if start < frontEnd || item.Offset < 1 || end > line.Start || len(bytes.Trim(source[start:end], " ")) != 0 {
						return nil, layoutErr
					}
					edits = append(edits, transformEdit{start: start, end: end})
				}
			}
			if next := item.NextSibling(); next != nil {
				restart, ok := createListRestartEdit(source, next.Pos(), list.Marker, ordinal+1)
				if !ok {
					return nil, layoutErr
				}
				edits = append(edits, restart)
			}
		}
	}
	if len(edits) == 0 {
		return nil, layoutErr
	}
	candidate, err := applyFormatEdits(source, edits)
	if err != nil {
		return nil, err
	}
	proof, err := c.CheckCreateTransform(source, candidate)
	if err != nil || !proof.Valid {
		return nil, layoutErr
	}
	return candidate, nil
}

func trailingListParagraph(item *ast.ListItem) ast.Node {
	var first ast.Node
	prior := item.LastChild()
	for prior != nil && prior.Kind() == ast.KindParagraph {
		first = prior
		prior = prior.PreviousSibling()
	}
	if prior == nil || prior.Kind() != ast.KindFencedCodeBlock {
		return nil
	}
	return first
}

func sourceLineStart(source []byte, position int) int {
	return bytes.LastIndexByte(source[:position], '\n') + 1
}

func createListRestartEdit(source []byte, position int, marker byte, ordinal int) (transformEdit, bool) {
	lineStart := sourceLineStart(source, position)
	start := lineStart
	for start < len(source) && source[start] == ' ' {
		start++
	}
	end := start
	for end < len(source) && source[end] >= '0' && source[end] <= '9' {
		end++
	}
	if start == end || end >= len(source) || source[end] != marker || lineStart == 0 {
		return transformEdit{}, false
	}
	replacement := strconv.Itoa(ordinal)
	prior := source[sourceLineStart(source, lineStart-1):lineStart]
	if len(bytes.TrimSpace(prior)) > 0 {
		sep := "\n"
		if bytes.HasSuffix(prior, []byte("\r\n")) {
			sep = "\r\n"
		}
		replacement = sep + string(source[lineStart:start]) + replacement
		start = lineStart
	}
	return transformEdit{start: start, end: end, replacement: replacement}, true
}
