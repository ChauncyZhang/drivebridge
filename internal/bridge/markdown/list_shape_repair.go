package markdown

import (
	"bytes"
	"slices"

	"github.com/rclone/rclone/internal/bridge/model"
)

// planIsolatedBulletRepair proves a change from a unique top-level paragraph
// to one isolated unordered item with the same content. Other edits must first
// pass the existing planner and its normal readback before the shape changes.
func (codec *Codec) planIsolatedBulletRepair(desired []byte, current model.DocView) (model.MergeResult, bool) {
	empty := model.MergeResult{}
	old, err := codec.parseMarkdown(current.Markdown, &current)
	if err != nil || len(old) != len(current.Blocks) {
		return empty, false
	}
	next, err := codec.parseMarkdown(desired, &current)
	if err != nil || len(old) != len(next) {
		return empty, false
	}

	knownIDs := make(map[string]bool, len(old))
	knownHashes := make(map[string]int, len(old))
	wantedHashes := make(map[string]int, len(next))
	for i, block := range current.Blocks {
		if block.RemoteID == "" || knownIDs[block.RemoteID] || old[i].Kind != block.Kind || old[i].Hash != block.Hash {
			return empty, false
		}
		knownIDs[block.RemoteID] = true
		knownHashes[block.Hash]++
		wantedHashes[next[i].Hash]++
	}

	var grounded bytes.Buffer
	last := 0
	var first model.Operation
	targets := make(map[string]bool)
	for i, want := range next {
		if old[i].Kind == want.Kind {
			continue
		}
		block := current.Blocks[i]
		if block.Kind != "p" || want.Kind != "ul/li" ||
			block.Opaque || block.Readable || want.Opaque || want.Readable ||
			knownHashes[block.Hash] != 1 || wantedHashes[want.Hash] != 1 ||
			(i > 0 && next[i-1].parent != "") || (i+1 < len(next) && next[i+1].parent != "") ||
			!sameParagraphAndBullet(block.RawXML, want.xml) {
			return empty, false
		}
		if want.Start < last || want.End < want.Start || want.End > len(desired) ||
			old[i].Start < 0 || old[i].End < old[i].Start || old[i].End > len(current.Markdown) {
			return empty, false
		}
		grounded.Write(desired[last:want.Start])
		grounded.Write(current.Markdown[old[i].Start:old[i].End])
		last = want.End
		targets[block.RemoteID] = true
		if first.Kind == "" {
			first = operation(model.OperationBlockReplace, block.RemoteID, "", model.OperationPayload{
				BeforeHash: block.Hash, AfterHash: want.Hash, XML: insertionXML(want),
			})
		}
	}
	if first.Kind == "" {
		return empty, false
	}
	grounded.Write(desired[last:])
	plan, err := codec.PlanStepWithBase(current.Markdown, grounded.Bytes(), current, current)
	if err != nil || plan.ConflictReason != "" || slices.ContainsFunc(plan.Operations, func(op model.Operation) bool {
		return op.Kind != model.OperationBlockReplace || targets[op.BlockID]
	}) {
		return empty, false
	}
	if len(plan.Operations) > 0 {
		first = plan.Operations[0]
	}
	return model.MergeResult{Markdown: bytes.Clone(desired), Deferred: true, Operations: []model.Operation{first}}, true
}

func sameParagraphAndBullet(raw []byte, itemXML string) bool {
	paragraph, err := parseXML(raw)
	if err != nil || len(paragraph) != 1 || paragraph[0].tag != "p" || !paragraph[0].allowed() {
		return false
	}
	item, err := parseXML([]byte(itemXML))
	if err != nil || len(item) != 1 || item[0].tag != "li" || !item[0].allowed() {
		return false
	}
	for _, child := range paragraph[0].kids {
		if child.tag != "" {
			return false
		}
	}
	paragraph[0].tag = "li"
	return semanticXML(paragraph[0]) == semanticXML(item[0])
}

// A paragraph and an unordered item have distinct structural identities even
// when both texts change. Use this evidence only for a complete two-block view
// with unchanged shape and individual, directly addressable cloud blocks.
func planUniqueParagraphAndListEdits(desired []byte, current model.DocView, old, next []atom) (model.MergeResult, bool) {
	empty := model.MergeResult{}
	if len(current.Blocks) != 2 || len(old) != 2 || len(next) != 2 || old[0].Kind == old[1].Kind ||
		current.Blocks[0].RemoteID == current.Blocks[1].RemoteID {
		return empty, false
	}
	var currentText, desiredText, replacement [2]string
	for i, block := range current.Blocks {
		if (block.Kind != "p" && block.Kind != "ul/li") || block.Kind != old[i].Kind || old[i].Kind != next[i].Kind ||
			old[i].Hash != block.Hash || old[i].Hash == next[i].Hash ||
			block.Opaque || block.Readable || block.RemoteID == "" || next[i].Opaque || next[i].Readable {
			return empty, false
		}
		var ok bool
		if currentText[i], ok = simpleBlockText(block.RawXML); !ok {
			return empty, false
		}
		if desiredText[i], ok = simpleBlockText([]byte(next[i].xml)); !ok {
			return empty, false
		}
		bound := old[i]
		bound.RawXML = block.RawXML
		xml, err := replacementXMLMode(bound, next[i], false)
		if err != nil {
			return empty, false
		}
		replacement[i] = xml
	}
	if currentText[0] == currentText[1] || desiredText[0] == desiredText[1] ||
		currentText[0] == desiredText[1] || currentText[1] == desiredText[0] {
		return empty, false
	}
	return model.MergeResult{Markdown: bytes.Clone(desired), Deferred: true, Operations: []model.Operation{
		operation(model.OperationBlockReplace, current.Blocks[0].RemoteID, "", model.OperationPayload{
			BeforeHash: current.Blocks[0].Hash, AfterHash: semanticHash(next[0].Kind, replacement[0]), XML: replacement[0],
		}),
	}}, true
}

func simpleBlockText(raw []byte) (string, bool) {
	nodes, err := parseXML(raw)
	if err != nil || len(nodes) != 1 || !nodes[0].allowed() {
		return "", false
	}
	for _, child := range nodes[0].kids {
		if child.tag != "" {
			return "", false
		}
	}
	text := plainText(nodes[0])
	return text, text != ""
}
