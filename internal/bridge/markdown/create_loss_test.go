package markdown

import (
	"bytes"
	"strings"
	"testing"
)

func TestProveCreateListLossOnlyFromUnchangedCreation(t *testing.T) {
	const input = "# Guide\n\n" +
		"1. First\n\n   ```text\n   run 42\n   ```\n\n   Keep [link](https://example.org/read).\n1. Next\n\n" +
		"## Second\n\n" +
		"7. Repeat\n\n   ```text\n   run 77\n   ```\n\n   Keep **this** paragraph.\n7. Later\n"
	const cloud = `<title id="title">Fixture</title><h1 id="guide">Guide</h1><ol><li id="first" seq="1">First<pre lang="text" wrap="true"><code>run 42<br/></code></pre></li><li id="next" seq="2">Next</li></ol><h2 id="second">Second</h2><ol><li id="repeat" seq="7"><p>Repeat</p><pre lang="text"><code>run 77<br/></code></pre></li><li id="later" seq="8">Later</li></ol>`
	codec := defaultCodec()
	created, err := codec.Decode([]byte(cloud), "17", Options{})
	if err != nil {
		t.Fatal(err)
	}
	current, err := codec.Decode([]byte(cloud), "17", Options{})
	if err != nil {
		t.Fatal(err)
	}
	proof, err := codec.ProveCreateListLoss([]byte(input), created, current)
	if err != nil || len(proof.Insertions) != 2 || bytes.Equal(proof.Desired, []byte(input)) {
		t.Fatal("exact original creation loss was not proved", len(proof.Insertions), err)
	}
	for i, want := range []struct{ after, next, body string }{
		{"first", "next", `<p>Keep <a href="https://example.org/read">link</a>.</p>`},
		{"repeat", "later", `<p>Keep <b>this</b> paragraph.</p>`},
	} {
		x := proof.Insertions[i]
		if x.AfterID != want.after || x.NextID != want.next || x.ParagraphXML != want.body {
			t.Fatal("proof lost anchor, paragraphs or formatting", i, x)
		}
	}
	for _, bad := range []struct {
		name, historical, latest, revision string
	}{
		{"new revision", cloud, cloud, "18"},
		{"same revision edited", cloud, strings.Replace(cloud, "Next</li>", "Different</li>", 1), "17"},
		{"unrelated creation loss", strings.Replace(cloud, "Guide</h1>", "Missing</h1>", 1), strings.Replace(cloud, "Guide</h1>", "Missing</h1>", 1), "17"},
		{"source code changed", strings.Replace(cloud, "run 42", "run 43", 1), strings.Replace(cloud, "run 42", "run 43", 1), "17"},
		{"list number changed", strings.Replace(cloud, `seq="2"`, `seq="3"`, 1), strings.Replace(cloud, `seq="2"`, `seq="3"`, 1), "17"},
		{"missing anchor identity", strings.Replace(cloud, ` id="first"`, "", 1), strings.Replace(cloud, ` id="first"`, "", 1), "17"},
	} {
		t.Run(bad.name, func(t *testing.T) {
			original, err := codec.Decode([]byte(bad.historical), "17", Options{})
			if err != nil {
				t.Fatal(err)
			}
			newer, err := codec.Decode([]byte(bad.latest), bad.revision, Options{})
			if err != nil {
				t.Fatal(err)
			}
			if proof, err := codec.ProveCreateListLoss([]byte(input), original, newer); err == nil || len(proof.Insertions) != 0 {
				t.Fatal("an unproved import loss produced repair instructions", err)
			}
		})
	}
}

