package ai

import (
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/rclone/rclone/internal/bridge/markdown"
	"github.com/rclone/rclone/internal/bridge/model"
)

var mergeSentenceTokens = regexp.MustCompile(`[\p{Han}\p{Hiragana}\p{Katakana}]|[\p{L}\p{M}\p{N}_]+|[^\s\p{Z}]`)

func isSingleLineReplacement(edit sourceEdit) bool {
	return edit.end-edit.start == 1 && edit.sourceEnd-edit.sourceStart == 1
}

func singleLineReplacements(edits []sourceEdit) map[int]string {
	byLine := make(map[int]string)
	for _, edit := range edits {
		if isSingleLineReplacement(edit) {
			byLine[edit.start] = edit.text
		}
	}
	return byLine
}

// Keep the existing exact side choices. A newly synthesized line at a shared
// changed anchor must preserve independently identifiable phrases from both sides.
func checkOverlappingLines(base []string, local, remote []sourceEdit, result []byte) error {
	remoteByLine := singleLineReplacements(remote)
	var resultByLine map[int]string
	for _, edit := range local {
		other, overlap := remoteByLine[edit.start]
		if !overlap || !isSingleLineReplacement(edit) || edit.text == other {
			continue
		}
		if resultByLine == nil {
			edits, err := lineEdits(base, strings.SplitAfter(string(result), "\n"))
			if err != nil {
				return err
			}
			resultByLine = singleLineReplacements(edits)
		}
		line, identified := resultByLine[edit.start]
		if !identified || line != edit.text && line != other && !combinesSourcePhrases(edit.text, other, line) {
			return &ValidationError{Feedback: model.AIValidationFeedback{Code: "overlapping_line_requires_source_phrases", Field: "patches[].replacement"}}
		}
	}
	return nil
}

func combinesSourcePhrases(local, remote, result string) bool {
	leftText, leftErr := markdown.ReplayFixedPresentation([]byte(local))
	rightText, rightErr := markdown.ReplayFixedPresentation([]byte(remote))
	if leftErr != nil || rightErr != nil || strings.Count(string(leftText), "\n") != strings.Count(local, "\n") ||
		strings.Count(string(rightText), "\n") != strings.Count(remote, "\n") {
		return false
	}
	left := mergeSentenceTokens.FindAllString(string(leftText), -1)
	right := mergeSentenceTokens.FindAllString(string(rightText), -1)
	merged := mergeSentenceTokens.FindAllString(result, -1)
	prefix := 0
	for prefix < min(len(left), len(right)) && left[prefix] == right[prefix] {
		prefix++
	}
	l, r := len(left), len(right)
	for l > prefix && r > prefix && left[l-1] == right[r-1] {
		l--
		r--
	}
	leftChange, rightChange := left[prefix:l], right[prefix:r]
	if len(leftChange) == 0 || len(rightChange) == 0 {
		return false
	}
	// Overlapping replacement phrases cannot be treated as two independent
	// additions. This also keeps a negated or qualified value from appearing
	// once with its condition and again as a separate unqualified value.
	leftTokens := make(map[string]bool, len(leftChange))
	for _, word := range leftChange {
		leftTokens[strings.ToLower(word)] = true
	}
	for _, word := range rightChange {
		if leftTokens[strings.ToLower(word)] {
			return false
		}
	}
	if fitsSourcePhrases(merged, left[:prefix], leftChange, rightChange, left[l:]) {
		return true
	}
	// Each intact phrase may keep its common lexical tail, such as "local
	// choice and remote choice". Shared closing punctuation remains once.
	end := len(left)
	for end > l && strings.IndexFunc(left[end-1], func(r rune) bool { return !unicode.IsPunct(r) }) == -1 {
		end--
	}
	if end == l {
		return false
	}
	return fitsSourcePhrases(merged, left[:prefix], left[prefix:end], right[prefix:r+end-l], left[end:])
}

func fitsSourcePhrases(merged, prefix, leftChange, rightChange, suffix []string) bool {
	suffixStart := len(merged) - len(suffix)
	if suffixStart < len(prefix) || !slices.Equal(merged[:len(prefix)], prefix) || !slices.Equal(merged[suffixStart:], suffix) {
		return false
	}
	middle := merged[len(prefix):suffixStart]
	for _, pair := range [][2][]string{{leftChange, rightChange}, {rightChange, leftChange}} {
		end := len(middle) - len(pair[1])
		if end < len(pair[0]) || !slices.Equal(middle[:len(pair[0])], pair[0]) || !slices.Equal(middle[end:], pair[1]) {
			continue
		}
		switch end - len(pair[0]) {
		case 0:
			return true
		case 1:
			switch middle[len(pair[0])] {
			case "and", "和", "与", "及":
				return true
			}
		}
	}
	return false
}
