package store

import (
	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/stretchr/testify/require"
	"strings"
	"testing"
)

func TestAISameByteDraftSaveRetainsExplicitIntent(t *testing.T) {
	s, _, _ := openTest(t)
	e, _ := stage(t, s, entry(t, s, "draft.md"), "local choice")
	id := model.ConflictID(uuid.NewString())
	c := model.Conflict{ID: id, EntryID: e.ID, Generation: e.Generation, Local: e.Local, Remote: e.Local, Draft: e.Local, Reason: "conflict"}
	require.NoError(t, s.SaveConflict(ctx, c))
	require.NoError(t, s.SaveDraft(ctx, id, strings.NewReader("local choice")))
	rows, err := s.Conflicts(ctx)
	require.Len(t, rows, 1)
	stored := rows[0]
	require.NoError(t, err)
	require.True(t, stored.DraftEdited)
	require.NoError(t, s.SaveConflict(ctx, c))
	rows, err = s.Conflicts(ctx)
	require.Len(t, rows, 1)
	stored = rows[0]
	require.NoError(t, err)
	require.True(t, stored.DraftEdited, "remote refresh cleared explicit draft intent")
}
