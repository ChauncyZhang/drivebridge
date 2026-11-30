package syncer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"

	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/markdown"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/online"
	"github.com/rclone/rclone/internal/bridge/store"
)

func (e *Engine) aiSettings(ctx context.Context, mount model.MountID) (config.AISettings, error) {
	if e.deps.AISettings == nil {
		return config.AISettings{}, model.ErrUnsupportedContent
	}
	s, err := e.deps.AISettings(ctx)
	if err != nil {
		return s, err
	}
	if s.Mode == "off" {
		return s, model.ErrUnsupportedContent
	}
	for _, id := range s.AllowedMounts {
		if id == mount {
			return s, nil
		}
	}
	return s, model.ErrIdentityChanged
}
func (e *Engine) installStartupAIBundle(ctx context.Context) (model.AIBundleRef, error) {
	if err := e.store.EnsureAIUpgradeBackup(ctx); err != nil {
		return model.AIBundleRef{}, err
	}
	c, err := markdown.NewCodec(markdown.StartupRuleBundle())
	if err != nil {
		return model.AIBundleRef{}, err
	}
	blob, err := e.store.PutBlob(ctx, bytes.NewReader(c.Artifact()))
	if err != nil {
		return model.AIBundleRef{}, err
	}
	ref := c.Ref()
	if string(blob) != ref.ID {
		return ref, store.ErrIntegrity
	}
	return ref, nil
}
func (e *Engine) codecForBundle(ctx context.Context, ref model.AIBundleRef) (*markdown.Codec, error) {
	if ref.ID == "" {
		return markdown.NewCodec(markdown.StartupRuleBundle())
	}
	raw, err := e.read(ctx, model.BlobID(ref.ID))
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(raw)
	if hex.EncodeToString(sum[:]) != ref.ID {
		return nil, store.ErrIntegrity
	}
	var b markdown.RuleBundle
	if json.Unmarshal(raw, &b) != nil {
		return nil, store.ErrIntegrity
	}
	b.ID = ref.ID
	c, err := markdown.NewCodec(b)
	if err != nil {
		return nil, err
	}
	if c.Ref() != ref {
		return nil, store.ErrIntegrity
	}
	return c, nil
}

