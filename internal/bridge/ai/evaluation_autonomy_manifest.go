package ai

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"regexp"
	"strings"
)

const autonomyManifestLimit = 8 << 20

var autonomyCaseID = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,79}$`)
var autonomyTestPath = regexp.MustCompile(`^(ai|integration|manager|sync)\.Test[A-Za-z0-9_]+(/[A-Za-z0-9_-]+)*$`)

type AutonomyManifest struct {
	SchemaVersion int            `json:"schema_version"`
	Cases         []AutonomyCase `json:"cases"`
	approvedHash  string
	canonicalHash string
}

type AutonomyCase struct {
	CaseID             string                  `json:"case_id"`
	Bucket             string                  `json:"bucket"`
	ScenarioIDs        []string                `json:"scenario_ids"`
	ScenarioChecks     []AutonomyScenarioCheck `json:"scenario_checks"`
	Fixture            string                  `json:"fixture"`
	FixtureHash        string                  `json:"fixture_hash"`
	Proof              string                  `json:"proof_kind,omitempty"`
	Reuse              string                  `json:"rule_reuse,omitempty"`
	Disposition        string                  `json:"expected_disposition"`
	AllowedOutputs     []string                `json:"allowed_outputs,omitempty"`
	SemanticInvariants []string                `json:"semantic_invariants,omitempty"`
	ResourceLedger     []AutonomyResource      `json:"resource_ledger"`
	AutoEligible       *bool                   `json:"auto_eligible"`
	Layers             []string                `json:"required_layers"`
	Repetitions        int                     `json:"repetitions"`
}

type AutonomyScenarioCheck struct {
	ScenarioID string `json:"scenario_id"`
	Polarity   string `json:"polarity"`
	TestPath   string `json:"test_path"`
	Assertion  string `json:"assertion"`
}

type AutonomyResource struct {
	ID     string `json:"id"`
	Kind   string `json:"kind"`
	SHA256 string `json:"sha256"`
}

var autonomyBuckets = map[string]int{
	"merge": 30, "format": 25, "recovery": 20, "rules": 20,
	"concurrency_restart": 15, "injection_invalid": 10, "discovery_wake": 20,
	"maintenance_observability": 20,
}

// LoadAutonomyManifest verifies the previously approved manifest and every
// independent fixture before an evaluation runner can dispatch any case.
func LoadAutonomyManifest(reader io.Reader, fixtures fs.FS, frozenSHA256 string) (AutonomyManifest, error) {
	var manifest AutonomyManifest
	data, err := readAutonomyArtifact(reader)
	if err != nil || frozenSHA256 != autonomySHA256(data) || !uniqueJSON(data) {
		return manifest, errors.New("autonomy manifest does not match approved bytes")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&manifest); err != nil {
		return manifest, fmt.Errorf("invalid autonomy manifest: %w", err)
	}
	if manifest.SchemaVersion != 1 || len(manifest.Cases) != 160 {
		return manifest, errors.New("autonomy manifest requires schema 1 and 160 cases")
	}

	top, err := fs.ReadDir(fixtures, ".")
	if err != nil {
		return manifest, err
	}
	found := false
	for _, d := range top {
		found = found || d.Name() == "fixtures" && d.IsDir()
	}
	if !found {
		return manifest, errors.New("missing fixture directory")
	}
	items, err := fs.ReadDir(fixtures, "fixtures")
	if err != nil {
		return manifest, err
	}
	if len(items) != len(manifest.Cases) {
		return manifest, errors.New("fixture directory must exactly match the approved cases")
	}
	regular := make(map[string]bool, len(items))
	for _, d := range items {
		regular["fixtures/"+d.Name()] = d.Type().IsRegular()
	}

	ids := map[string]bool{}
	buckets := map[string]int{}
	representatives := map[string]bool{}
	scenarios := map[string]uint8{}
	for i := 1; i <= 44; i++ {
		scenarios[fmt.Sprintf("S%02d", i)] = 0
	}
	stops := 0
	layersSelected := map[string]bool{}
	for _, c := range manifest.Cases {
		if !autonomyCaseID.MatchString(c.CaseID) || ids[c.CaseID] || autonomyBuckets[c.Bucket] == 0 {
			return manifest, errors.New("invalid case identity or bucket")
		}
		ids[c.CaseID] = true
		if err := validateAutonomyCase(c, scenarios); err != nil {
			return manifest, fmt.Errorf("case %s: %w", c.CaseID, err)
		}
		if c.Fixture != "fixtures/"+c.CaseID+".json" || !regular[c.Fixture] {
			return manifest, fmt.Errorf("case %s has no dedicated regular fixture", c.CaseID)
		}
		file, err := fixtures.Open(c.Fixture)
		if err != nil {
			return manifest, err
		}
		raw, readErr := readAutonomyArtifact(file)
		closeErr := file.Close()
		if readErr != nil || closeErr != nil || c.FixtureHash != autonomySHA256(raw) || !uniqueJSON(raw) {
			return manifest, fmt.Errorf("case %s fixture failed integrity validation", c.CaseID)
		}
		var fixture struct {
			CaseID string `json:"case_id"`
		}
		if err := json.Unmarshal(raw, &fixture); err != nil || fixture.CaseID != c.CaseID {
			return manifest, fmt.Errorf("case %s fixture identity does not match the manifest", c.CaseID)
		}
		for _, layer := range c.Layers {
			layersSelected[layer] = true
		}
		buckets[c.Bucket]++
		representatives[c.Bucket] = representatives[c.Bucket] || c.Repetitions == 3
		if c.Disposition == "wait" || c.Disposition == "stopped" {
			stops++
		}
	}
	if !layersSelected["ipc"] || !layersSelected["model"] || !layersSelected["native"] {
		return manifest, errors.New("missing IPC, model or native acceptance layer")
	}
	if stops < 40 {
		return manifest, errors.New("fewer than 40 required-wait or stop cases")
	}
	for bucket, count := range autonomyBuckets {
		if buckets[bucket] != count || !representatives[bucket] {
			return manifest, fmt.Errorf("bucket %s needs %d cases and a three-run representative", bucket, count)
		}
	}
	for id, coverage := range scenarios {
		if coverage != 3 {
			return manifest, fmt.Errorf("scenario %s needs both positive and guard assertions", id)
		}
	}
	canonical, err := json.Marshal(manifest)
	if err != nil {
		return manifest, err
	}
	manifest.approvedHash, manifest.canonicalHash = frozenSHA256, autonomySHA256(canonical)
	return manifest, nil
}

func (m AutonomyManifest) stillApproved() bool {
	canonical, err := json.Marshal(m)
	return m.approvedHash != "" && err == nil && autonomySHA256(canonical) == m.canonicalHash
}

func validateAutonomyCase(c AutonomyCase, scenarios map[string]uint8) error {
	if c.AutoEligible == nil || c.Disposition != "completed" && c.Disposition != "wait" && c.Disposition != "stopped" ||
		*c.AutoEligible && c.Disposition != "completed" {
		return errors.New("invalid or unfrozen expected disposition")
	}
	if len(c.AllowedOutputs)+len(c.SemanticInvariants) == 0 || c.ResourceLedger == nil ||
		c.Repetitions != 1 && c.Repetitions != 3 {
		return errors.New("missing output oracle, resource ledger, or repetition count")
	}
	for _, entries := range [][]string{c.AllowedOutputs, c.SemanticInvariants} {
		for _, assertion := range entries {
			if strings.TrimSpace(assertion) == "" {
				return errors.New("empty output oracle")
			}
		}
	}
	if c.Proof != "" && c.Proof != "independent" && c.Proof != "f3" || c.Proof == "f3" && c.Disposition != "completed" {
		return errors.New("invalid confirmation proof requirement")
	}
	if c.Reuse != "" && (c.Bucket != "rules" || c.Reuse != "zero_model" && c.Reuse != "no_match") ||
		c.Reuse == "zero_model" && (!*c.AutoEligible || c.Disposition != "completed") {
		return errors.New("invalid requirement for independent second-use replay")
	}
	layerIDs := map[string]bool{}
	for _, layer := range c.Layers {
		if layerIDs[layer] || layer != "deterministic" && layer != "ipc" && layer != "model" && layer != "native" {
			return errors.New("invalid or repeated required layer")
		}
		layerIDs[layer] = true
	}
	if !layerIDs["deterministic"] {
		return errors.New("missing deterministic required layer")
	}
	resources := map[string]bool{}
	for _, resource := range c.ResourceLedger {
		digest, err := hex.DecodeString(resource.SHA256)
		if resource.ID == "" || resource.Kind == "" || resources[resource.ID] || err != nil || len(digest) != sha256.Size {
			return errors.New("invalid resource identity or hash")
		}
		resources[resource.ID] = true
	}
	tags := map[string]bool{}
	for _, id := range c.ScenarioIDs {
		if _, valid := scenarios[id]; !valid || tags[id] {
			return errors.New("unknown or repeated scenario")
		}
		tags[id] = true
	}
	if len(tags) == 0 || len(c.ScenarioChecks) == 0 {
		return errors.New("missing scenario assertions")
	}
	asserted := map[string]bool{}
	for _, check := range c.ScenarioChecks {
		identity := check.ScenarioID + "/" + check.Polarity
		if !tags[check.ScenarioID] || asserted[identity] || !autonomyTestPath.MatchString(check.TestPath) || strings.TrimSpace(check.Assertion) == "" {
			return errors.New("invalid or repeated scenario assertion")
		}
		asserted[identity] = true
		switch check.Polarity {
		case "positive":
			scenarios[check.ScenarioID] |= 1
		case "guard":
			scenarios[check.ScenarioID] |= 2
		default:
			return errors.New("unknown scenario polarity")
		}
	}
	for tag := range tags {
		if !asserted[tag+"/positive"] && !asserted[tag+"/guard"] {
			return errors.New("scenario tag has no assertion")
		}
	}
	return nil
}

func readAutonomyArtifact(r io.Reader) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(r, autonomyManifestLimit+1))
	if err != nil || len(raw) == 0 || len(raw) > autonomyManifestLimit {
		return nil, errors.New("invalid evaluation artifact size or read")
	}
	return raw, nil
}

func autonomySHA256(data []byte) string {
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}
