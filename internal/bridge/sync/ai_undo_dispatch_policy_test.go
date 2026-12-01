package syncer

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/stretchr/testify/require"
)

func TestAIUndoPolicyRevocationBeforeOrAfterOriginalDispatch(t *testing.T) {
	for _, mode := range []string{"before_plan", "after_plan_before_launch", "after_unconfirmed_dispatch"} {
		t.Run(mode, func(t *testing.T) {
			e, entry, apply, provider, settings := aiPlanFixture(t)
			defer e.store.Close()
			first, err := e.ApplyAIPlan(bg, apply)
			require.NoError(t, err)
			require.NoError(t, e.SyncEntry(bg, entry.ID))
			_, _, err = e.store.Stage(bg, entry.ID, nil, strings.NewReader("alpha local and remote\n\nbeta two\n\nnew user paragraph\n"))
			require.NoError(t, err)
			capture, err := e.CaptureAI(bg, model.AITarget{MountID: entry.MountID, EntryID: entry.ID})
			require.NoError(t, err)
			undo, err := e.UndoAIPlan(bg, model.AIUndoRequest{RequestID: uuid.NewString(),
				OriginalRequestID: first.RequestID, Expected: capture.Expected})
			require.NoError(t, err)
			require.Equal(t, "ai_undo", undo.Origin)
			before := provider.writes
			switch mode {
			case "before_plan":
				settings.Mode = "off"
			case "after_plan_before_launch":
				e.deps.AIAdmission = func(_ context.Context, fn func() error) error {
					err := fn()
					journal, loadErr := e.store.Journal(bg, undo.JobID)
					if loadErr != nil {
						return loadErr
					}
					if len(journal.Operations) > 0 {
						settings.Mode = "off"
					}
					return err
				}
			case "after_unconfirmed_dispatch":
				provider.loseResponse = true
				provider.applyHook = func() { provider.readErr = context.DeadlineExceeded }
				err = e.SyncEntry(bg, entry.ID)
				require.ErrorIs(t, err, model.ErrUnknownResult)
				journal, err := e.store.Journal(bg, undo.JobID)
				require.NoError(t, err)
				require.Len(t, journal.Operations, 1)
				require.Empty(t, journal.Results)
				require.Equal(t, before+1, provider.writes)
				require.Equal(t, model.StatusAwaitingVerification, journal.Job.State)
				settings.Mode = "off"
				provider.readErr = nil
				next := e.now().Add(6 * time.Minute)
				e.opt.Now = func() time.Time { return next }
				before++
			}
			err = e.SyncEntry(bg, entry.ID)
			require.Equal(t, before, provider.writes, "a closed AI policy cannot launch another provider write")
			require.ErrorIs(t, err, model.ErrVersionChanged)
			journal, err := e.store.Journal(bg, undo.JobID)
			require.NoError(t, err)
			if mode == "after_unconfirmed_dispatch" {
				require.Len(t, journal.Operations, 1)
				require.Len(t, journal.Results, 1, "the original provider operation may be read back while AI is off")
				_, err = e.CompletedAIRepair(bg, undo.RequestID)
				require.True(t, errors.Is(err, model.ErrAIJobBlocked) || errors.Is(err, model.ErrUnknownResult), "the partially completed undo needs the remaining authorized work")
			}
		})
	}
}
