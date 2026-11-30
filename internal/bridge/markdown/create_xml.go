package markdown

import (
	"bytes"
	"strings"
)

const CreateListContinuation = "create_list_continuation"

// ValidateCreateXML guards a layout that the Feishu document creation route
// loses on import. Existing document edits use their independent operation
// verification.
func ValidateCreateXML(body []byte) error {
	if !bytes.Contains(body, []byte("<ol")) {
		return nil
	}
	roots, err := parseXML(body)
	if err != nil {
		return err
	}
	for _, n := range roots {
		if dropsOrderedListContinuation(n) {
			return unsupported(CreateListContinuation)
		}
	}
	return nil
}

func dropsOrderedListContinuation(n *xnode) bool {
	if n.tag == "ol" {
		for _, item := range n.kids {
			if item.tag != "li" {
				continue
			}
			sawCode := false
			for _, child := range item.kids {
				if child.tag == "p" && sawCode {
					return true
				}
				sawCode = sawCode || child.tag == "pre"
			}
		}
	}
	for _, child := range n.kids {
		if dropsOrderedListContinuation(child) {
			return true
		}
	}
	return false
}

// CheckCreateTransform also admits the narrowly defined import workaround:
// split a top-level ordered list after the code-bearing item and keep its
// trailing paragraphs as separate blocks. The original ordinal stays on each
// item. This proof does not authorize changes to an existing cloud document.
func (c *Codec) CheckCreateTransform(before, after []byte) (TransformProof, error) {
	proof, err := c.CheckTransform(before, after)
	if err == nil {
		return proof, nil
	}
	original, originalErr := c.Encode(before)
	if originalErr != nil {
		return proof, err
	}
	converted, convertedErr := c.Encode(after)
	if convertedErr != nil || ValidateCreateXML(converted) != nil {
		return proof, err
	}
	expected, changed := createListProjection(original, true)
	if !changed {
		return proof, err
	}
	actual, _ := createListProjection(converted, false)
	if expected != actual {
		return proof, err
	}
	hash := digest(expected)
	return TransformProof{
		Valid: true, BeforeHash: hash, AfterHash: hash,
		Losses: []string{"paragraphs after code moved outside ordered list items for document creation"},
	}, nil
}

func createListProjection(body []byte, split bool) (string, bool) {
	roots, err := parseXML(body)
	if err != nil {
		return "", false
	}
	var out strings.Builder
	changed := false
	for _, root := range roots {
		if root.tag != "ol" || !simpleList(root) {
			out.WriteString(serialize(root))
			continue
		}
		var items []*xnode
		flush := func() {
			if len(items) > 0 {
				out.WriteString(serialize(&xnode{tag: "ol", attrs: root.attrs, kids: items}))
				items = nil
			}
		}
		for _, raw := range elements(root) {
			item := *raw
			item.kids = explicitListParagraph(raw.kids)
			var trailing []*xnode
			if split {
				trailing = listParagraphsAfterCode(item.kids)
				item.kids = item.kids[:len(item.kids)-len(trailing)]
			}
			items = append(items, &item)
			if len(trailing) > 0 {
				changed = true
				flush()
				for _, paragraph := range trailing {
					out.WriteString(serialize(paragraph))
				}
			}
		}
		flush()
	}
	return out.String(), changed
}

// CommonMark omits the first paragraph wrapper in a tight list. Splitting a
// loose list can make either remaining list tight without changing its text.
func explicitListParagraph(children []*xnode) []*xnode {
	for i, child := range children {
		switch child.tag {
		case "", "a", "b", "em", "i", "u", "s", "del", "code", "br", "span", "img", "input":
			continue
		}
		if i == 0 {
			return children
		}
		return append([]*xnode{{tag: "p", kids: children[:i]}}, children[i:]...)
	}
	if len(children) == 0 {
		return children
	}
	return []*xnode{{tag: "p", kids: children}}
}

func listParagraphsAfterCode(children []*xnode) []*xnode {
	end := len(children)
	start := end
	for start > 0 && children[start-1].tag == "p" {
		start--
	}
	if start == end || start == 0 || children[start-1].tag != "pre" {
		return nil
	}
	return children[start:]
}
