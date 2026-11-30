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
