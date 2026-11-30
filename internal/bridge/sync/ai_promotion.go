package syncer

import (
	"bytes"
	"context"
	"errors"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/markdown"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
)

// Promotion is limited to this mount and document kind, after two independently
// confirmed inputs from distinct documents and the five program-owned positives.
func (e *Engine) promoteAIFormatRule(ctx context.Context, narrow model.AIRuleRecord) (*model.AIRuleRecord, error) {
	if narrow.Rule.Kind != "format" || narrow.Rule.EntryID == "" {
		return nil, nil
	}
	all, err := e.store.AIRules(ctx)
	if err != nil {
		return nil, err
	}
	inputs := map[string]bool{}
	entries := map[model.EntryID]bool{}
	var supporting []model.AILearningEvidence
	var parents []string
	for _, r := range all {
		if r.Quarantined || r.Rule.Kind != "format" || r.Rule.EntryID == "" || r.Rule.MountID != narrow.Rule.MountID || r.Rule.NodeKind != narrow.Rule.NodeKind || r.Rule.Source != narrow.Rule.Source || r.Rule.Opcode != narrow.Rule.Opcode || r.Rule.Context != narrow.Rule.Context || r.Evidence.Repair == nil {
			continue
		}
		proof, er := e.CompletedAIRepair(ctx, r.Evidence.Repair.Receipt.RequestID)
		if er != nil || hashAIValue(proof) != hashAIValue(*r.Evidence.Repair) {
			continue
		}
		original, er := e.store.AIOriginal(ctx, proof.Receipt.RequestID)
		if er != nil {
			continue
		}
		originalInput, er := e.store.AIOriginalInput(ctx, proof.Receipt.RequestID)
		if er != nil {
			continue
		}
		if inputs[string(originalInput)] || entries[original.ID] {
			continue
		}
		before, _, er := e.readMergeBody(ctx, originalInput)
		if er != nil {
			continue
		}
		formatOutput, er := e.store.AIFormatOutput(ctx, proof.Receipt.RequestID)
		if er != nil {
			continue
		}
		after, _, er := e.readMergeBody(ctx, formatOutput)
		if er != nil {
			continue
		}
		if er = ai.EvaluateFormatRule(markdown.StartupRuleBundle(), narrow.Rule, before, after); er != nil {
			continue
		}
		inputs[string(originalInput)] = true
		entries[original.ID] = true
		supporting = append(supporting, r.Evidence)
		parents = append(parents, r.Rule.ID)
	}
	if len(inputs) < 2 {
		return nil, nil
	}
	rule := narrow.Rule
	rule.EntryID = ""
	rule.ID = hashAIValue([]any{"promoted", rule.MountID, rule.NodeKind, rule.Context, rule.Source, rule.Opcode})
	for _, r := range all {
		if r.Rule.ID == rule.ID {
			return nil, nil
		}
	}
	expected, err := e.store.ActiveAIBundle(ctx, "")
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	bundle := markdown.StartupRuleBundle()
	if expected.ID != "" {
		old, er := e.codecForBundle(ctx, expected)
		if er != nil {
			return nil, er
		}
		bundle = old.Bundle()
		bundle.ID = ""
	}
	// A human rules update has priority for future jobs; never publish a bundle
	// carrying a stale manual-rule snapshot after that update.
	startup, err := markdown.NewCodec(markdown.StartupRuleBundle())
	if err != nil {
		return nil, err
	}
	current, err := markdown.NewCodec(bundle)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(startup.Bundle().Rules, current.Bundle().Rules) {
		return nil, nil
	}
	bundle.Learned = append(bundle.Learned, rule)
	compiled, err := markdown.NewCodec(bundle)
	if err != nil {
		return nil, err
	}
	blob, err := e.store.PutBlob(ctx, bytes.NewReader(compiled.Artifact()))
	if err != nil {
		return nil, err
	}
	if compiled.Ref().ID != string(blob) {
		return nil, store.ErrIntegrity
	}
	promoted := model.AIRuleRecord{Rule: rule, Bundle: compiled.Ref(), Evidence: narrow.Evidence, Supporting: supporting, Parents: parents, CreatedAt: e.now()}
	err = e.withAIAdmission(ctx, func(ctx context.Context) error {
		s, er := e.aiSettings(ctx, rule.MountID)
		if er != nil {
			return er
		}
		if !s.LearnRules || !s.UseLearnedRules || s.Mode != "auto" {
			return model.ErrVersionChanged
		}
		return e.store.PublishAIRules(ctx, expected, []model.AIRuleRecord{promoted})
	})
	if err != nil {
		return nil, err
	}
	return &promoted, nil
}
