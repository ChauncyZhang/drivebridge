package auth

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/stretchr/testify/require"
)

func TestReferenceInventoryReadsActualVerifiedBindingsWithoutCredentialAccess(t *testing.T) {
	s, _, f, id, root := fixture(t)
	enroll(t, s, f, id)
	login(t, s, f, id)
	ctx := context.Background()
	path := filepath.Join(root, "auth", "registry.json")
	before, err := os.ReadFile(path)
	require.NoError(t, err)
	// The snapshot is read-only and must not re-enter an outer lifecycle lease.
	release, err := s.coordinator.AcquireLifecycle(ctx)
	require.NoError(t, err)
	defer release()
	limited, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	got, err := ReadReferenceInventory(limited, root)
	require.NoError(t, err)
	require.True(t, got.Present)
	require.Equal(t, 1, got.SchemaVersion)
	require.Equal(t, key(string(before)), got.SHA256)
	require.Len(t, got.References, 1)
	require.Equal(t, id, got.References[0].ProfileID)
	require.Equal(t, s.options.ConfigFile, got.References[0].ConfigFile)
	require.Equal(t, s.configID, got.References[0].ConfigID)
	require.Equal(t, IdentityHash("feishu", "app", "user"), got.References[0].IdentityHash)
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, before, after)
	public, err := json.Marshal(got)
	require.NoError(t, err)
	for _, field := range []string{"auth_ref", "user_open_id", "app_id", "token", "auth_root"} {
		require.NotContains(t, string(public), `"`+field+`"`)
	}
}

func TestReferenceInventoryRetainsDisabledAndUnresolvedEnrollmentProvenance(t *testing.T) {
	s, _, f, id, root := fixture(t)
	enroll(t, s, f, id)
	login(t, s, f, id)
	r, err := s.readRegistry()
	require.NoError(t, err)
	r.Disabled = []string{r.References[0].AuthRef}
	other := filepath.Join(root, "old-config-without-worker.json")
	pendingID := uuid.NewString()
	profile := model.ProfileID(uuid.NewString())
	r.Enrollments = append(r.Enrollments, enrollment{ID: pendingID, ConfigID: key(other), ProfileID: profile, Brand: "feishu", AuthRef: "auth/enrollments/" + pendingID + "/lark", State: "unknown"})
	require.NoError(t, s.saveRegistry(r))
	got, err := ReadReferenceInventory(context.Background(), root)
	require.NoError(t, err)
	require.Len(t, got.References, 1)
	require.True(t, got.References[0].Disabled, "disabled credentials still own their historical state and quota")
	require.Len(t, got.Pending, 1)
	require.Equal(t, key(other), got.Pending[0].ConfigID)
	require.Equal(t, profile, got.Pending[0].ProfileID)
	require.Equal(t, "unknown", got.Pending[0].State)
	before := got.SHA256
	r.References = append(r.References, Reference{ConfigID: key(other), ConfigFile: other, ProfileID: model.ProfileID(uuid.NewString()), AuthRef: r.References[0].AuthRef, IdentityHash: r.References[0].IdentityHash})
	require.NoError(t, s.saveRegistry(r))
	changed, err := ReadReferenceInventory(context.Background(), root)
	require.NoError(t, err)
	require.NotEqual(t, before, changed.SHA256, "later bootstrap must bind the actual original reference generation")
	public, err := json.Marshal(changed)
	require.NoError(t, err)
	require.NotContains(t, string(public), "auth/enrollments/")
}

