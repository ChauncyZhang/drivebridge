package syncer

import (
	"context"
	"encoding/json"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/model"
)

// Binary and namespace diagnosis contains only typed metadata, never file bytes
// or an executable substitute for the original operation journal.
func (e *Engine) captureAIMetadata(ctx context.Context, target model.AITarget) (capture model.AICapture, mapping ai.SourceMap, err error) {
	scope, err := e.store.Scope(ctx)
	if err != nil {
		return capture, nil, err
	}
	if scope.MountID != target.MountID {
		return capture, nil, model.ErrIdentityChanged
	}
	settings, err := e.aiSettings(ctx, target.MountID)
	if err != nil {
		return capture, nil, err
	}
	if err = e.check(ctx); err != nil {
		return capture, nil, err
	}
	var entry model.Entry
	var ref model.AIBundleRef
	failure := model.OnlineFailure{Cause: "unclassified_error", Outcome: "not_dispatched"}
	var binding any
	domain := "binary"
	if target.NamespaceID != "" {
		work, er := e.store.NamespaceJournal(ctx, target.NamespaceID)
		if er != nil {
			return capture, nil, er
		}
		matched := false
		for _, prior := range work.Before {
			if prior.ID == target.EntryID {
				entry = prior
				matched = true
				break
			}
		}
		if !matched {
			return capture, nil, model.ErrIdentityChanged
		}
		if work.Online != nil && work.Online.Last != nil {
			failure = *work.Online.Last
		}
		if work.Dispatched {
			failure.Outcome = "dispatched_unconfirmed"
		}
		binding = work
		target.DiagnosticCycle = work.Op.ID
		if work.Online != nil && work.Online.CycleID != "" {
			target.DiagnosticCycle = work.Online.CycleID
		}
		domain = "namespace"
	} else {
		entry, err = e.store.Entry(ctx, target.EntryID)
		if err != nil {
			return capture, nil, err
		}
		if entry.Kind != model.KindFile || model.IsMarkdownFile(entry) {
			return capture, nil, model.ErrUnsupportedContent
		}
		jobs, er := e.store.Pending(ctx)
		if er != nil {
			return capture, nil, er
		}
		var job model.Job
		for _, candidate := range jobs {
			if candidate.EntryID == entry.ID && candidate.Generation == entry.Generation && (target.JobID == "" || candidate.ID == target.JobID) {
				job = candidate
				break
			}
		}
		if target.JobID != "" && job.ID == "" {
			return capture, nil, model.ErrVersionChanged
		}
		if target.JobID == "" {
			target.JobID = job.ID
		}
		target, err = e.canonicalAICycle(ctx, target, job)
		if err != nil {
			return capture, nil, err
		}
		ref = job.Bundle
		binding = job
		if job.ID != "" {
			journal, er := e.store.Journal(ctx, job.ID)
			if er != nil {
				return capture, nil, er
			}
			if journal.Online != nil && journal.Online.Last != nil {
				failure = *journal.Online.Last
			} else if journal.ErrorCode != "" {
				failure.Cause = journal.ErrorCode
			}
			if job.State == model.StatusAwaitingVerification || job.State == model.StatusUploading && job.Plan != "" {
				failure.Cause = "unknown_result"
				failure.Outcome = "dispatched_unconfirmed"
			}
			binding = journal
		}
	}
	if entry.MountID != scope.MountID {
		return capture, nil, model.ErrIdentityChanged
	}
	if ref.ID == "" {
		ref, err = e.installStartupAIBundle(ctx)
		if err != nil {
			return capture, nil, err
		}
	}
	expected := model.AIExpected{Target: target, Generation: entry.Generation, IdentityDigest: hashAIValue([]any{scope, entry.ID, entry.Token, entry.Kind}), Bundle: ref, PolicyRevision: settings.PolicyRevision}
	expected.InputHash = hashAIValue([]any{expected, binding, failure.ID, failure.Cause, failure.Outcome})
	facts := struct {
		Domain      string       `json:"domain"`
		Cause       string       `json:"cause"`
		Outcome     string       `json:"outcome"`
		Kind        model.Kind   `json:"kind"`
		ContentHash model.BlobID `json:"content_hash"`
	}{domain, failure.Cause, failure.Outcome, entry.Kind, entry.Local}
	body, err := json.Marshal(facts)
	if err != nil {
		return capture, nil, err
	}
	capture, mapping, err = ai.BuildContext(expected, map[string][]byte{"metadata": body}, nil, settings.Budgets.ContextBytes)
	if err != nil {
		return capture, nil, err
	}
	capture.Kind = entry.Kind
	capture.RecoveryDomain = domain
	capture.Status = entry.Status
	capture.Failure = failure
	if settings.UseLearnedRules && domain == "binary" {
		records, er := e.store.AIRules(ctx)
		if er != nil {
			return capture, nil, er
		}
		for _, r := range records {
			if !r.Quarantined && r.Rule.Kind == "recovery" && r.Rule.EntryID == entry.ID && r.Rule.MountID == entry.MountID && r.Rule.Context == failure.Cause {
				capture.Recipes = append(capture.Recipes, r.Rule.Actions...)
			}
		}
	}
	return capture, mapping, e.store.PinAIBundle(ctx, "capture:"+expected.InputHash, ref)
}
