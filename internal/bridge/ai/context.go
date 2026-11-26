package ai

import (
	"bytes"
	"errors"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/rclone/rclone/internal/bridge/model"
)

var ErrContextLimit = errors.New("AI context cannot completely cover the change")

type SourceMapping struct {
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
	for marker, literal := range s.Tokens {
		if strings.Count(remaining, marker) != bytes.Count(s.Masked, []byte(marker)) {
			return nil, errors.New("protected resource reference changed")
		}
		remaining = strings.ReplaceAll(remaining, marker, literal)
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
	prefix, suffix := 0, 0
	windowed := total > limit
	if windowed {
		base, b := bodies["base"]
		local, l := bodies["local"]
		remote, r := bodies["remote"]
		if !b || !l || !r {
			return capture, nil, ErrContextLimit
		}
		for prefix < len(base) && prefix < len(local) && prefix < len(remote) && base[prefix] == local[prefix] && base[prefix] == remote[prefix] {
			prefix++
		}
		for suffix < len(base)-prefix && suffix < len(local)-prefix && suffix < len(remote)-prefix && base[len(base)-1-suffix] == local[len(local)-1-suffix] && base[len(base)-1-suffix] == remote[len(remote)-1-suffix] {
			suffix++
		}
		if prefix == len(base) && prefix == len(local) && prefix == len(remote) {
			return capture, nil, ErrContextLimit
		}
	}
	total = 0
	for _, ref := range refs {
		original := bodies[ref]
		start, end := 0, len(original)
		if windowed {
			if ref == "draft" {
				return capture, nil, ErrContextLimit
			}
			start = prefix
			end = len(original) - suffix
			for start > 0 && original[start-1] != '\n' {
				start--
			}
			for end < len(original) && original[end] != '\n' {
				end++
			}
			if end < len(original) {
				end++
			}
			for n := 0; n < 2; n++ {
				if start > 0 {
					start = bytes.LastIndex(original[:start-1], []byte("\n\n"))
					if start < 0 {
						start = 0
					}
				}
				if end < len(original) {
					n := bytes.Index(original[end:], []byte("\n\n"))
					if n < 0 {
						end = len(original)
					} else {
						end += n + 2
					}
				}
			}
			if !utf8.Valid(original[start:end]) {
				return capture, nil, ErrContextLimit
			}
		}
		masked := string(original[start:end])
		tokens := map[string]string{}
		if strings.Contains(masked, "DBAI_REF_") {
			return capture, nil, errors.New("reserved source marker")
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
		mapping[ref] = SourceMapping{Original: bytes.Clone(original), Masked: bytes.Clone(body), Start: start, End: end, Tokens: tokens}
		capture.Sources = append(capture.Sources, model.AISource{Ref: ref, Side: ref, SHA256: hashBytes(body), Body: body, OriginalStart: start, Complete: start == 0 && end == len(original)})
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