func TestReferenceInventoryMissingCanceledAndDamagedNeverFabricateVerifiedEmpty(t *testing.T) {
	root := privateTemp(t)
	got, err := ReadReferenceInventory(context.Background(), root)
	require.NoError(t, err)
	require.False(t, got.Present)
	require.Empty(t, got.SHA256)
	_, err = os.Stat(filepath.Join(root, "auth"))
	require.True(t, os.IsNotExist(err), "missing read must not create a registry or lock directory")
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = ReadReferenceInventory(canceled, root)
	require.ErrorIs(t, err, context.Canceled)
	for _, damage := range []string{"schema", "unknown_field", "identity_hash", "config_binding", "malformed", "trailing"} {
		t.Run(damage, func(t *testing.T) {
			s, _, f, id, root := fixture(t)
			enroll(t, s, f, id)
			login(t, s, f, id)
			r, err := s.readRegistry()
			require.NoError(t, err)
			switch damage {
			case "schema":
				r.SchemaVersion++
			case "identity_hash":
				r.Identities[0].IdentityHash = strings.Repeat("a", 64)
			case "config_binding":
				r.References[0].ConfigID = key("different-original-config")
			}
			raw, err := json.Marshal(r)
			require.NoError(t, err)
			switch damage {
			case "unknown_field":
				raw = append(raw[:len(raw)-1], []byte(`,"future_field":true}`)...)
			case "malformed":
				raw = []byte(`{"schema_version":`)
			case "trailing":
				raw = append(raw, []byte(` {}`)...)
			}
			path := filepath.Join(root, "auth", "registry.json")
			require.NoError(t, os.WriteFile(path, raw, 0600))
			failed, err := ReadReferenceInventory(context.Background(), root)
			require.Error(t, err)
			require.False(t, failed.Present)
			require.Empty(t, failed.References)
			after, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, raw, after)
		})
	}
}

func TestReferenceInventoryKeepsIdentityWithoutAnyRemainingConfigReference(t *testing.T) {
	s, _, f, id, root := fixture(t)
	enroll(t, s, f, id)
	login(t, s, f, id)
	r, err := s.readRegistry()
	require.NoError(t, err)
	identity := r.References[0].IdentityHash
	r.References = nil
	require.NoError(t, s.saveRegistry(r))
	got, err := ReadReferenceInventory(context.Background(), root)
	require.NoError(t, err)
	require.True(t, got.Present)
	require.Empty(t, got.References)
	require.Equal(t, []string{identity}, got.UnreferencedIdentityHashes, "lost config attribution is retained for later original-source reconciliation")
}

func TestReferenceInventoryNeedsNoAccessToOriginalCredentialDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix permission denial is required for this filesystem boundary")
	}
	if os.Geteuid() == 0 {
		t.Skip("credential-directory denial requires a non-root process")
	}
	s, _, f, id, root := fixture(t)
	enroll(t, s, f, id)
	login(t, s, f, id)
	r, err := s.readRegistry()
	require.NoError(t, err)
	credentialRoot := filepath.Join(root, filepath.FromSlash(r.References[0].AuthRef))
	require.NoError(t, os.MkdirAll(credentialRoot, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(credentialRoot, "owned-fixture-only"), []byte("fixture credential directory must not be read"), 0600))
	require.NoError(t, os.Chmod(credentialRoot, 0))
	defer os.Chmod(credentialRoot, 0700)
	_, err = os.ReadDir(credentialRoot)
	require.Error(t, err, "fixture must actually deny credential-directory access")
	got, err := ReadReferenceInventory(context.Background(), root)
	require.NoError(t, err)
	require.Len(t, got.References, 1)
}

func TestReferenceInventoryRejectsSpecialOversizeAndSymlinkMetadata(t *testing.T) {
	for _, kind := range []string{"directory", "oversize", "symlink"} {
		t.Run(kind, func(t *testing.T) {
			if kind == "symlink" && runtime.GOOS == "windows" {
				t.Skip("symlink creation needs a separately privileged Windows fixture")
			}
			root := privateTemp(t)
			dir := filepath.Join(root, "auth")
			require.NoError(t, os.MkdirAll(dir, 0700))
			path := filepath.Join(dir, "registry.json")
			switch kind {
			case "directory":
				require.NoError(t, os.Mkdir(path, 0700))
			case "oversize":
				f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0600)
				require.NoError(t, err)
				require.NoError(t, f.Truncate((32<<20)+1))
				require.NoError(t, f.Close())
			case "symlink":
				target := filepath.Join(root, "original-registry.json")
				require.NoError(t, os.WriteFile(target, []byte(`{"schema_version":1}`), 0600))
				require.NoError(t, os.Symlink(target, path))
			}
			got, err := ReadReferenceInventory(context.Background(), root)
			require.Error(t, err)
			require.False(t, got.Present)
			require.Empty(t, got.References)
		})
	}
}
