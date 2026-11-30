package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDecodeWithPathsUsesSuppliedSnapshotWithoutReadingReplacement(t *testing.T) {
	p := testPaths(t)
	want := testConfig(p)
	raw, err := json.Marshal(want)
	require.NoError(t, err)
	got, err := DecodeWithPaths(p, raw)
	require.NoError(t, err)
	require.Equal(t, want, got)
	_, err = os.Stat(filepath.Dir(p.ConfigFile))
	require.True(t, os.IsNotExist(err), "decoding must not initialize original config/state")
	require.NoError(t, os.MkdirAll(filepath.Dir(p.ConfigFile), 0700))
	replacement := []byte(`{"schema_version":1,"broken":`)
	require.NoError(t, os.WriteFile(p.ConfigFile, replacement, 0600))
	got, err = DecodeWithPaths(p, raw)
	require.NoError(t, err)
	require.Equal(t, want, got, "the source hash and interpreted config must describe the same supplied bytes")
	_, err = LoadWithPaths(p)
	require.Error(t, err, "the independent current-file reader still observes the replacement")
	after, err := os.ReadFile(p.ConfigFile)
	require.NoError(t, err)
	require.Equal(t, replacement, after)
}

func TestDecodeWithPathsKeepsOriginalStrictSchemaAndPathValidation(t *testing.T) {
	p := testPaths(t)
	for _, raw := range []string{
		`{"schema_version":1,"unknown":true}`,
		`{"schema_version":1} {}`,
		`{"schema_version":1,"profiles":[{"id":"invalid"}]}`,
	} {
		_, err := DecodeWithPaths(p, []byte(raw))
		require.Error(t, err)
	}
	got, err := DecodeWithPaths(p, []byte(`{"schema_version":2,"future_field":true}`))
	require.ErrorIs(t, err, ErrUnknownSchema)
	require.Equal(t, 2, got.SchemaVersion)
	p.ConfigFile = "relative-config.json"
	_, err = DecodeWithPaths(p, []byte(`{"schema_version":1}`))
	require.Error(t, err)
}
