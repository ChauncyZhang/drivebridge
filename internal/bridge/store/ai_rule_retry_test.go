package store

import (
	"bytes"
	"github.com/rclone/rclone/internal/bridge/markdown"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
	"testing"
	"time"
)

func ruleRetryFixture(t *testing.T) (*Store, model.Entry, model.Job, model.AIBundleRef) {
	t.Helper()
	s, _, scope := openTest(t)
	en, err := s.EnsureEntry(ctx, "rule-old.md", model.KindDocx)
	require.NoError(t, err)
	en, j := stage(t, s, en, "value <mark>100</mark>\n")
	old, err := markdown.NewCodec(markdown.StartupRuleBundle())
	require.NoError(t, err)
	_, err = s.PutBlob(ctx, bytes.NewReader(old.Artifact()))
	require.NoError(t, err)
	require.NoError(t, s.PinAIBundle(ctx, "fixture-old", old.Ref()))
	require.NoError(t, s.BindAIJobBundle(ctx, j.ID, old.Ref()))
	_, _, err = s.Prepare(ctx, j.ID)
	require.NoError(t, err)
	require.NoError(t, s.PauseJob(ctx, j.ID, model.StatusBlocked, "unsupported_content"))
	b := old.Bundle()
	b.ID = ""
	rule := model.AILearnedRule{ID: "retry-fixture", Kind: "format", Version: 1, MountID: scope.MountID, NodeKind: "docx", Context: "paragraph", Source: "<mark>", Opcode: "unwrap_supported_inline_preserve_text"}
	b.Learned = append(b.Learned, rule)
	codec, err := markdown.NewCodec(b)
	require.NoError(t, err)
	_, err = s.PutBlob(ctx, bytes.NewReader(codec.Artifact()))
	require.NoError(t, err)
	require.NoError(t, s.PublishAIRules(ctx, model.AIBundleRef{}, []model.AIRuleRecord{{Rule: rule, Bundle: codec.Ref()}}))
	j, err = s.Job(ctx, j.ID)
	require.NoError(t, err)
	return s, en, j, codec.Ref()
}
func TestAIRuleRetryPreservesJobGenerationAndOriginalPin(t *testing.T) {
	s, en, j, to := ruleRetryFixture(t)
	defer s.Close()
	candidates, err := s.AIRuleRetryCandidates(ctx, 16)
	require.NoError(t, err)
	require.Len(t, candidates, 1)
	require.NoError(t, s.AcceptAIRuleRetry(ctx, candidates[0], []string{"presentation adapted"}))
	after, err := s.Job(ctx, j.ID)
	require.NoError(t, err)
	require.Equal(t, j.ID, after.ID)
	require.Equal(t, en.Generation, after.Generation)
	require.Equal(t, j.Local, after.Local)
	require.Equal(t, to, after.Bundle)
	require.Equal(t, model.StatusQueued, after.State)
	original, err := s.AIBundle(ctx, "job:"+string(j.ID))
	require.NoError(t, err)
	require.Equal(t, j.Bundle, original)
	again, err := s.AIRuleRetryCandidates(ctx, 16)
	require.NoError(t, err)
	require.Empty(t, again)
	resolutions, err := s.AIRuleResolutions(ctx)
	require.NoError(t, err)
	require.Empty(t, resolutions, "acceptance is not cloud confirmation")
}
func TestAIRuleRetryRejectsUnsafeJournalsAndStaleCandidates(t *testing.T) {
	for _, scenario := range []string{"plan", "operation_ids", "creation", "earlier_unknown", "conflict", "frozen", "cancel", "cooldown", "ai_origin", "quarantined", "new_save", "rejected"} {
		t.Run(scenario, func(t *testing.T) {
			s, en, j, _ := ruleRetryFixture(t)
			defer s.Close()
			c, err := s.AIRuleRetryCandidates(ctx, 16)
			require.NoError(t, err)
			require.Len(t, c, 1)
			require.NoError(t, s.update(ctx, func(tx *bolt.Tx) error {
				r, err := jobTx(tx, j.ID)
				if err != nil {
					return err
				}
				switch scenario {
				case "operation_ids":
					r.Job.OperationIDs = []string{"existing-operation-id"}
				case "plan":
					r.Job.Plan = j.Local
				case "creation":
					return put(tx, "createops", "fixture", model.CreateOp{JobID: j.ID, EntryID: en.ID, State: "prepared"})
				case "earlier_unknown":
					return saveJob(tx, jobRecord{Job: model.Job{ID: "old-unknown", EntryID: en.ID, State: model.StatusBlocked}, ResumeState: model.StatusAwaitingVerification, Operations: []model.Operation{{ID: "unknown"}}})
				case "conflict":
					return put(tx, "conflicts", "fixture", model.Conflict{ID: "fixture", EntryID: en.ID, Generation: en.Generation})
				case "frozen":
					x, er := entryTx(tx, en.ID)
					if er != nil {
						return er
					}
					x.FrozenBy = "namespace"
					return saveEntry(tx, x)
				case "cancel":
					r.Online = &model.OnlineRecord{PausedReason: "cancel_user_stop"}
				case "cooldown":
					r.Online = &model.OnlineRecord{NotBefore: time.Now().Add(time.Hour)}
				case "ai_origin":
					r.ResolutionOrigin = "ai"
				case "quarantined":
					var rec model.AIRuleRecord
					if er := get(tx, "ai_rules", "retry-fixture", &rec); er != nil {
						return er
					}
					rec.Quarantined = true
					return put(tx, "ai_rules", rec.Rule.ID, rec)
				}
				return saveJob(tx, r)
			}))
			if scenario == "new_save" {
				_, _, err = s.Stage(ctx, en.ID, nil, bytes.NewBufferString("new user content\n"))
				require.NoError(t, err)
			}
			if scenario == "rejected" {
				require.NoError(t, s.RejectAIRuleRetry(ctx, c[0], "unsupported_result"))
			} else {
				require.Error(t, s.AcceptAIRuleRetry(ctx, c[0], nil))
			}
			again, err := s.AIRuleRetryCandidates(ctx, 16)
			require.NoError(t, err)
			require.Empty(t, again)
		})
	}
}

