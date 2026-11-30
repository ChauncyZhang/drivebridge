package history_test

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/history"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
	"github.com/stretchr/testify/require"
)

func TestAIValidationDraftSurvivesRealArchiveCompactionCleanAndRestart(t *testing.T) {
	ctx := context.Background()
	initial, options, _ := fixture(t)
	scope, err := initial.Scope(ctx)
	require.NoError(t, err)
	root := filepath.Join(filepath.Dir(options.Dir), "protected-store")
	s, err := store.OpenProtected(ctx, root, scope, options.ProtectionDomain, store.Options{})
	require.NoError(t, err)
	defer s.Close()
	en, err := s.EnsureEntry(ctx, "original-draft.md", model.KindFile)
	require.NoError(t, err)
	c := model.Conflict{ID: model.ConflictID(uuid.NewString()), EntryID: en.ID, Generation: en.Generation, Reason: "same_block"}
	require.NoError(t, s.SaveConflict(ctx, c))
	require.NoError(t, s.SaveDraft(ctx, c.ID, strings.NewReader("original user draft")))
	rows, err := s.Conflicts(ctx)
	require.NoError(t, err)
	original := rows[0].Draft
	events, err := s.HistoryEvents(ctx, 0, 100)
	require.NoError(t, err)
	var originalVersion string
	for _, event := range events {
		if event.Bodies["draft"] == original {
			originalVersion = event.ID
		}
	}
	require.NotEmpty(t, originalVersion)
	artifact, err := s.PutBlob(ctx, strings.NewReader("immutable codec artifact"))
	require.NoError(t, err)
	desired, err := s.PutBlob(ctx, strings.NewReader("AI candidate"))
	require.NoError(t, err)
	require.NoError(t, s.EnsureAIUpgradeBackup(ctx))
	v := model.AIValidation{ID: uuid.NewString(), Valid: true, Desired: desired, CandidateHash: string(desired), Expected: model.AIExpected{Target: model.AITarget{EntryID: en.ID}, DraftEdited: true, DraftHash: string(original), Bundle: model.AIBundleRef{ID: string(artifact), CodecVersion: 1, ProjectionVersion: 2}}, ExpiresAt: time.Now().Add(500 * 24 * time.Hour)}
	require.NoError(t, s.SaveAIValidation(ctx, v))
	var unownedVersion string
	for i := 0; i < store.MinimumSnapshots+2; i++ {
		require.NoError(t, s.SaveDraft(ctx, c.ID, strings.NewReader(fmt.Sprintf("later draft %d", i))))
		if i == 0 {
			events, err := s.HistoryEvents(ctx, 0, 100)
			require.NoError(t, err)
			unownedVersion = events[len(events)-1].ID
		}
	}
	r, err := history.Open(ctx, options)
	require.NoError(t, err)
	_, err = r.Ingest(ctx, s)
	require.NoError(t, err)
	protection, err := s.HistoryProtection(ctx)
	require.NoError(t, err)
	protected := map[string]bool{}
	for _, id := range protection.Versions {
		protected[id] = true
	}
	require.True(t, protected[originalVersion])
	require.False(t, protected[unownedVersion])
	now := time.Now().Add(400 * 24 * time.Hour)
	result, err := r.Compact(ctx, history.RetentionPolicy{Now: now, Keep: store.SnapshotRetention, MinimumVersions: store.MinimumSnapshots, Protected: protected, Acknowledged: map[string]uint64{protection.Source: protection.Acknowledged}})
	require.NoError(t, err)
	require.Positive(t, result.Expired)
	_, err = r.Clean(ctx, now.Add(8*24*time.Hour))
	require.NoError(t, err)
	_, err = s.GC(ctx, store.GCOptions{Now: now})
	require.NoError(t, err)
	require.NoError(t, s.Validate(ctx))
	require.NoError(t, s.Close())
	reopened, err := store.OpenProtected(ctx, root, scope, options.ProtectionDomain, store.Options{})
	require.NoError(t, err)
	defer reopened.Close()
	require.NoError(t, reopened.Validate(ctx))
	archive, err := history.Open(ctx, options)
	require.NoError(t, err)
	body, err := archive.Read(ctx, originalVersion, "draft")
	require.NoError(t, err)
	require.Equal(t, "original user draft", string(body))
	_, err = archive.Read(ctx, unownedVersion, "draft")
	require.ErrorIs(t, err, history.ErrBodyUnavailable)
}

type archiveArtifactSource struct {
	history.Source
	byLocal map[model.BlobID]map[string]model.BlobID
}

func (s archiveArtifactSource) HistoryEvents(ctx context.Context, after uint64, limit int) ([]model.HistoryEvent, error) {
	events, err := s.Source.HistoryEvents(ctx, after, limit)
	for i := range events {
		event := &events[i]
		for role, id := range s.byLocal[event.Bodies["local"]] {
			event.Bodies[role] = id
		}
	}
	return events, err
}

func TestArchiveCompactionKeepsNewestExactAIArtifactVersion(t *testing.T) {
	ctx := context.Background()
	s, options, entry := fixture(t)
	const artifact = "original conversion bundle"
	id, err := s.PutBlob(ctx, strings.NewReader(artifact))
	require.NoError(t, err)
	roles := []string{model.HistoryArtifactBundle, model.HistoryArtifactBundle, model.HistoryArtifactDraft, ""}
	source := archiveArtifactSource{Source: s, byLocal: map[model.BlobID]map[string]model.BlobID{}}
	var local []model.BlobID
	for i, role := range roles {
		saved, _, err := s.Stage(ctx, entry.ID, nil, strings.NewReader(fmt.Sprintf("local saved version %d", i)))
		require.NoError(t, err)
		local = append(local, saved.Local)
		if role != "" {
			source.byLocal[saved.Local] = map[string]model.BlobID{role: id}
		}
	}
	r, err := history.Open(ctx, options)
	require.NoError(t, err)
	_, err = r.Ingest(ctx, source)
	require.NoError(t, err)
	page, err := r.List(ctx, history.Query{EntryID: entry.ID})
	require.NoError(t, err)
	ids := map[model.BlobID]string{}
	for _, version := range page.Versions {
		if blob := version.Event.Bodies["local"]; blob != "" {
			ids[blob] = version.ID
		}
	}
	require.Len(t, ids, len(local))
	owner, ack, err := s.HistoryCursor(ctx)
	require.NoError(t, err)
	ref := model.HistoryArtifactReference{MountID: entry.MountID, EntryID: entry.ID, BlobID: id, Role: model.HistoryArtifactBundle, Source: owner}
	now := time.Now().Add(60 * 24 * time.Hour)
	_, err = r.Compact(ctx, history.RetentionPolicy{Now: now, Keep: time.Hour, MinimumVersions: 1,
		Acknowledged: map[string]uint64{owner: ack}, AIArtifacts: map[model.HistoryArtifactReference]bool{ref: true}})
	require.NoError(t, err)
	body, err := r.Read(ctx, ids[local[1]], model.HistoryArtifactBundle)
	require.NoError(t, err)
	require.Equal(t, artifact, string(body))
	_, err = r.Version(ctx, ids[local[0]])
	require.ErrorIs(t, err, history.ErrBodyUnavailable, "a repeated bundle must not retain all older versions")
	_, err = r.Version(ctx, ids[local[2]])
	require.ErrorIs(t, err, history.ErrBodyUnavailable, "an identical blob in another role must not retain the version")
}