func TestCreateListLossInsertionVerifiesOnlyItsOriginalEffect(t *testing.T) {
	const original = `<title id="title">Fixture</title><ol><li id="before" seq="4">Heading<pre id="code" lang="text"><code>run<br/></code></pre></li><li id="next" seq="5">Next</li></ol><p id="tail">Keep unchanged</p>`
	const inserted = `<title id="title">Fixture</title><ol><li id="before" seq="4">Heading<pre id="code" lang="text"><code>run<br/></code></pre></li></ol><p id="added1">Missing <a href="https://example.invalid/code">link</a>.</p><p id="added2"><b>Another</b> line.</p><ol><li id="next" seq="5">Next</li></ol><p id="tail">Keep unchanged</p>`
	const payload = `<p>Missing <a href="https://example.invalid/code">link</a>.</p><p><b>Another</b> line.</p>`
	codec := defaultCodec()
	before, err := codec.Decode([]byte(original), "17", Options{})
	if err != nil {
		t.Fatal(err)
	}
	request := CreateLossInsertion{AfterID: "before", NextID: "next", ParagraphXML: payload}
	op, err := codec.PlanCreateLossInsertion(before, request)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = codec.ProjectHash(op, before); err != nil {
		t.Fatal("ordinary validation rejected the creation-loss proof", err)
	}
	simulated, added, err := simulateOperation(before, op, 0)
	if err != nil || added != 2 {
		t.Fatal("simulation did not place exactly two paragraphs", added, err)
	}
	after, err := codec.Decode(simulated, "18", Options{})
	if err != nil || codec.Verify(before, after, op) != nil {
		t.Fatal("simulated insert did not satisfy readback proof", err)
	}
	for _, tc := range []struct {
		name, xml, revision string
		ok                  bool
	}{
		{"independent inserted blocks", inserted, "18", true},
		{"lost acknowledgement with exact effect", inserted, "20", true},
		{"same revision", inserted, "17", false},
		{"unchanged after uncertain request", original, "18", false},
		{"other edits", strings.Replace(inserted, "Keep unchanged", "Changed", 1), "18", false},
		{"original list item renumbered", strings.Replace(inserted, `seq="5"`, `seq="1"`, 1), "18", false},
		{"missing adjacent paragraph", strings.Replace(inserted, `<p id="added2"><b>Another</b> line.</p>`, "", 1), "18", false},
		{"changed link", strings.Replace(inserted, "example.invalid/code", "example.invalid/changed", 1), "18", false},
		{"duplicate effect", strings.Replace(inserted, "<ol><li id=\"next\"", `<p id="more">Unexpected.</p><ol><li id="next"`, 1), "18", false},
		{"next item changed ID", strings.Replace(inserted, `id="next"`, `id="replacement"`, 1), "18", false},
		{"duplicate block identity", strings.Replace(inserted, `id="added2"`, `id="next"`, 1), "18", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next, decodeErr := codec.Decode([]byte(tc.xml), tc.revision, Options{})
			if decodeErr != nil && !tc.ok {
				return
			}
			err := codec.Verify(before, next, op)
			if (err == nil) != tc.ok {
				t.Fatal("unexpected independent verification outcome", err)
			}
		})
	}
	wrong := request
	wrong.NextID = "tail"
	if _, err = codec.PlanCreateLossInsertion(before, wrong); err == nil {
		t.Fatal("accepted stale adjacency")
	}
	wrong = request
	wrong.ParagraphXML = `<ol><li seq="5">Other</li></ol>`
	if _, err = codec.PlanCreateLossInsertion(before, wrong); err == nil {
		t.Fatal("accepted a non-paragraph mutation")
	}
	wrong.ParagraphXML = `<p>Keep <a id="before" href="https://example.invalid/code">link</a>.</p>`
	if _, err = codec.PlanCreateLossInsertion(before, wrong); err == nil {
		t.Fatal("accepted an identity in the derived paragraph payload")
	}
	before.Revision = "18"
	if _, err = codec.ProjectHash(op, before); err == nil {
		t.Fatal("previously prepared insertion was admitted against a new revision")
	}
}

func TestCreateListLossInsertionAtEndOfListPreservesNextSection(t *testing.T) {
	const original = `<ol><li id="first" seq="9">Run<pre lang="bash"><code>echo<br/></code></pre></li></ol><h2 id="heading">Next section</h2>`
	const final = `<ol><li id="first" seq="9">Run<pre lang="bash"><code>echo<br/></code></pre></li></ol><p id="inserted">After code</p><h2 id="heading">Next section</h2>`
	codec := defaultCodec()
	before, err := codec.Decode([]byte(original), "1", Options{})
	if err != nil {
		t.Fatal(err)
	}
	after, err := codec.Decode([]byte(final), "2", Options{})
	if err != nil {
		t.Fatal(err)
	}
	op, err := codec.PlanCreateLossInsertion(before, CreateLossInsertion{AfterID: "first", NextID: "heading", ParagraphXML: "<p>After code</p>"})
	if err != nil || codec.Verify(before, after, op) != nil {
		t.Fatal("valid end-of-list insertion not independently verified", err)
	}
}
