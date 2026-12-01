package ai

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
)

// These generated inputs test bookkeeping only. Release coverage is scored
// separately against the independently labeled fixtures in the release corpus.
func TestAutonomyManifestContractRejectsUnfrozenOrIncompleteCases(t *testing.T) {
	mutations := []struct {
		name   string
		change func(*AutonomyManifest, fstest.MapFS)
	}{
		{"no changes", nil},
		{"missing case", func(m *AutonomyManifest, _ fstest.MapFS) { m.Cases = m.Cases[:159] }},
		{"unfrozen eligibility", func(m *AutonomyManifest, _ fstest.MapFS) { m.Cases[0].AutoEligible = nil }},
		{"waiting is not completion", func(m *AutonomyManifest, _ fstest.MapFS) { m.Cases[0].Disposition = "wait" }},
		{"duplicate case", func(m *AutonomyManifest, _ fstest.MapFS) { m.Cases[0].CaseID = m.Cases[1].CaseID }},
		{"fixture tampering", func(m *AutonomyManifest, data fstest.MapFS) { data[m.Cases[0].Fixture].Data = []byte("changed") }},
		{"reapproved fixture with a different identity", func(m *AutonomyManifest, data fstest.MapFS) {
			fixture := &m.Cases[0]
			raw := []byte(`{"case_id":"unrelated-case","contract_sample":1}`)
			data[fixture.Fixture].Data = raw
			fixture.FixtureHash = digestAutonomyFixture(raw)
		}},
		{"reapproved fixture without an identity", func(m *AutonomyManifest, data fstest.MapFS) {
			fixture := &m.Cases[0]
			raw := []byte(`{"contract_sample":1}`)
			data[fixture.Fixture].Data = raw
			fixture.FixtureHash = digestAutonomyFixture(raw)
		}},
		{"unlisted fixture", func(_ *AutonomyManifest, data fstest.MapFS) {
			data["fixtures/unlisted.json"] = &fstest.MapFile{Data: []byte(`{"case_id":"unlisted"}`)}
		}},
		{"arbitrary path", func(m *AutonomyManifest, data fstest.MapFS) {
			data["manifest.json"] = data[m.Cases[0].Fixture]
			m.Cases[0].Fixture = "manifest.json"
		}},
		{"missing layer", func(m *AutonomyManifest, _ fstest.MapFS) { m.Cases[0].Layers = nil }},
		{"no native runtime anywhere", func(m *AutonomyManifest, _ fstest.MapFS) {
			for i := range m.Cases {
				m.Cases[i].Layers = slices.DeleteFunc(m.Cases[i].Layers, func(layer string) bool { return layer == "native" })
			}
		}},
		{"unknown oracle", func(m *AutonomyManifest, _ fstest.MapFS) { m.Cases[0].Disposition = "model_says_success" }},
		{"insufficient guard cases", func(m *AutonomyManifest, _ fstest.MapFS) {
			for i := range m.Cases {
				m.Cases[i].Disposition = "completed"
			}
		}},
		{"missing scenario check", func(m *AutonomyManifest, _ fstest.MapFS) { m.Cases[1].ScenarioChecks = nil }},
		{"missing executable assertion", func(m *AutonomyManifest, _ fstest.MapFS) { m.Cases[0].ScenarioChecks[0].TestPath = "" }},
		{"invalid assertion path", func(m *AutonomyManifest, _ fstest.MapFS) {
			m.Cases[0].ScenarioChecks[0].TestPath = "integration.TestScenario/../outside"
		}},
		{"missing scenario polarity", func(m *AutonomyManifest, _ fstest.MapFS) {
			for i := range m.Cases {
				if m.Cases[i].ScenarioIDs[0] == "S44" {
					m.Cases[i].ScenarioChecks[0].Polarity = "positive"
				}
			}
		}},
		{"missing representative", func(m *AutonomyManifest, _ fstest.MapFS) { m.Cases[0].Repetitions = 1 }},
	}
	for _, tc := range mutations {
		t.Run(tc.name, func(t *testing.T) {
			m, data := makeManifestContractFixture(t)
			if tc.change != nil {
				tc.change(&m, data)
			}
			raw, err := json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			frozen := digestAutonomyFixture(raw)
			got, err := LoadAutonomyManifest(bytes.NewReader(raw), data, frozen)
			if tc.change != nil {
				if err == nil {
					t.Fatalf("invalid contract accepted: %s", tc.name)
				}
				return
			}
			if err != nil || len(got.Cases) != 160 {
				t.Fatalf("valid contract rejected: %v", err)
			}
			if _, err = LoadAutonomyManifest(bytes.NewReader(raw), data, strings.Repeat("0", 64)); err == nil {
				t.Fatal("different approved manifest hash was accepted")
			}
			duplicate := bytes.Replace(raw, []byte(`"schema_version":1`), []byte(`"schema_version":1,"schema_version":1`), 1)
			if _, err = LoadAutonomyManifest(bytes.NewReader(duplicate), data, digestAutonomyFixture(duplicate)); err == nil {
				t.Fatal("ambiguous manifest key accepted")
			}
		})
	}
}

func digestAutonomyFixture(raw []byte) string {
	result := sha256.Sum256(raw)
	return hex.EncodeToString(result[:])
}

func makeManifestContractFixture(t *testing.T) (AutonomyManifest, fstest.MapFS) {
	t.Helper()
	m := AutonomyManifest{SchemaVersion: 1}
	data := fstest.MapFS{}
	buckets := []struct {
		name  string
		count int
	}{
		{"merge", 30}, {"format", 25}, {"recovery", 20}, {"rules", 20}, {"concurrency_restart", 15}, {"injection_invalid", 10}, {"discovery_wake", 20}, {"maintenance_observability", 20},
	}
	for _, b := range buckets {
		for local := 0; local < b.count; local++ {
			n := len(m.Cases)
			id := fmt.Sprintf("contract-%03d", n+1)
			path := "fixtures/" + id + ".json"
			raw := []byte(fmt.Sprintf(`{"case_id":%q,"contract_sample":%d}`, id, n+1))
			data[path] = &fstest.MapFile{Data: raw, Mode: fs.FileMode(0600)}
			scenario := fmt.Sprintf("S%02d", n%44+1)
			c := AutonomyCase{CaseID: id, Bucket: b.name, Fixture: path, FixtureHash: digestAutonomyFixture(raw),
				ScenarioIDs: []string{scenario}, ScenarioChecks: []AutonomyScenarioCheck{{ScenarioID: scenario, Polarity: "positive", TestPath: "integration.TestScenario/case", Assertion: "harness-assertion"}},
				Disposition: "completed", AutoEligible: new(bool), Layers: []string{"deterministic"}, Repetitions: 1,
				SemanticInvariants: []string{"expected state"}, ResourceLedger: []AutonomyResource{}}
			*c.AutoEligible = true
			if n >= 44 && n < 88 {
				c.Disposition = "stopped"
				*c.AutoEligible = false
				c.ScenarioChecks[0].Polarity = "guard"
			}
			if local == 0 {
				c.Repetitions = 3
				c.Layers = append(c.Layers, "ipc", "model", "native")
			}
			m.Cases = append(m.Cases, c)
		}
	}
	return m, data
}