// captureAI reads immutable evidence without retaining entry/account locks while
// the model runs. The SourceMap stays in the worker and is recreated at validate.
func (e *Engine) captureAI(ctx context.Context, target model.AITarget) (capture model.AICapture, mapping ai.SourceMap, err error) {
	ctx, cancel := context.WithTimeout(ctx, e.opt.InteractiveTimeout)
	defer cancel()
	if err = e.check(ctx); err != nil {
		return capture, nil, err
	}
	if target.NamespaceID != "" {
		return e.captureAIMetadata(ctx, target)
	}
	if e.deps.ShouldSync != nil {
		allowed, er := e.deps.ShouldSync(ctx, target.EntryID)
		if er != nil {
			return capture, nil, er
		}
		if !allowed {
			return capture, nil, model.ErrIdentityChanged
		}
	}
	en, err := e.store.Entry(ctx, target.EntryID)
	if err != nil {
		return capture, nil, err
	}
	if target.MountID != en.MountID {
		return capture, nil, model.ErrIdentityChanged
	}
	settings, err := e.aiSettings(ctx, en.MountID)
	if err != nil {
		return capture, nil, err
	}
	if en.Kind == model.KindFolder {
		return e.captureAIDirectory(ctx, target, en, settings)
	}
	if en.Kind == model.KindFile && !model.IsMarkdownFile(en) {
		return e.captureAIMetadata(ctx, target)
	}
	if en.Kind != model.KindDocx && !model.IsMarkdownFile(en) {
		return capture, nil, model.ErrUnsupportedContent
	}
	scope, err := e.store.Scope(ctx)
	if err != nil {
		return capture, nil, err
	}
	jobs, err := e.store.Pending(ctx)
	if err != nil {
		return capture, nil, err
	}
	var job model.Job
	for _, j := range jobs {
		if j.EntryID == en.ID && (target.JobID == "" || j.ID == target.JobID) && j.Generation == en.Generation {
			job = j
			break
		}
	}
	if target.JobID != "" && job.ID == "" {
		return capture, nil, model.ErrVersionChanged
	}
	if target.JobID == "" {
		target.JobID = job.ID
	}
	baseID, localID, draftID := en.LocalCheckpoint, en.Local, model.BlobID("")
	var remote model.Snapshot
	if job.ID != "" {
		baseID = job.BaseLocal
		localID = job.Local
		if en.Kind == model.KindDocx && job.BaseRemote != "" {
			baseSnapshot, view, proofErr := e.loadDoc(ctx, job.BaseRemote)
			if proofErr != nil {
				return capture, nil, proofErr
			}
			sideRaw, proofErr := e.read(ctx, baseSnapshot.BlockMap)
			if proofErr != nil {
				return capture, nil, proofErr
			}
			var side model.DocSidecar
			if json.Unmarshal(sideRaw, &side) != nil {
				return capture, nil, store.ErrIntegrity
			}
			storedBlocks, _ := json.Marshal(side.Blocks)
			observedBlocks, _ := json.Marshal(view.Blocks)
			if !bytes.Equal(storedBlocks, observedBlocks) {
				return capture, nil, store.ErrIntegrity
			}
		}
	}
	conflicts, err := e.store.Conflicts(ctx)
	if err != nil {
		return capture, nil, err
	}
	var conflict model.Conflict
	for _, c := range conflicts {
		if !c.Resolved && c.EntryID == en.ID && c.Generation == en.Generation && (target.ConflictID == "" || c.ID == target.ConflictID) {
			conflict = c
			target.ConflictID = c.ID
			baseID = c.Base
			localID = c.Local
			draftID = c.Draft
			break
		}
	}
	if target.ConflictID != "" && conflict.ID == "" {
		return capture, nil, model.ErrVersionChanged
	}
	target, err = e.canonicalAICycle(ctx, target, job)
	if err != nil {
		return capture, nil, err
	}
	var failure model.OnlineFailure
	if job.ID != "" {
		j, er := e.store.Journal(ctx, job.ID)
		if er != nil {
			return capture, nil, er
		}
		if j.Online != nil && j.Online.Last != nil {
			failure = *j.Online.Last
		}
		if failure.Cause == "" {
			failure.Cause = j.ErrorCode
		}
		if failure.Cause == "" && j.Job.State == model.StatusConflict {
			failure.Cause = "conflict"
		}
		if j.Job.State == model.StatusAwaitingVerification {
			failure.Outcome = "dispatched_unconfirmed"
		}
		if failure.Outcome == "" || failure.Outcome == "unknown" {
			proven, er := e.store.AIJobNotDispatched(ctx, job.ID)
			if er != nil {
				return capture, nil, er
			}
			if proven {
				failure.Outcome = "not_dispatched"
			}
		}
	}
	if conflict.ID != "" {
		failure.Cause = "conflict"
	}
	if job.ID != "" {
		if err = e.bindCurrentAIJob(ctx, &job); err != nil {
			return capture, nil, err
		}
	}
	ref, planErr := e.currentPlanBundle(ctx, job, settings.UseLearnedRules)
	if planErr != nil {
		return capture, nil, planErr
	}
	if ref.ID == "" {
		ref, err = e.installStartupAIBundle(ctx)
		if err != nil {
			return capture, nil, err
		}
	}
	ctx = withAIBundle(ctx, ref)
	remoteFresh := false
	cloudErr := e.check(ctx)
	if en.Token != "" && cloudErr == nil {
		if model.IsMarkdownFile(en) {
			remote, cloudErr = e.observeFile(ctx, en.Token)
		} else {
			remote, _, cloudErr = e.fetchEntryDoc(ctx, en)
		}
		remoteFresh = cloudErr == nil
	}
	if cloudErr != nil {
		failure = online.Capture(ctx, cloudErr, "update", "document_read", failure.Outcome, e.now())
	}
	if remote.ID == "" && en.RemoteCheckpoint != "" {
		remote, err = e.store.Snapshot(ctx, en.RemoteCheckpoint)
		if err != nil {
			return capture, nil, err
		}
	}
	remoteID := remote.ContentBlob()
	if remoteID == "" && conflict.Remote != "" {
		remoteID = conflict.Remote
	}
	bodies := map[string][]byte{}
	for ref, id := range map[string]model.BlobID{"base": baseID, "local": localID, "remote": remoteID} {
		if id == "" {
			continue
		}
		body, complete, er := e.readMergeBody(ctx, id)
		if er != nil {
			return capture, nil, er
		}
		if !complete {
			return capture, nil, ai.ErrContextLimit
		}
		bodyHash := sha256.Sum256(body)
		if hex.EncodeToString(bodyHash[:]) != string(id) {
			return capture, nil, store.ErrIntegrity
		}
		bodies[ref] = body
	}
	draftEdited := conflict.DraftEdited || draftID != "" && draftID != localID
	if draftEdited {
		body, er := e.read(ctx, draftID)
		if er != nil {
			return capture, nil, er
		}
		bodies["draft"] = body
	}
	if ref.ID == "" {
		ref, err = e.installStartupAIBundle(ctx)
		if err != nil {
			return capture, nil, err
		}
	}
	if _, err = e.codecForBundle(ctx, ref); err != nil {
		return capture, nil, err
	}
	preCreate := false
	if en.Kind == model.KindDocx && en.Token == "" && en.RemoteCheckpoint == "" && job.ID != "" {
		journal, er := e.store.Journal(ctx, job.ID)
		if er != nil {
			return capture, nil, er
		}
		_, createErr := e.store.CreateForJob(ctx, job.ID)
		preCreate = errors.Is(createErr, store.ErrNotFound) && journal.Job.Plan == "" && len(journal.Operations) == 0 && failure.Outcome != "dispatched_unconfirmed"
	}
	expected := model.AIExpected{Target: target, Generation: en.Generation, IdentityDigest: scope.IdentityHash, DraftHash: string(draftID), DraftEdited: draftEdited, RemoteRevision: remote.ConflictVersion(), Bundle: ref, PolicyRevision: settings.PolicyRevision}
	input, _ := json.Marshal([]any{expected, baseID, localID, remoteID, remote.XML, failure.Cause, failure.Outcome, failure.APICode, preCreate})
	sum := sha256.Sum256(input)
	expected.InputHash = hex.EncodeToString(sum[:])
	protected := []string{en.Token}
	if remote.BlockMap != "" {
		raw, er := e.read(ctx, remote.BlockMap)
		if er != nil {
			return capture, nil, er
		}
		var side model.DocSidecar
		if json.Unmarshal(raw, &side) != nil {
			return capture, nil, store.ErrIntegrity
		}
		protected = append(protected, side.SourceURL)
		for _, asset := range side.Assets {
			protected = append(protected, asset.Token)
		}
	}
	capture, mapping, err = ai.BuildContext(expected, bodies, protected, settings.Budgets.ContextBytes)
	if err != nil {
		return capture, nil, err
	}
	capture.RemoteSnapshot = remote.ID
	capture.PreCreate = preCreate
	capture.Kind = en.Kind
	capture.ResourceHash = model.AIResourceHash(scope.IdentityHash, en.Kind, en.Token)
	capture.Status = en.Status
	capture.Failure = failure
	capture.RemoteFresh = remoteFresh
	capture.DraftEdited = draftEdited
	if settings.UseLearnedRules && settings.Mode == "auto" {
		rules, er := e.store.AIRules(ctx)
		if er != nil {
			return capture, nil, er
		}
		for _, r := range rules {
			if !r.Quarantined && r.Rule.Kind == "recovery" && r.Rule.MountID == en.MountID && r.Rule.EntryID == en.ID && r.Rule.Context == failure.Cause {
				if e.deps.AIAllowedRules != nil && e.deps.AIAllowedRules(ctx, []string{r.Rule.ID}) != nil {
					continue
				}
				capture.Recipes = append(capture.Recipes, r.Rule.Actions...)
				for range r.Rule.Actions {
					capture.RecipeIDs = append(capture.RecipeIDs, r.Rule.ID)
				}
			}
		}
	}

	latest, err := e.store.Entry(ctx, en.ID)
	if err != nil {
		return capture, nil, err
	}
	if latest.Generation != en.Generation || latest.Local != en.Local || latest.Token != en.Token || latest.Kind != en.Kind {
		return capture, nil, model.ErrGenerationChanged
	}
	if err = e.store.PinAIBundle(ctx, "capture:"+expected.InputHash, ref); err != nil {
		return capture, nil, err
	}
	return capture, mapping, nil
}
func (e *Engine) CaptureAI(ctx context.Context, target model.AITarget) (model.AICapture, error) {
	c, _, err := e.captureAI(ctx, target)
	if errors.Is(err, ai.ErrContextLimit) {
		return c, model.ErrUnsupportedContent
	}
	return c, err
}
