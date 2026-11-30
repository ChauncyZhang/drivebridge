package syncer

import (
	"bytes"
	"context"
	"errors"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/markdown"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
)

func (e *Engine) captureRecoveryRecipes(ctx context.Context, settings config.AISettings, entry model.Entry, capture *model.AICapture) error {
	if settings.Mode != "auto" || !settings.UseLearnedRules {
		return nil
	}
	rules, err := e.store.AIRules(ctx)
	if err != nil {
		return err
	}
	for _, record := range rules {
		rule := record.Rule
		if record.Quarantined || rule.Kind != "recovery" || rule.MountID != entry.MountID || rule.EntryID != entry.ID || rule.Context != capture.Failure.Cause {
			continue
		}
		if e.deps.AIAllowedRules != nil && e.deps.AIAllowedRules(ctx, []string{rule.ID}) != nil {
			continue
		}
		capture.Recipes = append(capture.Recipes, rule.Actions...)
		for range rule.Actions {
			capture.RecipeIDs = append(capture.RecipeIDs, rule.ID)
		}
	}
	return nil
}

func (e *Engine) LearnAIResult(ctx context.Context, evidence model.AILearningEvidence) (records []model.AIRuleRecord, err error) {
	records = []model.AIRuleRecord{}
	var rules []model.AILearnedRule
	var entry model.Entry
	var base *markdown.Codec
	var expected model.AIBundleRef
	switch evidence.Kind {
	case "repair":
		if evidence.Repair == nil || evidence.Recovery != nil {
			return nil, store.ErrIntegrity
		}
		actual, er := e.CompletedAIRepair(ctx, evidence.Repair.Receipt.RequestID)
		if er != nil {
			return nil, er
		}
		if hashAIValue(actual) != hashAIValue(*evidence.Repair) {
			return nil, store.ErrIntegrity
		}
		known, lookupErr := e.store.AIRules(ctx)
		if lookupErr != nil {
			return nil, lookupErr
		}
		replayed := []model.AIRuleRecord{}
		for _, r := range known {
			if r.Evidence.Repair != nil && r.Evidence.Repair.Receipt.RequestID == actual.Receipt.RequestID && !r.Quarantined {
				replayed = append(replayed, r)
			}
		}
		if len(replayed) > 0 {
			return replayed, nil
		}
		original, er := e.store.AIOriginal(ctx, actual.Receipt.RequestID)
		if er != nil {
			return nil, er
		}
		entry = original
		settings, er := e.aiSettings(ctx, entry.MountID)
		if er != nil {
			return nil, er
		}
		if !settings.LearnRules || settings.Mode != "auto" {
			return records, nil
		}
		// Only native-document format conversions can become format rules. Content
		// merges are considered only if the independent preservation proof passes.
		if entry.Kind != model.KindDocx {
			return records, nil
		}
		expected, er = e.store.ActiveAIBundle(ctx, entry.ID)
		if er != nil && !errors.Is(er, store.ErrNotFound) {
			return nil, er
		}
		if expected.ID != "" {
			base, er = e.codecForBundle(ctx, expected)
		} else {
			base, er = markdown.NewCodec(markdown.StartupRuleBundle())
		}
		if er != nil {
			return nil, er
		}
		originalInput, er := e.store.AIOriginalInput(ctx, actual.Receipt.RequestID)
		if er != nil {
			return nil, er
		}
		before, _, er := e.readMergeBody(ctx, originalInput)
		if er != nil {
			return nil, er
		}
		formatOutput, er := e.store.AIFormatOutput(ctx, actual.Receipt.RequestID)
		if er != nil {
			return nil, er
		}
		after, _, er := e.readMergeBody(ctx, formatOutput)
		if er != nil {
			return nil, er
		}
		validation, er := e.store.AIValidation(ctx, actual.Receipt.ValidationID)
		if er != nil {
			return nil, er
		}
		infer := ai.InferFormatRules
		if validation.Phase == "pre_create" && validation.Converted != "" {
			if hashAIValue(validation) != actual.ValidationHash {
				return nil, store.ErrIntegrity
			}
			op, opErr := e.store.CreateForJob(ctx, actual.Receipt.JobID)
			if opErr != nil {
				return nil, opErr
			}
			snap, view, readErr := e.loadDoc(ctx, actual.FinalSnapshot)
			if readErr != nil {
				return nil, readErr
			}
			pinned, codecErr := e.codecForBundle(ctx, op.Bundle)
			if codecErr != nil {
				return nil, codecErr
			}
			if op.State != "finished" || op.EntryID != entry.ID || op.Input != validation.Desired ||
				op.Bundle != validation.Expected.Bundle || snap.Bundle != op.Bundle ||
				op.Token != snap.Token || !pinned.Matches(after, view) {
				return nil, store.ErrIntegrity
			}
			infer = ai.InferPreCreateFormatRules
		}
		rules, er = infer(base.Bundle(), before, after, entry.MountID, entry.ID)
		if er != nil {
			return records, nil
		}
	case "recovery":
		if evidence.Recovery == nil || evidence.Repair != nil {
			return nil, store.ErrIntegrity
		}
		actual, er := e.store.AIRecoveryReceipt(ctx, evidence.Recovery.ActionID)
		if er != nil {
			return nil, er
		}
		if hashAIValue(actual) != hashAIValue(*evidence.Recovery) {
			return nil, store.ErrIntegrity
		}
		intent, er := e.store.AIRecoveryIntent(ctx, actual.ActionID)
		if er != nil {
			return nil, er
		}
		entry, er = e.store.Entry(ctx, actual.Expected.Target.EntryID)
		if er != nil {
			return nil, er
		}
		settings, er := e.aiSettings(ctx, entry.MountID)
		if er != nil {
			return nil, er
		}
		if !settings.LearnRules || settings.Mode != "auto" {
			return records, nil
		}
		readOnly := false
		for _, d := range e.AIRecoveryDescriptors() {
			if d.ID == actual.DescriptorID && d.Version == actual.DescriptorVersion {
				readOnly = d.ReadOnly
			}
		}
		if !readOnly {
			return records, nil
		}
		if intent.FailureCause == "" {
			return records, nil
		}
		action := intent.Action
		action.Arguments = model.AIActionArgs{EntryID: entry.ID}
		action.ExpectedEffect = "verify implemented descriptor postconditions"
		rule := model.AILearnedRule{Kind: "recovery", Version: 1, MountID: entry.MountID, EntryID: entry.ID, NodeKind: string(entry.Kind), Context: intent.FailureCause, Source: action.DescriptorID, Actions: []model.AIRecoveryAction{action}}
		rule.ID = hashAIValue([]any{rule.Kind, rule.MountID, rule.EntryID, rule.Context, rule.Source})
		rules = []model.AILearnedRule{rule}
		expected, _ = e.store.ActiveAIBundle(ctx, entry.ID)
	default:
		return nil, store.ErrIntegrity
	}
	known, er := e.store.AIRules(ctx)
	if er != nil {
		return nil, er
	}
	existing := []model.AIRuleRecord{}
	for _, rule := range rules {
		for _, old := range known {
			if old.Rule.ID == rule.ID {
				if old.Quarantined {
					return records, nil
				}
				existing = append(existing, old)
			}
		}
	}
	if len(existing) == len(rules) && len(rules) > 0 {
		return existing, nil
	}
	var ref model.AIBundleRef
	if base != nil {
		bundle := base.Bundle()
		bundle.ID = ""
		bundle.Learned = append(bundle.Learned, rules...)
		compiled, er := markdown.NewCodec(bundle)
		if er != nil {
			return nil, er
		}
		blob, er := e.store.PutBlob(ctx, bytes.NewReader(compiled.Artifact()))
		if er != nil {
			return nil, er
		}
		ref = compiled.Ref()
		if ref.ID != string(blob) {
			return nil, store.ErrIntegrity
		}
	}
	for _, rule := range rules {
		records = append(records, model.AIRuleRecord{Rule: rule, Bundle: ref, Evidence: evidence, CreatedAt: e.now()})
	}
	err = e.withAIAdmission(ctx, func(ctx context.Context) error {
		settings, er := e.aiSettings(ctx, entry.MountID)
		if er != nil {
			return er
		}
		if settings.Mode != "auto" || !settings.LearnRules {
			return model.ErrVersionChanged
		}
		return e.store.PublishAIRules(ctx, expected, records)
	})
	if err == nil {
		initial := append([]model.AIRuleRecord(nil), records...)
		for _, record := range initial {
			promoted, er := e.promoteAIFormatRule(ctx, record)
			if er == nil && promoted != nil {
				records = append(records, *promoted)
			}
		}
	}
	return
}

