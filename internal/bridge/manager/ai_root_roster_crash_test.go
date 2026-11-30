package manager

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type aiRosterCrashCase struct {
	Domain, Phase string
	Candidate     AIRootCandidate
}
type aiRosterCrashContext struct {
	context.Context
	m     *Manager
	phase string
}

func (c *aiRosterCrashContext) Err() error {
	owners, _ := filepath.Glob(filepath.Join(c.m.aiRosterOwners(), "*.owner.json"))
	paths := c.m.aiRosterPaths()
	mirror, _ := filepath.Glob(filepath.Join(paths[1], "records", "*.json"))
	primary, _ := filepath.Glob(filepath.Join(paths[0], "records", "*.json"))
	if c.phase == "owner" && len(owners) > 0 && len(mirror) == 0 {
		os.Exit(87)
	}
	if c.phase == "mirror" && len(mirror) > 0 && len(primary) == 0 {
		os.Exit(88)
	}
	return c.Context.Err()
}
func TestAIRootRosterCrashHelper(t *testing.T) {
	file := os.Getenv("DRIVEBRIDGE_OWNED_AI_ROSTER_CASE")
	if file == "" {
		t.Skip("owned durable AI roster crash child")
	}
	raw, err := os.ReadFile(file)
	require.NoError(t, err)
	var f aiRosterCrashCase
	require.NoError(t, json.Unmarshal(raw, &f))
	m := &Manager{domain: f.Domain, options: Options{ConfigFile: f.Candidate.ConfigFile}}
	m.startLease = func(ctx context.Context) (func(), error) {
		return fixtureLease(ctx, filepath.Join(f.Domain, "test-admission.lock"), true)
	}
	ctx := &aiRosterCrashContext{Context: context.Background(), m: m, phase: f.Phase}
	_, err = m.scanAIRepositoryRoot(ctx, f.Candidate, 1)
	require.NoError(t, err)
	if f.Phase == "committed" {
		os.Exit(89)
	}
	t.Fatal("child missed original roster crash boundary")
}

func TestAIRootRosterResumesRealProcessCrashesWithoutLosingOriginalMember(t *testing.T) {
	for _, phase := range []string{"owner", "mirror", "committed"} {
		t.Run(phase, func(t *testing.T) {
			ctx := context.Background()
			m, candidate, _, _ := originalAIRosterFixture(t)
			before, err := os.ReadFile(filepath.Join(candidate.Root, "ai.db"))
			require.NoError(t, err)
			f := aiRosterCrashCase{Domain: m.domain, Phase: phase, Candidate: candidate}
			raw, err := json.Marshal(f)
			require.NoError(t, err)
			file := filepath.Join(t.TempDir(), "case.json")
			require.NoError(t, os.WriteFile(file, raw, 0600))
			executable, err := os.Executable()
			require.NoError(t, err)
			limited, cancel := context.WithTimeout(ctx, 20*time.Second)
			defer cancel()
			command := exec.CommandContext(limited, executable, "-test.run=^TestAIRootRosterCrashHelper$")
			command.Env = []string{"PATH=" + os.Getenv("PATH"), "TMPDIR=" + os.TempDir(), "DRIVEBRIDGE_OWNED_AI_ROSTER_CASE=" + file}
			out, err := command.CombinedOutput()
			var exit *exec.ExitError
			require.ErrorAs(t, err, &exit, "actual crash: %s", out)
			want := 87
			if phase == "mirror" {
				want = 88
			} else if phase == "committed" {
				want = 89
			}
			require.Equal(t, want, exit.ExitCode())
			roster, err := m.readAIRootRoster(ctx)
			require.NoError(t, err)
			require.Len(t, roster.Roots, 1)
			require.Equal(t, uint64(1), roster.Roots[0].Scan.Rows)
			request := roster.Roots[0].Scan.Request
			instance := roster.Instance
			sealed := finishOriginalAIRosterScan(t, m, candidate)
			require.Equal(t, request, sealed.Scan.Request)
			after, err := m.readAIRootRoster(ctx)
			require.NoError(t, err)
			require.Equal(t, instance, after.Instance)
			_, err = os.Stat(filepath.Join(m.domain, "ai-root-installation.json"))
			require.NoError(t, err, "early resume must publish independent no-fresh-catalogue witness")
			body, err := os.ReadFile(filepath.Join(candidate.Root, "ai.db"))
			require.NoError(t, err)
			require.Equal(t, before, body)
		})
	}
}
