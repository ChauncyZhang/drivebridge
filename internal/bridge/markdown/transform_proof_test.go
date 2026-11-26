package markdown

import (
	"bytes"
	"testing"

	"github.com/rclone/rclone/internal/bridge/model"
)

func TestAIFormatFirstRepairWithoutLearnedRule(t *testing.T) {
	c, err := NewCodec(StartupRuleBundle())
	if err != nil {
		t.Fatal(err)
	}
	if _, err = c.Encode([]byte("hello <mark>world</mark>")); err == nil {
		t.Fatal("fixture no longer needs format repair")
	}
	proof, err := c.CheckTransform([]byte("hello <mark>world</mark>"), []byte("hello world"))
	if err != nil || !proof.Valid {
		t.Fatalf("valid loss-aware format repair rejected: %+v %v", proof, err)
	}
	if _, err = c.CheckTransform([]byte("hello <mark>world</mark>"), []byte("hello")); err == nil {
		t.Fatal("body loss accepted")
	}
	if _, err = c.CheckTransform([]byte("| A | B |\n| - | - |\n| one | two |"), []byte("| A | B |\n| - | - |\n| two | one |")); err == nil {
		t.Fatal("table relationship changed")
	}
}

func TestAIFormatProofKeepsOpaqueResourcesByteExact(t *testing.T) {
	c, err := NewCodec(StartupRuleBundle())
	if err != nil {
		t.Fatal(err)
	}
	before := []byte("hello <mark>world</mark>\n\n![asset](opaque-resource.png)\n")
	after := []byte("hello world\n\n![asset](opaque-resource.png)\n")
	if proof, err := c.CheckTransform(before, after); err != nil || !proof.Valid {
		t.Fatal("unchanged opaque resource blocked a known minimal repair", proof, err)
	}
	if _, err = c.CheckTransform(before, []byte("hello world\n\n![asset](different-resource.png)\n")); err == nil {
		t.Fatal("opaque resource target changed")
	}
}

func TestTransformLearnedRulesPreserveCodeAndLinks(t *testing.T) {
	b := StartupRuleBundle()
	b.Learned = []model.AILearnedRule{{ID: "mark", Version: 1, Kind: "format", NodeKind: "html_inline", Context: "paragraph", Source: "<mark>", Opcode: "unwrap_supported_inline_preserve_text"}}
	c, err := NewCodec(b)
	if err != nil {
		t.Fatal(err)
	}
	got, err := c.Encode([]byte("hello <mark>world</mark> and `<mark>`"))
	if err != nil || !bytes.Contains(got, []byte("hello world")) || !bytes.Contains(got, []byte("<code>&lt;mark&gt;</code>")) {
		t.Fatalf("learned transform: %s %v", got, err)
	}
	if _, err = c.CheckTransform([]byte("[x](https://one.example)"), []byte("[x](https://two.example)")); err == nil {
		t.Fatal("link target changed")
	}
}

func TestAISimulationIDsNeverBecomeCloudIDs(t *testing.T) {
	c, err := NewCodec(StartupRuleBundle())
	if err != nil {
		t.Fatal(err)
	}
	before, err := c.Decode([]byte(`<p id="a">one</p>`), "1", Options{ProjectionVersion: 2})
	if err != nil {
		t.Fatal(err)
	}
	result, err := c.Simulate([]byte("one\n\ntwo\n\nthree\n"), before, before)
	if err != nil || !result.Converged || result.Steps < 2 {
		t.Fatalf("simulation failed: %+v %v", result, err)
	}
	if string(before.XML) != `<p id="a">one</p>` {
		t.Fatal("simulation mutated captured source")
	}
}

func TestTransformBundleCannotBeMutatedThroughExport(t *testing.T) {
	b := StartupRuleBundle()
	b.Learned = []model.AILearnedRule{{ID: "mark", Version: 1, Kind: "format", NodeKind: "html_inline", Context: "paragraph", Source: "<mark>", Opcode: "unwrap_supported_inline_preserve_text"}}
	c, err := NewCodec(b)
	if err != nil {
		t.Fatal(err)
	}
	exported := c.Bundle()
	exported.Learned[0].Source = "<span>"
	got, err := c.Encode([]byte("<mark>kept</mark>"))
	if err != nil || string(got) != "<p>kept</p>" {
		t.Fatalf("caller changed immutable rules: %s %v", got, err)
	}
}

func TestCodecAutoDetectsYAMLButPreservesExplicitHistoricalProjection(t *testing.T) {
	c, err := NewCodec(StartupRuleBundle())
	if err != nil {
		t.Fatal(err)
	}
	body := []byte("---\ntitle: Example\n---\n\nbody\n")
	xml, err := c.Encode(body)
	if err != nil {
		t.Fatal(err)
	}
	view, err := c.Decode(xml, "1", Options{})
	if err != nil || view.ProjectionVersion != 3 || !c.Matches(body, view) {
		t.Fatal("first decode lost front matter", view.ProjectionVersion, err, string(view.Markdown))
	}
	old, err := c.Decode(xml, "1", Options{ProjectionVersion: 2})
	if err != nil || old.ProjectionVersion != 2 {
		t.Fatal("explicit old projection changed", old.ProjectionVersion, err)
	}
}
