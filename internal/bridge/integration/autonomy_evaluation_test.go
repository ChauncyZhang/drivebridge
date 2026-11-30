package integration

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// TestAutonomyDeterministicEvaluation runs the controlled product paths with
// local providers and fixed output assertions. Real service and native proof
// are collected separately.
func TestAutonomyDeterministicEvaluation(t *testing.T) {
	groups := []struct {
		name string
		run  func(*testing.T)
	}{
		{"merge", runAutonomyMergeCases},
		{"format", runAutonomyFormatCases},
		{"recovery", runAutonomyUpstreamRecoveryCases},
		{"rules", runAutonomyLearnedRuleCases},
		{"concurrency-restart", runAutonomyConcurrencyCases},
		{"injection-invalid", runAutonomyInvalidModelCases},
		{"discovery-wake", runAutonomyDiscoveryWakeCases},
		{"maintenance-observability", runAutonomyMaintenanceObservabilityCases},
		{"scenario-paired-controls", runAutonomyScenarioPairedControls},
	}
	completed := 0
	for _, group := range groups {
		t.Run(group.name, func(t *testing.T) {
			group.run(t)
			if !t.Failed() && !t.Skipped() {
				completed++
			}
		})
	}
	if completed != len(groups) {
		t.Errorf("autonomy evaluation requires %d successful groups, got %d", len(groups), completed)
	}
}

func runFrozenAutonomyFixtures[T any](t *testing.T, bucket string, count int, run func(*testing.T, string, T)) {
	t.Helper()
	const dir = "testdata/ai-autonomy"
	raw, err := os.ReadFile(filepath.Join(dir, bucket+"-sha256.json"))
	if err != nil {
		t.Fatal(err)
	}
	var files map[string]string
	if err := json.Unmarshal(raw, &files); err != nil || len(files) != count {
		t.Fatalf("%s requires %d frozen fixtures: %v (%d)", bucket, count, err, len(files))
	}
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	completed := 0
	for _, name := range names {
		id := strings.TrimSuffix(name, ".json")
		t.Run(id, func(t *testing.T) {
			if filepath.Base(name) != name || !strings.HasPrefix(name, bucket+"-") || !strings.HasSuffix(name, ".json") {
				t.Fatal("invalid fixture path", name)
			}
			payload, err := os.ReadFile(filepath.Join(dir, "fixtures", name))
			if err != nil {
				t.Fatal(err)
			}
			sum := sha256.Sum256(payload)
			if hex.EncodeToString(sum[:]) != files[name] {
				t.Fatal("fixture differs from the frozen hash")
			}
			var fixture T
			parser := json.NewDecoder(bytes.NewReader(payload))
			parser.DisallowUnknownFields()
			if err := parser.Decode(&fixture); err != nil {
				t.Fatal(err)
			}
			run(t, id, fixture)
			if !t.Failed() && !t.Skipped() {
				completed++
			}
		})
	}
	if completed != count {
		t.Errorf("%s requires %d successful fixture executions, got %d", bucket, count, completed)
	}
}
