package markdown

import (
	"bytes"
	"slices"
	"strconv"
	"strings"

	"github.com/rclone/rclone/internal/bridge/model"
)

// SameCreateRepairBody allows the original executor to change only the
// document's title after the completed paragraph insertions were sealed.
func SameCreateRepairBody(sealed, observed model.DocView) bool {
	if sealed.ProjectionVersion != observed.ProjectionVersion || !bytes.Equal(sealed.ReferenceMap, observed.ReferenceMap) {
		return false
	}
	if bytes.Equal(sealed.XML, observed.XML) {
		return true
	}
	before, beforeErr := parseXML(sealed.XML)
	after, afterErr := parseXML(observed.XML)
	if beforeErr != nil || afterErr != nil || len(before) == 0 || len(after) == 0 {
		return false
	}
	a, b := before[0], after[0]
	return a.tag == "title" && b.tag == "title" && slices.Equal(a.attrs, b.attrs) &&
		len(elements(a)) == 0 && len(elements(b)) == 0 &&
		bytes.Equal(sealed.XML[:a.start], observed.XML[:b.start]) &&
		bytes.Equal(sealed.XML[a.end:], observed.XML[b.end:])
}

// PlanCreateLossInsertion binds one derived insertion to the exact before
// view. The executor must still prove native sibling order and admit dispatch.
func (c *Codec) PlanCreateLossInsertion(before model.DocView, insertion CreateLossInsertion) (model.Operation, error) {
	payload := model.OperationPayload{
		XML:            insertion.ParagraphXML,
		CreateListLoss: &model.CreateListLossBoundary{NextID: insertion.NextID},
	}
	op := operation(model.OperationBlockInsertAfter, "", insertion.AfterID, payload)
	payload.ContextHash = createLossStepHash(before, op, payload)
	if _, _, _, valid := createLossStep(before, op, payload); !valid {
		return model.Operation{}, model.ErrUnsupportedContent
	}
	return operation(op.Kind, op.BlockID, op.AfterBlockID, payload), nil
}

func createLossStepHash(before model.DocView, op model.Operation, p model.OperationPayload) string {
	return digest(strings.Join([]string{
		CreateListContinuation, before.Revision, strconv.Itoa(before.ProjectionVersion),
		string(before.XML), string(before.ReferenceMap), op.AfterBlockID, p.CreateListLoss.NextID, p.XML,
	}, "\x00"))
}

func createLossStep(before model.DocView, op model.Operation, p model.OperationPayload) (prefix, suffix []byte, paragraphs []*xnode, valid bool) {
	revision, err := strconv.ParseUint(before.Revision, 10, 64)
	if err != nil || revision == 0 || p.CreateListLoss == nil || op.Kind != model.OperationBlockInsertAfter ||
		op.BlockID != "" || op.AfterBlockID == "" || p.ExplicitResolution || p.BeforeHash != "" || p.AfterHash != "" ||
		p.ContextHash != createLossStepHash(before, op, p) {
		return nil, nil, nil, false
	}
	paragraphs, err = parseXML([]byte(p.XML))
	if err != nil || len(paragraphs) == 0 {
		return nil, nil, nil, false
	}
	var canonical strings.Builder
	for _, n := range paragraphs {
		if n.tag != "p" || len(n.attrs) != 0 || len(n.kids) == 0 {
			return nil, nil, nil, false
		}
		if _, err := xmlMarkdown(n); err != nil {
			return nil, nil, nil, false
		}
		canonical.WriteString(serialize(n))
	}
	if p.XML != canonical.String() {
		return nil, nil, nil, false
	}
	at := -1
	for i, b := range before.Blocks {
		if b.RemoteID == op.AfterBlockID && b.Kind == "ol/li" && !b.Opaque {
			at = i
			break
		}
	}
	if at < 0 {
		return nil, nil, nil, false
	}
	next := ""
	if at+1 < len(before.Blocks) {
		next = before.Blocks[at+1].RemoteID
		if next == "" {
			return nil, nil, nil, false
		}
	}
	if next != p.CreateListLoss.NextID {
		return nil, nil, nil, false
	}
	roots, err := parseXML(before.XML)
	if err != nil {
		return nil, nil, nil, false
	}
	for _, list := range roots {
		if list.tag != "ol" || !simpleList(list) || len(list.attrs) != 0 {
			continue
		}
		items := elements(list)
		for i, item := range items {
			if item.attr("id") != op.AfterBlockID || !bytes.Equal(item.raw, before.Blocks[at].RawXML) {
				continue
			}
			children := elements(item)
			if len(children) == 0 || children[len(children)-1].tag != "pre" {
				return nil, nil, nil, false
			}
			if i+1 == len(items) {
				return before.XML[:list.end], before.XML[list.end:], paragraphs, true
			}
			if items[i+1].attr("id") != next {
				return nil, nil, nil, false
			}
			// Only the synthetic wrapper splits; all previously present bytes
			// including each list item and nested code block keep their position.
			prefix = append(bytes.Clone(before.XML[:item.end]), "</ol>"...)
			suffix = append([]byte("<ol>"), before.XML[item.end:]...)
			return prefix, suffix, paragraphs, true
		}
	}
	return nil, nil, nil, false
}

func verifyCreateLossStep(before, after model.DocView, op model.Operation, p model.OperationPayload) error {
	prefix, suffix, wanted, valid := createLossStep(before, op, p)
	beforeRevision, _ := strconv.ParseUint(before.Revision, 10, 64)
	afterRevision, revErr := strconv.ParseUint(after.Revision, 10, 64)
	if !valid || revErr != nil || afterRevision <= beforeRevision || before.ProjectionVersion != after.ProjectionVersion ||
		!bytes.Equal(before.ReferenceMap, after.ReferenceMap) || !bytes.HasPrefix(after.XML, prefix) ||
		!bytes.HasSuffix(after.XML, suffix) || len(after.XML) <= len(prefix)+len(suffix) {
		return model.ErrUnknownResult
	}
	// Parse the full observation to reject duplicated remote identities, even
	// when their duplicates occur outside the inserted paragraphs.
	roots, err := parseXML(after.XML)
	if err != nil {
		return model.ErrUnknownResult
	}
	position := len(prefix)
	end := len(after.XML) - len(suffix)
	index := 0
	for _, n := range roots {
		if n.start < position {
			continue
		}
		if n.start >= end {
			break
		}
		if index >= len(wanted) || n.start != position || n.end > end || n.attr("id") == "" ||
			serialize(n) != serialize(wanted[index]) {
			return model.ErrUnknownResult
		}
		position = n.end
		index++
	}
	if index != len(wanted) || position != end {
		return model.ErrUnknownResult
	}
	return nil
}