func (e *Engine) bindCurrentAIJob(ctx context.Context, job *model.Job) error {
	if job.Bundle.ID != "" {
		return nil
	}
	if e.deps.AISettings == nil {
		return nil
	}
	settings, err := e.deps.AISettings(ctx)
	if err != nil || !settings.UseLearnedRules {
		return nil
	}
	entry, err := e.store.Entry(ctx, job.EntryID)
	if err != nil {
		return err
	}
	if entry.Kind != model.KindDocx {
		return nil
	}
	journal, err := e.store.Journal(ctx, job.ID)
	if err != nil {
		return err
	}
	if journal.Job.Plan != "" || len(journal.Operations) > 0 {
		return nil
	}
	ref, err := e.store.ActiveAIBundle(ctx, job.EntryID)
	if errors.Is(err, store.ErrNotFound) {
		ref, err = e.store.ActiveAIBundle(ctx, "")
	}

	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	codec, err := e.codecForBundle(ctx, ref)
	if err != nil {
		return err
	}
	startup, err := markdown.NewCodec(markdown.StartupRuleBundle())
	if err != nil {
		return err
	}
	if !bytes.Equal(codec.Bundle().Rules, startup.Bundle().Rules) {
		return nil
	}
	if _, er := e.checkAIBundle(ctx, ref); er != nil {
		if errors.Is(er, model.ErrUnsupportedContent) {
			return nil
		}
		return er
	}
	if err = e.store.BindAIJobBundle(ctx, job.ID, ref); err != nil {
		return err
	}
	job.Bundle = ref
	return nil
}

func (e *Engine) QuarantineAIRule(ctx context.Context, id, reason string) error {
	return e.withAIAdmission(ctx, func(ctx context.Context) error { return e.store.QuarantineAIRule(ctx, id, reason) })
}
