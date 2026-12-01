package manager

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/markdown"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
)

// This exercises the actual authenticated receipt route and accepted Store
// record. It establishes no cloud/F3 proof; the sync integration suite does.
func TestAIApplyReceiptPortRequiresCurrentAccountOwnership(t *testing.T) {
	for _, scenario := range []string{"valid", "wrong_profile", "wrong_identity", "bad_request_id", "missing_request"} {
		t.Run(scenario, func(t *testing.T) {
			m, mount, _, stop := fixture(t, nil)
			defer stop()
			ctx := context.Background()
			stores := make(chan *store.Store, 1)
			factory := m.factory
			m.factory = func(ctx context.Context, spec mountSpec) (*workerServices, error) {
				s, err := factory(ctx, spec)
				if err == nil {
					stores <- s.store
				}
				return s, err
			}
			if _, err := m.Start(ctx, mount, true); err != nil {
				t.Fatal(err)
			}
			s := <-stores
			en, err := s.EnsureEntry(ctx, "controlled-receipt.md", model.KindDocx)
			if err != nil {
				t.Fatal(err)
			}
			en, job, err := s.Stage(ctx, en.ID, nil, strings.NewReader("controlled original\n"))
			if err != nil {
				t.Fatal(err)
			}
			codec, err := markdown.NewCodec(markdown.StartupRuleBundle())
			if err != nil {
				t.Fatal(err)
			}
			if _, err = s.PutBlob(ctx, bytes.NewReader(codec.Artifact())); err != nil {
				t.Fatal(err)
			}
			if err = s.EnsureAIUpgradeBackup(ctx); err != nil {
				t.Fatal(err)
			}
			candidate, err := s.PutBlob(ctx, strings.NewReader("controlled candidate\n"))
			if err != nil {
				t.Fatal(err)
			}
			scope, err := s.Scope(ctx)
			if err != nil {
				t.Fatal(err)
			}
			expected := model.AIExpected{Target: model.AITarget{Type: "file_entry", MountID: mount, ProfileID: scope.ProfileID, EntryID: en.ID, JobID: job.ID}, Generation: en.Generation, IdentityDigest: scope.IdentityHash, InputHash: strings.Repeat("a", 64), Bundle: codec.Ref(), PolicyRevision: 1}
			v := model.AIValidation{ID: uuid.NewString(), Valid: true, Expected: expected, Desired: candidate, CandidateHash: string(candidate), Phase: "pre_create", ExpiresAt: time.Now().Add(time.Minute)}
			if err = s.SaveAIValidation(ctx, v); err != nil {
				t.Fatal(err)
			}
			if err = s.SetAIPolicy(ctx, 1, true); err != nil {
				t.Fatal(err)
			}
			r := model.AIApplyRequest{RequestID: uuid.NewString(), ValidationID: v.ID, CandidateHash: v.CandidateHash, Expected: expected}
			receipt, err := s.StageAI(ctx, model.AIStageRequest{Apply: r, Bundle: expected.Bundle})
			if err != nil {
				t.Fatal(err)
			}
			id := r.RequestID
			if scenario == "wrong_profile" || scenario == "wrong_identity" {
				core, err := m.LoadConfig(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if scenario == "wrong_profile" {
					core.Profiles[0].ID = model.ProfileID(uuid.NewString())
					core.Remotes[0].ProfileID = core.Profiles[0].ID
				} else {
					core.Profiles[0].IdentityHash = strings.Repeat("b", 64)
				}
				if err = config.Save(m.options.ConfigFile, core); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "bad_request_id" {
				id = "invalid"
			}
			if scenario == "missing_request" {
				id = uuid.NewString()
			}
			out, err := m.ReceiptAI(ctx, mount, id)
			if scenario == "valid" {
				if err != nil || out != receipt {
					t.Fatal("original accepted receipt unavailable", err)
				}
			} else if err == nil {
				t.Fatal("foreign or malformed original receipt accepted", scenario)
			}
		})
	}
}
