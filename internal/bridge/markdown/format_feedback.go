package markdown

import (
	"regexp"
	"slices"
	"strings"

	"github.com/yuin/goldmark/ast"
	tableast "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/text"
)

var formatNumber = regexp.MustCompile(`[+−-]?\p{N}+(?:[.,]\p{N}+)*`)

const formatGenericRejection = "format_content_or_structure_not_preserved"

type formatEvidence struct {
	images, links, code, tables, numbers []string
	tablesSupported                      bool
}

// FormatRejectionCode reports an independently visible change category after
// rejection. It carries no document values or authority to accept a proposal.
func FormatRejectionCode(before, after []byte) string {
	if validate(before) != nil || validate(after) != nil {
		return formatGenericRejection
	}
	left, right := inspectFormatEvidence(before), inspectFormatEvidence(after)
	switch {
	case !slices.Equal(left.images, right.images):
		return "format_resource_reference_changed"
	case !slices.Equal(left.links, right.links):
		return "format_link_target_changed"
	case !slices.Equal(left.code, right.code):
		return "format_code_changed"
	case left.tablesSupported && right.tablesSupported && !slices.Equal(left.tables, right.tables):
		return "format_table_changed"
	case !slices.Equal(left.numbers, right.numbers):
		return "format_number_changed"
	default:
		return formatGenericRejection
	}
}

func inspectFormatEvidence(source []byte) formatEvidence {
	codec := defaultCodec()
	root := parser().Parser().Parse(text.NewReader(source))
	result := formatEvidence{tablesSupported: true}
	var visible strings.Builder
	_ = ast.Walk(root, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			if n.Type() == ast.TypeBlock {
				visible.WriteByte(' ')
			}
			return ast.WalkContinue, nil
		}
		switch v := n.(type) {
		case *ast.Image:
			result.images = append(result.images, string(v.Destination)+"\x00"+string(v.Title))
			return ast.WalkSkipChildren, nil
		case *ast.Link:
			result.links = append(result.links, string(v.Destination)+"\x00"+string(v.Title))
		case *ast.AutoLink:
			result.links = append(result.links, string(v.URL(source))+"\x00")
		case *ast.FencedCodeBlock:
			result.code = append(result.code, string(v.Language(source))+"\x00"+string(v.Lines().Value(source)))
			return ast.WalkSkipChildren, nil
		case *ast.CodeBlock:
			result.code = append(result.code, "\x00"+string(v.Lines().Value(source)))
			return ast.WalkSkipChildren, nil
		case *ast.CodeSpan:
			result.code = append(result.code, string(v.Text(source)))
			visible.WriteByte(' ')
			return ast.WalkSkipChildren, nil
		case *tableast.Table:
			table, err := codec.nodeXML(v, source)
			if err != nil {
				result.tablesSupported = false
				break
			}
			result.tables = append(result.tables, digest(table))
		case *ast.Text:
			visible.Write(v.Value(source))
			if v.SoftLineBreak() || v.HardLineBreak() {
				visible.WriteByte(' ')
			}
		case *ast.String:
			visible.Write(v.Value)
		}
		return ast.WalkContinue, nil
	})
	result.numbers = formatNumber.FindAllString(visible.String(), -1)
	return result
}
