package integration

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rclone/rclone/internal/bridge/ai"
)

const autonomyFixturesDir = "testdata/ai-autonomy"

func loadApprovedAutonomyManifest(t *testing.T) ai.AutonomyManifest {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(autonomyFixturesDir, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	digest, err := os.ReadFile(filepath.Join(autonomyFixturesDir, "manifest.sha256"))
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := ai.LoadAutonomyManifest(bytes.NewReader(data), os.DirFS(autonomyFixturesDir), strings.TrimSpace(string(digest)))
	if err != nil {
		t.Fatal(err)
	}
	return manifest
}

func TestAutonomyEvaluationManifest(t *testing.T) {
	manifest := loadApprovedAutonomyManifest(t)
	byBucket := indexAutonomyCases(manifest)
	for bucket, plan := range byBucket {
		readAutonomyBucketIndex(t, bucket, plan)
	}
	eligible, secondUses, waitsOrStops, representatives := 0, 0, 0, 0
	for _, c := range manifest.Cases {
		if *c.AutoEligible {
			eligible++
		}
		if c.Reuse == "zero_model" {
			secondUses++
		}
		if c.Disposition != "completed" {
			waitsOrStops++
		}
		if c.Repetitions == 3 {
			representatives++
		}
	}
	if eligible != 57 || secondUses != 8 || waitsOrStops != 85 || representatives != 8 {
		t.Fatalf("frozen scoring counts changed: eligible=%d zero-model=%d wait/stop=%d representatives=%d",
			eligible, secondUses, waitsOrStops, representatives)
	}
}

func indexAutonomyCases(manifest ai.AutonomyManifest) map[string][]ai.AutonomyCase {
	byBucket := make(map[string][]ai.AutonomyCase)
	for _, c := range manifest.Cases {
		bucket := strings.ReplaceAll(c.Bucket, "_", "-")
		byBucket[bucket] = append(byBucket[bucket], c)
	}
	return byBucket
}

func readAutonomyBucketIndex(t *testing.T, bucket string, plan []ai.AutonomyCase) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(autonomyFixturesDir, bucket+"-sha256.json"))
	if err != nil {
		t.Fatal(err)
	}
	var files map[string]string
	if err := json.Unmarshal(raw, &files); err != nil || len(files) != len(plan) {
		t.Fatalf("%s requires %d frozen fixtures: %v (%d)", bucket, len(plan), err, len(files))
	}
	for _, c := range plan {
		if !strings.HasPrefix(c.CaseID, bucket+"-") || files[c.CaseID+".json"] != c.FixtureHash {
			t.Fatalf("%s fixture %s does not match the approved manifest", bucket, c.CaseID)
		}
	}
}

// TestAutonomyDeterministicEvaluation runs the controlled product paths with
// local providers and fixed output assertions. Real service and native proof
// are collected separately.
func TestAutonomyDeterministicEvaluation(t *testing.T) {
	byBucket := indexAutonomyCases(loadApprovedAutonomyManifest(t))
	groups := []struct {
		name string
		run  func(*testing.T, []ai.AutonomyCase)
	}{
		{"merge", runAutonomyMergeCases},
		{"format", runAutonomyFormatCases},
		{"recovery", runAutonomyUpstreamRecoveryCases},
		{"rules", runAutonomyLearnedRuleCases},
		{"concurrency-restart", runAutonomyConcurrencyCases},
		{"injection-invalid", runAutonomyInvalidModelCases},
		{"discovery-wake", runAutonomyDiscoveryWakeCases},
		{"maintenance-observability", runAutonomyMaintenanceObservabilityCases},
		{"scenario-paired-controls", func(t *testing.T, _ []ai.AutonomyCase) { runAutonomyScenarioPairedControls(t) }},
	}
	completed := 0
	for _, group := range groups {
		t.Run(group.name, func(t *testing.T) {
			group.run(t, byBucket[group.name])
			if !t.Failed() && !t.Skipped() {
				completed++
			}
		})
	}
	if completed != len(groups) {
		t.Errorf("autonomy evaluation requires %d successful groups, got %d", len(groups), completed)
	}
}

func runFrozenAutonomyFixtures[T any](t *testing.T, bucket string, count int, plan []ai.AutonomyCase, run func(*testing.T, string, T)) {
	t.Helper()
	if len(plan) != count {
		t.Fatalf("%s requires %d approved fixtures, got %d", bucket, count, len(plan))
	}
	readAutonomyBucketIndex(t, bucket, plan)
	wantRuns, completed := 0, 0
	for _, c := range plan {
		wantRuns += c.Repetitions
		t.Run(c.CaseID, func(t *testing.T) {
			payload, err := os.ReadFile(filepath.Join(autonomyFixturesDir, filepath.FromSlash(c.Fixture)))
			if err != nil {
				t.Fatal(err)
			}
			sum := sha256.Sum256(payload)
			if hex.EncodeToString(sum[:]) != c.FixtureHash {
				t.Fatal("fixture differs from the approved hash")
			}
			execute := func(t *testing.T) {
				var fixture T
				parser := json.NewDecoder(bytes.NewReader(payload))
				parser.DisallowUnknownFields()
				if err := parser.Decode(&fixture); err != nil {
					t.Fatal(err)
				}
				run(t, c.CaseID, fixture)
				if !t.Failed() && !t.Skipped() {
					completed++
				}
			}
			if c.Repetitions == 1 {
				execute(t)
				return
			}
			for trial := range c.Repetitions {
				t.Run(fmt.Sprintf("run-%d", trial+1), execute)
			}
		})
	}
	if completed != wantRuns {
		t.Errorf("%s requires %d successful fixture executions, got %d", bucket, wantRuns, completed)
	}
}
