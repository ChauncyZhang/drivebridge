package store

import (
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
	"testing"
)

func TestAINotDispatchedProofRequiresWholeEntryJournal(t *testing.T) {
	for _, scenario := range []string{"preflight", "conflict", "plan", "creation", "earlier_unknown"} {
		t.Run(scenario, func(t *testing.T) {
			s, _, _ := openTest(t)
			defer s.Close()
			en, job := stage(t, s, entry(t, s, "test.md"), "test body")
			_, _, err := s.Prepare(ctx, job.ID)
			require.NoError(t, err)
			switch scenario {
			case "conflict":
				require.NoError(t, s.SaveConflict(ctx, model.Conflict{EntryID: en.ID, Generation: en.Generation, Base: job.Local, Local: job.Local, Remote: job.Local, Draft: job.Local, Reason: "content"}))
			case "plan":
				require.NoError(t, s.RecordPlan(ctx, job.ID, nil, job.Local))
			case "creation":
				_, err = s.PrepareCreate(ctx, job.ID, "parent", "test")
				require.NoError(t, err)
			case "earlier_unknown":
				require.NoError(t, s.update(ctx, func(tx *bolt.Tx) error {
					old := jobRecord{Job: model.Job{ID: "older-unknown-job", EntryID: en.ID, Generation: en.Generation - 1, State: model.StatusBlocked}, ResumeState: model.StatusAwaitingVerification, Operations: []model.Operation{{ID: "unknown-op"}}}
					return saveJob(tx, old)
				}))
			}
			if scenario != "conflict" {
				require.NoError(t, s.PauseJob(ctx, job.ID, model.StatusBlocked, "unsupported_content"))
			}
			proven, err := s.AIJobNotDispatched(ctx, job.ID)
			require.NoError(t, err)
			require.Equal(t, scenario == "preflight" || scenario == "conflict", proven)
		})
	}
}
