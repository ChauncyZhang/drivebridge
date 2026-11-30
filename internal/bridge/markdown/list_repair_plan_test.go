package markdown

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/rclone/rclone/internal/bridge/model"
)

func TestNativeListShapeRepairSimulatesAndVerifiesExactReadback(t *testing.T) {
	codec, err := NewCodec(StartupRuleBundle())
	if err != nil {
		t.Fatal(err)
	}
	before := mustDecode(t, `<title id="doc">Title</title><p id="a">alpha one</p><p id="b">beta two</p>`)
	desired := []byte("alpha repaired\n\n- beta two\n")
	result, err := codec.Simulate(desired, before, before)
	if err != nil || !result.Converged || result.Steps != 2 {
		t.Fatalf("paragraph edit and list repair must complete through verified simulation: %+v %v", result, err)
	}
	afterText := mustDecode(t, `<title id="doc">Title</title><p id="a2">alpha repaired</p><p id="b">beta two</p>`)
	plan, err := codec.PlanMerged(desired, afterText, afterText)
	if err != nil || plan.ConflictReason != "" || len(plan.Operations) != 1 {
		t.Fatalf("list repair needs a proven single operation: %+v %v", plan, err)
	}
	op, err := codec.ProjectHash(plan.Operations[0], afterText)
	if err != nil {
		t.Fatal(err)
	}
	var body model.OperationPayload
	if err := json.Unmarshal(op.Payload, &body); err != nil || op.Kind != model.OperationBlockReplace || op.BlockID != "b" || body.ExplicitResolution || body.ContextHash == "" || body.XML != "<ul><li>beta two</li></ul>" {
		t.Fatalf("unexpected list operation carries insufficient proof: %+v %+v %v", op, body, err)
	}
	after := mustDecode(t, `<title id="doc">Title</title><p id="a2">alpha repaired</p><ul><li id="b2">beta two</li></ul>`)
	if err := codec.Verify(afterText, after, op); err != nil || !codec.Matches(desired, after) {
		t.Fatalf("correct list result failed readback: %v", err)
	}
	for _, damaged := range []string{
		`<title id="doc">Title</title><p id="a2">different</p><ul><li id="b2">beta two</li></ul>`,
		`<title id="doc">Title</title><p id="a2">alpha repaired</p><ul><li id="b2">beta THREE</li></ul>`,
		`<title id="doc">Title</title><p id="a2">alpha repaired</p><ol><li id="b2" seq="1">beta two</li></ol>`,
	} {
		if err := codec.Verify(afterText, mustDecode(t, damaged), op); err == nil {
			t.Errorf("faulty readback accepted: %s", damaged)
		}
	}
	if !bytes.Equal(before.XML, []byte(`<title id="doc">Title</title><p id="a">alpha one</p><p id="b">beta two</p>`)) {
		t.Fatal("simulation changed the remote checkpoint")
	}
}

func TestNativeListShapeRepairRejectsUnprovenTargets(t *testing.T) {
	codec, err := NewCodec(StartupRuleBundle())
	if err != nil {
		t.Fatal(err)
	}
	scenarios := []struct{ name, body, desired string }{
		{"changed payload", `<p id="a">old heading</p><p id="b">copy 1729</p>`, "new heading\n\n- copy 1730\n"},
		{"duplicate identity", `<p id="a">dup</p><p id="b">dup</p>`, "dup\n\n- dup\n"},
		{"adjacent existing list", `<p id="h">old heading</p><ul><li id="a">other</li></ul><p id="b">copy</p>`, "new heading\n\n- changed item\n- copy\n"},
		{"protected link", `<p id="a">old heading</p><p id="b"><a href="https://example.invalid/a">linked</a></p>`, "new heading\n\n- [linked](https://example.invalid/b)\n"},
	}
	for _, scenario := range scenarios {
		t.Run(scenario.name, func(t *testing.T) {
			before := mustDecode(t, scenario.body)
			plan, err := codec.PlanMerged([]byte(scenario.desired), before, before)
			if err == nil && (plan.ConflictReason == "" || len(plan.Operations) != 0) {
				t.Fatalf("unsafe list repair: %+v", plan)
			}
		})
	}
}
