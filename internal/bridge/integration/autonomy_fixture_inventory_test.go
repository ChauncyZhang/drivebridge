package integration

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// This checks the complete controlled corpus independently of the book of
// scenario assertions. Formal model and native acceptance use that separate
// production-budget evidence and the approved AutonomyManifest.
func TestAutonomyFrozenFixtureInventory(t *testing.T) {
	const root = "testdata/ai-autonomy"
	type bucket struct {
		index string
		count int
	}
	buckets := []bucket{
		{"merge", 30}, {"format", 25}, {"recovery", 20}, {"rules", 20},
		{"concurrency-restart", 15}, {"injection-invalid", 10}, {"discovery-wake", 20}, {"maintenance-observability", 20},
	}
	known := map[string]string{}
	for _, bucket := range buckets {
		t.Run(bucket.index, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join(root, bucket.index+"-sha256.json"))
			require.NoError(t, err)
			var indexed map[string]string
			require.NoError(t, json.Unmarshal(raw, &indexed))
			require.Len(t, indexed, bucket.count)
			for name, hash := range indexed {
				require.Equal(t, filepath.Base(name), name)
				require.True(t, strings.HasPrefix(name, bucket.index+"-") && strings.HasSuffix(name, ".json"), name)
				require.NotContains(t, known, name, "duplicate corpus file")
				file := filepath.Join(root, "fixtures", name)
				info, err := os.Lstat(file)
				require.NoError(t, err)
				require.True(t, info.Mode().IsRegular())
				payload, err := os.ReadFile(file)
				require.NoError(t, err)
				sum := sha256.Sum256(payload)
				require.Equal(t, hash, hex.EncodeToString(sum[:]), name)
				var source struct {
					ID string `json:"case_id"`
				}
				require.NoError(t, json.Unmarshal(payload, &source))
				require.Equal(t, strings.TrimSuffix(name, ".json"), source.ID)
				known[name] = hash
			}
		})
	}
	require.Len(t, known, 160)
	entries, err := os.ReadDir(filepath.Join(root, "fixtures"))
	require.NoError(t, err)
	require.Len(t, entries, 160)
	for _, entry := range entries {
		require.Contains(t, known, entry.Name(), "fixture is not bound to a frozen bucket")
	}
}
