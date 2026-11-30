package ai

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"testing/fstest"
)

func TestAutonomyEvidenceContractFailsClosed(t *testing.T) {
	cases, fixtures := makeManifestContractFixture(t)
	cases.Cases[0].Proof = "f3"
	for i := range cases.Cases {
		if cases.Cases[i].Bucket == "rules" && *cases.Cases[i].AutoEligible {
			cases.Cases[i].Reuse = "zero_model"
		}
	}
	raw, err := json.Marshal(cases)
	if err != nil {
		t.Fatal(err)
	}
	digest := digestAutonomyFixture(raw)
	manifest, err := LoadAutonomyManifest(bytes.NewReader(raw), fixtures, digest)
	if err != nil {
		t.Fatal(err)
	}
	source := strings.Repeat("b", 40)
	runs := RequiredAutonomyRuns(manifest)
	if len(runs) <= 160 {
		t.Fatal("representatives or native platform executions were omitted")
	}
	var nativeWindows, nativeMac, stopped, secondUse, auto, special int
	auto = -1
	for i, run := range runs {
		if run.Slot.CaseID == cases.Cases[0].CaseID && run.Slot.Repetition == 3 {
			if run.Slot.Platform == "windows" {
				nativeWindows = i
			}
			if run.Slot.Platform == "darwin" {
				nativeMac = i
			}
		}
		if run.Disposition == "stopped" {
			stopped = i
		}
		if run.Reuse == "zero_model" {
			secondUse = i
		}
		if run.AutoEligible && run.Slot.Layer == "model" {
			auto = i
		}
		if run.Slot.CaseID == cases.Cases[0].CaseID && run.Slot.Layer == "deterministic" {
			special = i
		}
	}
	if nativeWindows == 0 || nativeMac == 0 || stopped == 0 || secondUse == 0 || auto < 0 {
		t.Fatal("guard fixtures could not bind all required slots")
	}

	for _, check := range []struct {
		name       string
		change     func([]AutonomyRunEvidence) []AutonomyRunEvidence
		expectGate bool
	}{
		{"all verified", nil, true},
		{"cross compile is not a native observation", func(e []AutonomyRunEvidence) []AutonomyRunEvidence {
			e[nativeWindows].RuntimeSHA256 = ""
			return e
		}, false},
		{"failed label cannot replace an unexecuted model case", func(e []AutonomyRunEvidence) []AutonomyRunEvidence {
			e[auto].Phase = "failed"
			*e[auto].ModelCalls = 0
			e[auto].ModelCallSHA256 = ""
			return e
		}, false},
		{"model probe without authoritative call evidence", func(e []AutonomyRunEvidence) []AutonomyRunEvidence {
			e[auto].ModelCallSHA256 = ""
			return e
		}, false},
		{"missing Windows despite native Mac", func(e []AutonomyRunEvidence) []AutonomyRunEvidence {
			return append(e[:nativeWindows], e[nativeWindows+1:]...)
		}, false},
		{"duplicate replay", func(e []AutonomyRunEvidence) []AutonomyRunEvidence { return append(e, e[nativeMac]) }, false},
		{"same observation reused across repetitions", func(e []AutonomyRunEvidence) []AutonomyRunEvidence {
			e[nativeWindows].ExecutionID = e[nativeMac].ExecutionID
			return e
		}, false},
		{"candidate-only stopped before application", func(e []AutonomyRunEvidence) []AutonomyRunEvidence { e[special].Phase = "candidate"; return e }, false},
		{"receipt without independent readback", func(e []AutonomyRunEvidence) []AutonomyRunEvidence { e[special].F3SHA256 = ""; return e }, false},
		{"guard issued new mutation", func(e []AutonomyRunEvidence) []AutonomyRunEvidence { *e[stopped].NewMutations = 1; return e }, false},
		{"model output has no independent oracle assertion", func(e []AutonomyRunEvidence) []AutonomyRunEvidence { e[auto].AssertedSHA256 = ""; return e }, false},
		{"result from different source", func(e []AutonomyRunEvidence) []AutonomyRunEvidence {
			e[nativeMac].SourceCommit = strings.Repeat("a", 40)
			return e
		}, false},
		{"rule reuse invoked model", func(e []AutonomyRunEvidence) []AutonomyRunEvidence { *e[secondUse].SecondUseModelCalls = 1; return e }, false},
	} {
		t.Run(check.name, func(t *testing.T) {
			records := make([]AutonomyRunEvidence, 0, len(runs))
			for i, n := range runs {
				h := digestAutonomyFixture([]byte(fmt.Sprint(i, ":opaque-evidence")))
				r := AutonomyRunEvidence{Slot: n.Slot, ManifestHash: digest, SourceCommit: source, FixtureSHA256: n.FixtureSHA256,
					ExecutionID: fmt.Sprintf("evidence-execution-%d", i+1), Phase: "verified", Disposition: n.Disposition,
					BeforeSHA256: h, AfterSHA256: h, AssertedSHA256: h, ResultSHA256: h, SourceEvidenceSHA256: h,
					PromptSHA256: h, SchemaSHA256: h, PolicySHA256: h, BundleSHA256: h, UsageKnown: new(bool), NewMutations: new(int), ModelCalls: new(int),
				}
				if n.Slot.Layer == "native" {
					r.RuntimeSHA256 = h
				}
				if n.Slot.Layer == "model" {
					*r.ModelCalls = 1
					r.ModelCallSHA256 = h
				}
				if n.Proof == "f3" {
					r.ReceiptSHA256 = h
					r.F3SHA256 = h
				}
				if n.Reuse == "zero_model" {
					r.SecondUseModelCalls = new(int)
					r.UnexpectedRuleMatch = new(bool)
					r.SecondUseInputSHA256 = digestAutonomyFixture([]byte(fmt.Sprint(i, ":second")))
				}
				records = append(records, r)
			}
			if check.change != nil {
				records = check.change(records)
			}
			actual, err := AuditAutonomyRuns(manifest, source, records)
			if check.expectGate && (err != nil || !actual.Passed) {
				t.Fatalf("verified matrix failed: %+v %v", actual, err)
			}
			if !check.expectGate && err == nil && actual.Passed {
				t.Fatalf("incomplete or unproven run admitted: %+v", actual)
			}
			if err == nil && (actual.RequiredRuns != len(runs) || actual.AutoEligibleCases != 116 || actual.SecondUseCases <= 0) {
				t.Fatalf("failed or missing attempts changed a frozen denominator: %+v", actual)
			}
		})
	}
	// Publishing a changed manifest with its old digest cannot lower a denominator.
	manifest.Cases[0].AutoEligible = new(bool)
	if _, err = AuditAutonomyRuns(manifest, source, nil); err == nil {
		t.Fatal("post-approval mutation of eligibility was accepted")
	}
}

func TestAutonomyManifestRejectsUnverifiableReuse(t *testing.T) {
	manifest, fixtures := makeManifestContractFixture(t)
	manifest.Cases[0].Reuse = "zero_model"
	raw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := LoadAutonomyManifest(bytes.NewReader(raw), fstest.MapFS(fixtures), digestAutonomyFixture(raw)); err == nil {
		t.Fatal("non-rule case inflated rule reuse denominator")
	}
}
