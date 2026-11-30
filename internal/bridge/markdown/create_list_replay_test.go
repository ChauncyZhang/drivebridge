package markdown

import (
	"bytes"
	"testing"
)

func TestReplayCreateListContinuation(t *testing.T) {
	const source = "## Before\n\n" +
		"7. First\n\n   ```text\n   123  \n   ```\n\n" +
		"   **正文** using [link](https://example.org/42).\n   second physical line.\n\n" +
		"   Next paragraph.\n7. Following\n\n## After\n"
	const expected = "## Before\n\n" +
		"7. First\n\n   ```text\n   123  \n   ```\n\n" +
		"**正文** using [link](https://example.org/42).\nsecond physical line.\n\n" +
		"Next paragraph.\n\n8. Following\n\n## After\n"
	codec := defaultCodec()
	for _, tc := range []struct {
		name, lineEnding string
	}{
		{"LF", "\n"},
		{"CRLF", "\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := bytes.ReplaceAll([]byte(source), []byte("\n"), []byte(tc.lineEnding))
			want := bytes.ReplaceAll([]byte(expected), []byte("\n"), []byte(tc.lineEnding))
			got, err := codec.ReplayCreateListContinuation(in)
			if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("expected exact minimal rewrite, got %q: %v", got, err)
			}
			proof, err := codec.CheckCreateTransform(in, got)
			if err != nil || !proof.Valid || len(proof.Losses) != 1 {
				t.Fatal("independent creation preservation proof failed", proof, err)
			}
			again, err := codec.ReplayCreateListContinuation(got)
			if err != nil || !bytes.Equal(got, again) {
				t.Fatal("replay was not idempotent", err)
			}
			if _, err := codec.CheckTransform(in, got); err == nil {
				t.Fatal("existing-document proof accepted the creation-only conversion")
			}
		})
	}
}

func TestReplayCreateListContinuationLeavesUnrelatedContentAlone(t *testing.T) {
	codec := defaultCodec()
	for _, src := range []string{
		"```text\n1. this is literal\n   text after\n```\n",
		"1. First\n\n   ```text\n   content\n   ```\n",
		"1. First\n\n   ```text\n   content\n   ```\n\nA separate paragraph.\n",
		"- First\n\n  ```text\n  content\n  ```\n\n  Paragraph.\n",
		"| A | B |\n| --- | --- |\n| link | [ref](https://example.org) |\n",
	} {
		got, err := codec.ReplayCreateListContinuation([]byte(src))
		if err != nil || string(got) != src {
			t.Fatal("unrelated layout changed", string(got), err)
		}
	}

	unproved := []byte("1. First\n\n   ```text\n   content\n   ```\n\n   2. Child item.\n\n   Trailing paragraph.\n")
	encoded, err := codec.Encode(unproved)
	if err != nil || ValidateCreateXML(encoded) == nil {
		t.Fatal("test does not exercise a blocked structure", err)
	}
	if candidate, err := codec.ReplayCreateListContinuation(unproved); err == nil || candidate != nil {
		t.Fatal("unsupported shape yielded a reusable replacement", err)
	}
}