func TestAIRuleProofSurvivesCompletedJobPruning(t *testing.T) {
	s, en, j, _ := ruleRetryFixture(t)
	defer s.Close()
	c, err := s.AIRuleRetryCandidates(ctx, 16)
	require.NoError(t, err)
	require.NoError(t, s.AcceptAIRuleRetry(ctx, c[0], nil))
	require.NoError(t, s.update(ctx, func(tx *bolt.Tx) error {
		r, er := jobTx(tx, j.ID)
		if er != nil {
			return er
		}
		r.Job.State = model.StatusSynced
		r.ConfirmedSnapshot = "independent-confirmed-snapshot"
		return saveJob(tx, r)
	}))
	before, err := s.AIRuleResolutions(ctx)
	require.NoError(t, err)
	require.Len(t, before, 1)
	require.NoError(t, s.update(ctx, func(tx *bolt.Tx) error { return tx.Bucket([]byte("jobs")).Delete([]byte(j.ID)) }))
	after, err := s.AIRuleResolutions(ctx)
	require.NoError(t, err)
	require.Equal(t, before, after, "persist F3 proof before job eviction")
	pending, err := s.EnsureEntry(ctx, "later-waiter.md", model.KindDocx)
	require.NoError(t, err)
	_, next := stage(t, s, pending, "next <mark>200</mark>\n")
	require.NoError(t, s.BindAIJobBundle(ctx, next.ID, j.Bundle))
	_, _, err = s.Prepare(ctx, next.ID)
	require.NoError(t, err)
	require.NoError(t, s.PauseJob(ctx, next.ID, model.StatusBlocked, "unsupported_content"))
	c, err = s.AIRuleRetryCandidates(ctx, 16)
	require.NoError(t, err)
	require.Len(t, c, 1)
	require.NoError(t, s.AcceptAIRuleRetry(ctx, c[0], nil))
	jobs, err := s.AIRuleRetryAdmissions(ctx)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	require.Equal(t, next.ID, jobs[0].ID)
	_ = en
}
func TestMissingUnconfirmedRuleJobDoesNotBecomeSuccessful(t *testing.T) {
	s, _, j, _ := ruleRetryFixture(t)
	defer s.Close()
	c, err := s.AIRuleRetryCandidates(ctx, 16)
	require.NoError(t, err)
	require.NoError(t, s.AcceptAIRuleRetry(ctx, c[0], nil))
	require.NoError(t, s.update(ctx, func(tx *bolt.Tx) error { return tx.Bucket([]byte("jobs")).Delete([]byte(j.ID)) }))
	proof, err := s.AIRuleResolutions(ctx)
	require.NoError(t, err)
	require.Empty(t, proof)
	jobs, err := s.AIRuleRetryAdmissions(ctx)
	require.NoError(t, err)
	require.Empty(t, jobs)
}
