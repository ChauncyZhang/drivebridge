package manager

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/auth"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/stretchr/testify/require"
)

func historicalConfigAuthRegistry(t *testing.T, m *Manager, files ...string) {
	t.Helper()
	id := uuid.NewString()
	identity := model.IdentityRecord{ID: id, AuthRef: "auth/identities/" + id + "/lark", VerifiedIdentity: model.VerifiedIdentity{Brand: "feishu", AppID: "original-app", UserOpenID: "original-account", IdentityHash: auth.IdentityHash("feishu", "original-app", "original-account")}}
	var refs []auth.Reference
	for _, file := range files {
		refs = append(refs, auth.Reference{ConfigID: hashPath(file), ConfigFile: file, ProfileID: model.ProfileID(uuid.NewString()), AuthRef: identity.AuthRef, IdentityHash: identity.IdentityHash})
	}
	raw, err := json.Marshal(struct {
		SchemaVersion int                    `json:"schema_version"`
		Identities    []model.IdentityRecord `json:"identities"`
		References    []auth.Reference       `json:"references"`
	}{1, []model.IdentityRecord{identity}, refs})
	require.NoError(t, err)
	dir := filepath.Join(m.domain, "auth")
	require.NoError(t, os.MkdirAll(dir, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "registry.json"), raw, 0600))
}

func TestHistoricalConfigsIncludeVerifiedReferenceWithoutAnyWorkerOwner(t *testing.T) {
	m, _, _, _ := fixture(t, nil)
	other, _, _, _ := fixture(t, nil)
	historicalConfigAuthRegistry(t, m, other.ConfigFile())
	files, err := m.installationConfigs(context.Background())
	require.NoError(t, err)
	require.ElementsMatch(t, []string{m.ConfigFile(), other.ConfigFile()}, files, "AI-only/login-only config cannot disappear merely because no mount worker ever started")
	_, err = os.Stat(filepath.Join(m.domain, "worker-state"))
	require.True(t, os.IsNotExist(err), "readonly discovery must not manufacture worker ownership")
}

func TestHistoricalConfigsRefuseDamagedVerifiedRegistry(t *testing.T) {
	m, _, _, _ := fixture(t, nil)
	historicalConfigAuthRegistry(t, m, m.ConfigFile())
	path := filepath.Join(m.domain, "auth", "registry.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"schema_version":1,"references":[`), 0600))
	_, err := m.installationConfigs(context.Background())
	require.Error(t, err, "an unreadable original account/config inventory is not an empty healthy set")
}

func TestHistoricalConfigsMissingVerifiedConfigCannotBecomeUnstartedEmpty(t *testing.T) {
	m, _, _, _ := fixture(t, nil)
	missing := filepath.Join(filepath.Dir(m.ConfigFile()), "missing-historical-config", "config.json")
	historicalConfigAuthRegistry(t, m, missing)
	_, err := m.installationConfigs(context.Background())
	require.Error(t, err, "a known historical config may contain an AI-only/probe root whose StateDir is no longer observable")
	_, err = os.Stat(filepath.Dir(missing))
	require.True(t, os.IsNotExist(err), "discovery must not replace missing original config state with new directories")
}

func TestHistoricalConfigsKeepUnresolvedEnrollmentAndUseOnlyOriginalPathEvidence(t *testing.T) {
	for _, provenance := range []string{"current", "original_worker", "unknown"} {
		t.Run(provenance, func(t *testing.T) {
			m, _, _, _ := fixture(t, nil)
			other, mount, _, _ := fixture(t, nil)
			historicalConfigAuthRegistry(t, m, m.ConfigFile())
			file := other.ConfigFile()
			if provenance == "current" {
				file = m.ConfigFile()
			} else if provenance == "original_worker" {
				spec, err := other.spec(context.Background(), mount)
				require.NoError(t, err)
				require.NoError(t, m.recordOwnership(ownershipFor(file, spec)))
			}
			path := filepath.Join(m.domain, "auth", "registry.json")
			raw, err := os.ReadFile(path)
			require.NoError(t, err)
			var fields map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(raw, &fields))
			id := uuid.NewString()
			fields["enrollments"], err = json.Marshal([]map[string]string{{"id": id, "config_id": hashPath(file), "profile_id": uuid.NewString(), "brand": "feishu", "auth_ref": "auth/enrollments/" + id + "/lark", "state": "unknown"}})
			require.NoError(t, err)
			raw, err = json.Marshal(fields)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(path, raw, 0600))
			files, err := m.installationConfigs(context.Background())
			if provenance == "unknown" {
				require.Error(t, err, "do not guess a historical config path from its hash or silently discard it")
			} else {
				require.NoError(t, err)
				require.Contains(t, files, file)
			}
			after, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, raw, after)
		})
	}
}

func TestHistoricalConfigsDoNotReacquireOnePhysicalConfigLockThroughCaseAlias(t *testing.T) {
	m, _, _, _ := fixture(t, nil)
	alias := filepath.Join(filepath.Dir(m.ConfigFile()), strings.ToUpper(filepath.Base(m.ConfigFile())))
	original, err := os.Stat(m.ConfigFile())
	require.NoError(t, err)
	aliased, err := os.Stat(alias)
	if os.IsNotExist(err) {
		t.Skip("actual case-insensitive filesystem required")
	}
	require.NoError(t, err)
	require.True(t, os.SameFile(original, aliased))
	historicalConfigAuthRegistry(t, m, alias)
	limited, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	called := false
	err = m.WithInstallationLease(limited, func() error { called = true; return nil })
	require.ErrorIs(t, err, ErrPending, "logical historical aliases need original source binding before local locks, rather than waiting twice on one inode")
	require.False(t, called)
	_, err = os.Stat(m.ConfigFile() + ".manager.lock")
	require.True(t, os.IsNotExist(err), "alias ambiguity must be detected before acquiring any config-local lock")
}

func TestHistoricalConfigsDoNotDropHardlinkAliasSourceProvenance(t *testing.T) {
	m, _, _, _ := fixture(t, nil)
	alias := filepath.Join(filepath.Dir(m.ConfigFile()), "original-hardlink-config.json")
	require.NoError(t, os.Link(m.ConfigFile(), alias))
	historicalConfigAuthRegistry(t, m, alias)
	path := filepath.Join(m.domain, "auth", "registry.json")
	before, err := os.ReadFile(path)
	require.NoError(t, err)
	_, err = m.installationConfigs(context.Background())
	require.ErrorIs(t, err, ErrPending, "one physical config is not permission to forget its other original AI root and quota")
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, before, after)
	_, err = os.Stat(m.ConfigFile() + ".manager.lock")
	require.True(t, os.IsNotExist(err))
}
