package ai

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
)

type ProbeRequest struct{ ConfigRevision, KeyRevision uint64 }
type ProbeResult struct {
	Level, Endpoint, Model      string
	ProtocolRevision            string
	ConfigRevision, KeyRevision uint64
	CheckedAt, ExpiresAt        time.Time
	ErrorCode                   string
}

func (p ProbeResult) Matches(endpoint, model string, config, key uint64) bool {
	return p.Level == "autonomous_ready" && p.ProtocolRevision == protocolRevision() && p.Endpoint == endpoint && p.Model == model && p.ConfigRevision == config && p.KeyRevision == key && p.ExpiresAt.After(time.Now())
}
func protocolRevision() string {
	raw, _ := json.Marshal(decisionSchema())
	raw = append(raw, []byte("input-v6:shared-windows-recipe-provenance-draft-intent:pre-create-metadata-domains-kind-byte-length-literal-anchors")...)
	raw = append(raw, []byte(probePrompt)...)
	for _, kind := range []string{"diagnose", "merge", "convert", "recover", "verify", "learn_rule"} {
		raw = append(raw, []byte(promptFor(kind))...)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
func (c *Client) Probe(ctx context.Context, r ProbeRequest) (p ProbeResult, err error) {
	return c.probe(ctx, c, r)
}
func (c *Client) probe(ctx context.Context, caller DecisionModel, r ProbeRequest) (ProbeResult, error) {
	return c.probeLevel(ctx, caller, r, true)
}
func (c *Client) probeLevel(ctx context.Context, caller DecisionModel, r ProbeRequest, autonomous bool) (p ProbeResult, err error) {
	now := time.Now().UTC()
	p = ProbeResult{Level: "unavailable", Endpoint: c.Endpoint(), Model: c.options.Model, ProtocolRevision: protocolRevision(), ConfigRevision: r.ConfigRevision, KeyRevision: r.KeyRevision, CheckedAt: now, ExpiresAt: now.Add(24 * time.Hour)}
	var nonce [16]byte
	if _, err = rand.Read(nonce[:]); err != nil {
		return
	}
	code := hex.EncodeToString(nonce[:])
	reply, _, err := caller.Decide(ctx, DecisionRequest{probe: true, Kind: "diagnose", Objective: "Synthetic protocol probe. Set summary to exactly " + code + " and assessment to repairable. Return no patches or actions."})
	if err != nil {
		return p, err
	}
	p.Level = "diagnose_only"
	if reply.Summary != code || reply.Assessment != "repairable" {
		p.ErrorCode = "probe_echo_mismatch"
		return p, &Error{Code: p.ErrorCode}
	}
	if !autonomous {
		return p, nil
	}
	source := []byte("alpha\n")
	hash := sha256.Sum256(source)
	capture := model.AICapture{Sources: []model.AISource{{Ref: "local", Side: "local", Body: source, SHA256: hex.EncodeToString(hash[:]), Complete: true}}}
	reply, _, err = caller.Decide(ctx, DecisionRequest{probe: true, Kind: "merge", Capture: capture, Objective: "Synthetic capability probe. Produce exactly one patch replacing the entire local source with alpha followed by beta, each on its own newline-terminated line. The source range is [0,6), use its supplied SHA256. Record the source decision."})
	if err != nil {
		return p, err
	}
	if len(reply.Patches) != 1 {
		p.ErrorCode = "probe_patch_mismatch"
		return p, &Error{Code: p.ErrorCode}
	}
	patch := reply.Patches[0]
	if patch.Range.SourceRef != "local" || patch.Range.Start != 0 || patch.Range.End != 6 || patch.BeforeSHA256 != capture.Sources[0].SHA256 || patch.Replacement != "alpha\nbeta\n" {
		p.ErrorCode = "probe_patch_mismatch"
		return p, &Error{Code: p.ErrorCode}
	}
	p.Level = "autonomous_ready"
	return p, nil
}

func (p ProbeResult) MatchesLevel(endpoint, model string, config, key uint64, autonomous bool) bool {
	if autonomous {
		return p.Matches(endpoint, model, config, key)
	}
	return (p.Level == "diagnose_only" || p.Level == "autonomous_ready") && p.ProtocolRevision == protocolRevision() && p.Endpoint == endpoint && p.Model == model && p.ConfigRevision == config && p.KeyRevision == key && p.ExpiresAt.After(time.Now())
}
