package markdown

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
)

func scopedCodec(t *testing.T, target string) *Codec {
	t.Helper()
	doc, err := json.Marshal(conversionRuleDocument{Version: 1, Rules: []ConversionRule{{ID: "scoped-word", Source: "<wbr>", Target: target, Context: "paragraph", Match: "exact"}}})
	if err != nil {
		t.Fatal(err)
	}
	c, err := NewCodec(RuleBundle{CodecVersion: 1, ProjectionVersion: 2, Rules: doc})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// A codec that consults process-global rules would mix these two meanings.
func TestCodecRulesAreIsolated(t *testing.T) {
	a, b := scopedCodec(t, " / "), scopedCodec(t, " and ")
	for i := 0; i < 3; i++ {
		for _, tt := range []struct {
			c    *Codec
			want string
		}{{a, "<p>one / two</p>"}, {b, "<p>one and two</p>"}} {
			got, err := tt.c.Encode([]byte("one<wbr>two"))
			if err != nil || string(got) != tt.want {
				t.Fatalf("got %q, %v; want %q", got, err, tt.want)
			}
			if !tt.c.Equivalent([]byte("one<wbr>two"), []byte(tt.want[3:len(tt.want)-4])) {
				t.Fatal("codec equivalence used other rules")
			}
		}
	}
	if a.Ref().ID == b.Ref().ID {
		t.Fatal("different semantics have same bundle identity")
	}
}

func TestCodecConcurrentDecodeVerify(t *testing.T) {
	codecs := []*Codec{scopedCodec(t, " / "), scopedCodec(t, " and ")}
	var wg sync.WaitGroup
	errs := make(chan error, 20)
	for n := 0; n < 20; n++ {
		wg.Add(1)
		go func(c *Codec) {
			defer wg.Done()
			before, err := c.Decode([]byte(`<p id="old">old</p>`), "1", Options{ProjectionVersion: 2})
			if err != nil {
				errs <- err
				return
			}
			base := bytes.Clone(before.Markdown)
			m, err := c.PlanMerged([]byte("one<wbr>two"), before, before)
			if err != nil || m.ConflictReason != "" || len(m.Operations) != 1 {
				errs <- fmt.Errorf("plan: %+v %v", m, err)
				return
			}
			var payload struct {
				XML string `json:"xml"`
			}
			if err = json.Unmarshal(m.Operations[0].Payload, &payload); err != nil {
				errs <- err
				return
			}
			after, err := c.Decode([]byte(payload.XML), "2", Options{ProjectionVersion: 2})
			if err != nil {
				errs <- err
				return
			}
			// The server assigns a real identity; simulated XML cannot supply it.
			_ = after
			if !bytes.Equal(before.Markdown, base) {
				errs <- fmt.Errorf("checkpoint mutated")
			}
			encoded, err := c.Encode([]byte("one<wbr>two"))
			if err != nil {
				errs <- err
				return
			}
			xml := bytes.Replace(encoded, []byte("<p>"), []byte(`<p id="new">`), 1)
			after, err = c.Decode(xml, "2", Options{ProjectionVersion: 2})
			if err != nil {
				errs <- err
				return
			}
			if err = c.Verify(before, after, m.Operations[0]); err != nil {
				errs <- err
				return
			}
			if !c.Matches([]byte("one<wbr>two"), after) {
				errs <- fmt.Errorf("intent mismatch")
			}
		}(codecs[n%2])
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}
