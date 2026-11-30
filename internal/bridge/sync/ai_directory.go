package syncer

import (
	"context"
	"encoding/json"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"math"
	"time"
)

func (e *Engine) captureAIDirectory(ctx context.Context, target model.AITarget, entry model.Entry, settings config.AISettings) (capture model.AICapture, mapping ai.SourceMap, err error) {
	if target.JobID != "" || target.ConflictID != "" || e.deps.AIRefreshDirectory == nil {
		return capture, nil, model.ErrUnsupportedContent
	}
	if err = e.check(ctx); err != nil {
		return capture, nil, err
	}
	scope, err := e.store.Scope(ctx)
	if err != nil {
		return capture, nil, err
	}
	metadata, err := e.store.Metadata(ctx, entry.ID)
	if err != nil {
		return capture, nil, err
	}
	failure := model.OnlineFailure{Cause: "directory_refresh", Outcome: "not_dispatched"}
	if metadata.DirectoryOnline != nil && metadata.DirectoryOnline.Last != nil {
		failure = *metadata.DirectoryOnline.Last
		if e.now().Before(metadata.DirectoryOnline.NotBefore) {
			failure.At = e.now()
			failure.RetryAfterSeconds = int64(math.Ceil(metadata.DirectoryOnline.NotBefore.Sub(e.now()).Seconds()))
		}
	}
	target.DiagnosticCycle = string(entry.ID)
	if metadata.DirectoryOnline != nil && metadata.DirectoryOnline.CycleID != "" {
		target.DiagnosticCycle = metadata.DirectoryOnline.CycleID
	}
	ref, err := e.installStartupAIBundle(ctx)
	if err != nil {
		return capture, nil, err
	}
	facts := struct {
		Cause      string    `json:"cause"`
		VerifiedAt time.Time `json:"verified_at"`
		Cached     bool      `json:"cached"`
		Resolved   bool      `json:"resolved"`
	}{failure.Cause, metadata.DirectoryVerifiedAt, !metadata.DirectoryCachedAt.IsZero(), metadata.DirectoryOnline == nil || metadata.DirectoryOnline.Resolved}
	body, err := json.Marshal(facts)
	if err != nil {
		return capture, nil, err
	}
	expected := model.AIExpected{Target: target, Generation: entry.Generation, IdentityDigest: hashAIValue([]any{scope, entry.ID, entry.Token, entry.Remote}), Bundle: ref, PolicyRevision: settings.PolicyRevision}
	// Bind the original persisted observation, including API code and dispatch
	// evidence. The model-facing cooldown is a countdown and must not invalidate
	// the same capture on every second while an action is being planned.
	expected.InputHash = hashAIValue([]any{expected, metadata.DirectoryVerifiedAt, metadata.DirectoryOnline})
	capture, mapping, err = ai.BuildContext(expected, map[string][]byte{"metadata": body}, nil, settings.Budgets.ContextBytes)
	if err != nil {
		return capture, nil, err
	}
	capture.Status = entry.Status
	capture.Kind = entry.Kind
	capture.ResourceHash = model.AIResourceHash(scope.IdentityHash, entry.Kind, entry.Token)
	capture.Failure = failure
	capture.RemoteFresh = false
	if settings.UseLearnedRules {
		rules, er := e.store.AIRules(ctx)
		if er != nil {
			return capture, nil, er
		}
		for _, r := range rules {
			if !r.Quarantined && r.Rule.Kind == "recovery" && r.Rule.EntryID == entry.ID && r.Rule.MountID == entry.MountID && r.Rule.Context == failure.Cause {
				capture.Recipes = append(capture.Recipes, r.Rule.Actions...)
			}
		}
	}
	if capture.ResourceHash != "" {
		current, err := e.store.Entry(ctx, entry.ID)
		if err != nil {
			return capture, nil, err
		}
		if current.Generation != entry.Generation || current.Token != entry.Token || current.Kind != entry.Kind {
			return capture, nil, model.ErrGenerationChanged
		}
	}
	return capture, mapping, e.store.PinAIBundle(ctx, "capture:"+expected.InputHash, ref)
}
