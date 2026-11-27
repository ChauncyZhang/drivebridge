package ai

import (
	"fmt"
	"strings"

	"github.com/rclone/rclone/internal/bridge/model"
)

// mergeChange refers only to the already masked model input. It never exposes
// original resource references or turns a model decision into execution proof.
type mergeChange struct {
	ID        string              `json:"hunk_id"`
	Range     model.AISourceRange `json:"range"`
	Base      model.AISourceRange `json:"base_range"`
	Conflicts []string            `json:"conflicts_with"`
	Ambiguous bool                `json:"ambiguous_overlap,omitempty"`
}

func mergeChanges(c model.AICapture) ([]mergeChange, error) {
	sources, err := sourceTable(c)
	if err != nil {
		return nil, err
	}
	localRef := "local"
	if c.DraftEdited {
		localRef = "draft"
	}
	base, hasBase := sources["base"]
	local, hasLocal := sources[localRef]
	remote, hasRemote := sources["remote"]
	changes := []mergeChange{}
	// Capability checks and merges without a baseline have no three-way diff.
	if !hasBase || !hasLocal || !hasRemote {
		return changes, nil
	}
	baseLines := strings.SplitAfter(string(base.Body), "\n")
	left, err := lineEdits(baseLines, strings.SplitAfter(string(local.Body), "\n"))
	if err != nil {
		return nil, err
	}
	right, err := lineEdits(baseLines, strings.SplitAfter(string(remote.Body), "\n"))
	if err != nil {
		return nil, err
	}
	for _, pair := range []struct {
		source       model.AISource
		edits, other []sourceEdit
		otherRef     string
	}{{local, left, right, "remote"}, {remote, right, left, localRef}} {
		lines := strings.SplitAfter(string(pair.source.Body), "\n")
		for i, edit := range pair.edits {
			change := mergeChange{
				ID:        fmt.Sprintf("%s-%d", pair.source.Ref, i+1),
				Range:     lineSourceRange(pair.source.Ref, lines, edit.sourceStart, edit.sourceEnd),
				Base:      lineSourceRange("base", baseLines, edit.start, edit.end),
				Conflicts: []string{},
				Ambiguous: ambiguousCompoundOverlap(edit, pair.other),
			}
			for j, other := range pair.other {
				if editsOverlap(edit, other) && edit.text != other.text {
					change.Conflicts = append(change.Conflicts, fmt.Sprintf("%s-%d", pair.otherRef, j+1))
				}
			}
			changes = append(changes, change)
		}
	}
	return changes, nil
}

// Unequal multiline replacements have no established per-line correspondence.
// Overlap cannot authorize discarding the whole range: it may also contain
// independent edits or insertions. Leave these untouched until finer evidence
// can establish their boundaries rather than guess a positional alignment.
func ambiguousCompoundOverlap(edit sourceEdit, others []sourceEdit) bool {
	baseLines, changedLines := edit.end-edit.start, edit.sourceEnd-edit.sourceStart
	if baseLines == changedLines || baseLines == 0 || changedLines <= 1 {
		return false
	}
	for _, other := range others {
		if editsOverlap(edit, other) && edit.text != other.text {
			return true
		}
	}
	return false
}

func lineSourceRange(ref string, lines []string, start, end int) model.AISourceRange {
	r := model.AISourceRange{SourceRef: ref}
	for i, line := range lines {
		if i < start {
			r.Start += len(line)
		}
		if i < end {
			r.End += len(line)
		}
	}
	return r
}
