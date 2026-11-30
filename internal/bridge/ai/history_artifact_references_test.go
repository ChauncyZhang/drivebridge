package ai

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/stretchr/testify/require"
)

func TestHistoryArtifactProjectionRecognizesMetadataResourceIdentity(t *testing.T) {
	account := RepositoryAccount{ProfileID: model.ProfileID(uuid.NewString()), IdentityHash: strings.Repeat("a", 64)}
	for _, example := range []struct {
		name, kind, domain string
	}{
		{"directory", "directory_entry", ""}, {"namespace", "namespace_op", "namespace"}, {"binary", "file_entry", "binary"},
	} {
		t.Run(example.name, func(t *testing.T) {
			target := model.AITarget{Type: example.kind, ProfileID: account.ProfileID, EntryID: model.EntryID(uuid.NewString()), MountID: model.MountID(uuid.NewString())}
			if example.kind == "namespace_op" {
				target.NamespaceID = uuid.NewString()
			}
			bundle := strings.Repeat("b", 64)
			expected := model.AIExpected{Target: target, IdentityDigest: strings.Repeat("c", 64), Bundle: model.AIBundleRef{ID: bundle, CodecVersion: 1, ProjectionVersion: 2}}
			source := uuid.NewString()
			task := Task{Capture: &model.AICapture{Expected: expected, RecoveryDomain: example.domain}}
			refs := map[model.HistoryArtifactReference]bool{}
			collectTaskHistoryArtifacts(refs, task, target, source, account)
			want := model.HistoryArtifactReference{MountID: target.MountID, EntryID: target.EntryID, BlobID: model.BlobID(bundle), Role: model.HistoryArtifactBundle, Source: source}
			require.Equal(t, map[model.HistoryArtifactReference]bool{want: true}, refs)
			wrong := account
			wrong.ProfileID = model.ProfileID(uuid.NewString())
			refs = map[model.HistoryArtifactReference]bool{}
			collectTaskHistoryArtifacts(refs, task, target, source, wrong)
			require.Empty(t, refs, "a resource digest cannot establish account membership")
		})
	}
}
