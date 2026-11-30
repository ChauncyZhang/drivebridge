package ai

import (
	"bytes"
	"testing"

	"github.com/rclone/rclone/internal/bridge/markdown"
)

func TestInferCompoundFormatRuleKeepsProtectedContent(t *testing.T) {
	base := markdown.StartupRuleBundle()
	before := []byte("先核对 <mark>合计 1729</mark> and [docs](https://example.invalid/a)\n\n• 第一项\n• 第二项\n\n| A | B |\n|---|---|\n| protected | 927 |\n\n![asset](opaque-resource.png)\n")
	after := []byte("先核对 合计 1729 and [docs](https://example.invalid/a)\n\n- 第一项\n- 第二项\n\n| A | B |\n|---|---|\n| protected | 927 |\n\n![asset](opaque-resource.png)\n")
	original, err := markdown.NewCodec(base)
	if err != nil {
		t.Fatal(err)
	}
	if proof, err := original.CheckTransform(before, after); err != nil || !proof.Valid {
		t.Fatalf("fixture must independently prove both formatting changes: %+v, %v", proof, err)
	}
	learned, err := InferFormatRules(base, before, after, "mount", "entry")
	if err != nil || len(learned) != 1 {
		t.Fatalf("independently verified combination must yield one reusable rule: %v, %v", learned, err)
	}
	base.ID = ""
	base.Learned = learned
	codec, err := markdown.NewCodec(base)
	if err != nil {
		t.Fatal(err)
	}
	next := []byte("second case <mark>不同 684</mark>\n\n• next item\n")
	normalized, err := codec.Normalize(next)
	if want := []byte("second case 不同 684\n\n- next item\n"); err != nil || !bytes.Equal(normalized, want) {
		t.Fatalf("combined rule did not adapt to different content: %q, %v", normalized, err)
	}
	bundle := codec.Bundle()
	rule := bundle.Learned[0]
	if rule.Opcode != markdown.ComposeFormatOperators || len(rule.FormatSteps) != 2 {
		t.Fatalf("expected canonical pair, got %+v", rule)
	}
	bundle.ID = ""
	bundle.Learned[0].FormatSteps[0].Source = "927"
	if _, err := markdown.NewCodec(bundle); err == nil {
		t.Fatal("business literal and altered composition artifact were accepted")
	}
	if _, err := codec.Normalize(next); err != nil || codec.Bundle().Learned[0].FormatSteps[0] != learned[0].FormatSteps[0] {
		t.Fatal("returned bundle mutated running codec", err)
	}
	for _, input := range []string{
		"different <mark>only one operator present</mark>\n",
		"• only a bullet\n",
		"[<mark>link text</mark>](https://example.invalid/mark)\n\n• item\n",
		"![<mark>image alt</mark>](opaque.png)\n\n• item\n",
		"---\nnote: '<mark>sealed</mark>'\n---\n\n• item\n",
		"~~~text\n<mark>code block</mark>\n• protected line\n~~~\n",
		"inline code `<mark>literal</mark>`\n\n• item\n",
		"| A | B |\n|---|---|\n| <mark>protected</mark> | 927 |\n\n• item\n",
	} {
		got, err := codec.Normalize([]byte(input))
		if err != nil || string(got) != input {
			t.Errorf("partial or protected input must remain unchanged: %q => %q, %v", input, got, err)
		}
	}
	for _, change := range [][2]string{{"1729", "1730"}, {"/a)", "/b)"}, {"927", "928"}, {"opaque-resource.png", "other-resource.png"}} {
		damaged := bytes.Replace(after, []byte(change[0]), []byte(change[1]), 1)
		if rules, err := InferFormatRules(markdown.StartupRuleBundle(), before, damaged, "mount", "entry"); err == nil || len(rules) != 0 {
			t.Errorf("must refuse content or resource change %q: %v, %v", change, rules, err)
		}
	}
}

func TestInferCompoundFormatRuleKeepsUnchangedEditableFormatting(t *testing.T) {
	base := markdown.StartupRuleBundle()
	before := []byte("keep <u>unchanged</u> and adjust <mark>this</mark>\n\n• item\n")
	after := []byte("keep <u>unchanged</u> and adjust this\n\n- item\n")
	original, err := markdown.NewCodec(base)
	if err != nil {
		t.Fatal(err)
	}
	if proof, err := original.CheckTransform(before, after); err != nil || !proof.Valid {
		t.Fatalf("fixture changed protected structure: %+v %v", proof, err)
	}
	rules, err := InferFormatRules(base, before, after, "mount", "entry")
	if err != nil || len(rules) != 1 || rules[0].Opcode != markdown.ComposeFormatOperators || len(rules[0].FormatSteps) != 2 {
		t.Fatalf("expected only the two changed operators, got %+v %v", rules, err)
	}
	for _, atom := range rules[0].FormatSteps {
		if atom.Source == "<u>" {
			t.Fatal("unchanged user formatting was learned as removable")
		}
	}
}
