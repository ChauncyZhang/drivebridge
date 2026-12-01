package history_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/history"
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/stretchr/testify/require"
)

const maintenanceBlockGit = "DRIVEBRIDGE_TEST_MAINTENANCE_BLOCK_GIT"
const maintenanceBlockDir = "DRIVEBRIDGE_TEST_MAINTENANCE_BLOCK_DIR"
const maintenanceBlockOID = "DRIVEBRIDGE_TEST_MAINTENANCE_BLOCK_OID"

// The real Git transport reaches a process barrier at the selected body read.
// Other Git commands, including startup and source metadata, run normally.
func init() {
	binary := os.Getenv(maintenanceBlockGit)
	args := os.Args[1:]
	if binary == "" || len(args) < 1 || (args[0] != "--version" && args[0] != "--no-pager") {
		return
	}
	if log := os.Getenv("DRIVEBRIDGE_TEST_HISTORY_INDEX_COMMANDS"); log != "" && len(args) >= 2 {
		line := ""
		if slices.Equal(args[len(args)-2:], []string{"cat-file", "--batch"}) {
			line = "batch\n"
		} else if len(args) >= 3 && args[len(args)-3] == "cat-file" && args[len(args)-2] == "blob" &&
			strings.HasSuffix(args[len(args)-1], ":last-event.json") {
			line = "single\n"
		}
		if line != "" {
			f, err := os.OpenFile(log, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(2)
			}
			_, err = f.WriteString(line)
			err = errors.Join(err, f.Close())
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(2)
			}
		}
	}
	target := []string{"cat-file", "blob", os.Getenv(maintenanceBlockOID)}
	if target[2] == "fsck" {
		target = []string{"fsck", "--no-reflogs", "--full", "--no-dangling"}
	}
	if len(args) >= len(target) && slices.Equal(args[len(args)-len(target):], target) {
		dir := os.Getenv(maintenanceBlockDir)
		if err := os.WriteFile(filepath.Join(dir, "entered"), []byte("body read reached"), 0600); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		for deadline := time.Now().Add(25 * time.Second); ; {
			_, err := os.Stat(filepath.Join(dir, "release"))
			if err == nil {
				break
			}
			if !os.IsNotExist(err) || time.Now().After(deadline) {
				fmt.Fprintln(os.Stderr, "maintenance transport barrier timed out")
				os.Exit(2)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	cmd := platform.BackgroundCommand(context.Background(), binary, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			os.Exit(exit.ExitCode())
		}
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	os.Exit(0)
}

func TestMaintenanceTransferLeavesOriginalReadAndArchiveAvailable(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	s, opt, entry := fixture(t)
	payload := strings.Repeat("maintained while archiving\n", 6500)
	for _, text := range []string{"old draft", payload} {
		_, _, err := s.Stage(ctx, entry.ID, nil, strings.NewReader(text))
		require.NoError(t, err)
	}
	original, err := history.Open(ctx, opt)
	require.NoError(t, err)
	_, err = original.Ingest(ctx, s)
	require.NoError(t, err)
	page, err := original.List(ctx, history.Query{Kind: "local_saved"})
	require.NoError(t, err)
	require.Len(t, page.Versions, 2)
	selected := page.Versions[0]
	source, acknowledged, err := s.HistoryCursor(ctx)
	require.NoError(t, err)
	policy := history.RetentionPolicy{Now: time.Now().Add(60 * 24 * time.Hour), MinimumVersions: 1,
		Acknowledged: map[string]uint64{source: acknowledged}}
	binary := opt.GitExecutable
	if binary == "" {
		binary, err = exec.LookPath("git")
		require.NoError(t, err)
	}
	block, err := os.Executable()
	require.NoError(t, err)
	gate := t.TempDir()
	t.Setenv(maintenanceBlockGit, binary)
	t.Setenv(maintenanceBlockDir, gate)
	t.Setenv(maintenanceBlockOID, selected.Bodies["local"].OID)
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	blockedOpt := opt
	blockedOpt.GitExecutable = block
	maintenance, err := history.Open(ctx, blockedOpt)
	require.NoError(t, err)
	job, err := maintenance.StartMaintenance(ctx, policy)
	require.NoError(t, err)
	budget := history.MaintenanceBudget{MaxVersions: 1, MaxBytes: 32 << 10}
	chunkCtx, cancelChunk := context.WithCancel(ctx)
	defer cancelChunk()
	transfer := make(chan error, 1)
	go func() {
		_, err := maintenance.StepMaintenance(chunkCtx, job, budget)
		transfer <- err
	}()
	require.Eventually(t, func() bool {
		_, err := os.Stat(filepath.Join(gate, "entered"))
		return err == nil
	}, 12*time.Second, 10*time.Millisecond)
	read, err := original.Read(ctx, selected.ID, "local")
	require.NoError(t, err)
	require.Equal(t, payload, string(read))
	_, _, err = s.Stage(ctx, entry.ID, nil, strings.NewReader("new during suspended candidate Git stream"))
	require.NoError(t, err)
	archived, err := original.Ingest(ctx, s)
	require.NoError(t, err)
	require.Positive(t, archived.Archived)
	page, err = original.List(ctx, history.Query{Kind: "local_saved"})
	require.NoError(t, err)
	require.Len(t, page.Versions, 3)
	select {
	case err := <-transfer:
		t.Fatalf("candidate transport should still be blocked: %v", err)
	default:
	}
	cancelChunk()
	select {
	case err := <-transfer:
		require.Error(t, err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	reopened, err := history.Open(ctx, opt)
	require.NoError(t, err)
	paused, err := reopened.StartMaintenance(ctx, policy)
	require.NoError(t, err)
	require.Equal(t, job, paused)
	next, err := reopened.StepMaintenance(ctx, job, budget)
	require.NoError(t, err)
	require.Equal(t, budget.MaxBytes, next.CopiedBytesInVersion)
}

func TestMaintenancePublicationVerificationLeavesOriginalAvailable(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	s, opt, entry := fixture(t)
	for _, text := range []string{"old draft", "working draft"} {
		_, _, err := s.Stage(ctx, entry.ID, nil, strings.NewReader(text))
		require.NoError(t, err)
	}
	original, err := history.Open(ctx, opt)
	require.NoError(t, err)
	_, err = original.Ingest(ctx, s)
	require.NoError(t, err)
	versions, err := original.List(ctx, history.Query{Kind: "local_saved"})
	require.NoError(t, err)
	require.Len(t, versions.Versions, 2)
	source, acknowledged, err := s.HistoryCursor(ctx)
	require.NoError(t, err)
	policy := history.RetentionPolicy{Now: time.Now().Add(60 * 24 * time.Hour), MinimumVersions: 1,
		Acknowledged: map[string]uint64{source: acknowledged}}
	job, err := original.StartMaintenance(ctx, policy)
	require.NoError(t, err)
	budget := history.MaintenanceBudget{MaxVersions: 1, MaxBytes: 16 << 10}
	_, err = original.StepMaintenance(ctx, job, budget)
	require.NoError(t, err)
	ready, err := original.StepMaintenance(ctx, job, budget)
	require.NoError(t, err)
	require.Equal(t, "ready_to_verify", ready.Phase)

	binary := opt.GitExecutable
	if binary == "" {
		binary, err = exec.LookPath("git")
		require.NoError(t, err)
	}
	wrapper, err := os.Executable()
	require.NoError(t, err)
	gate := t.TempDir()
	t.Setenv(maintenanceBlockGit, binary)
	t.Setenv(maintenanceBlockDir, gate)
	t.Setenv(maintenanceBlockOID, "fsck")
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	checkedOpt := opt
	checkedOpt.GitExecutable = wrapper
	checker, err := history.Open(ctx, checkedOpt)
	require.NoError(t, err)
	snapshots := make(chan struct{}, 2)
	snapshot := func(context.Context) (history.RetentionPolicy, error) {
		snapshots <- struct{}{}
		return policy, nil
	}
	pub := make(chan error, 1)
	go func() {
		_, err := checker.PublishMaintenance(ctx, job, snapshot)
		pub <- err
	}()
	require.Eventually(t, func() bool {
		_, err := os.Stat(filepath.Join(gate, "entered"))
		return err == nil
	}, 12*time.Second, 10*time.Millisecond)
	body, err := original.Read(ctx, versions.Versions[1].ID, "local")
	require.NoError(t, err)
	require.Equal(t, "old draft", string(body))
	_, _, err = s.Stage(ctx, entry.ID, nil, strings.NewReader("archived while candidate is checked"))
	require.NoError(t, err)
	saved, err := original.Ingest(ctx, s)
	require.NoError(t, err)
	require.Positive(t, saved.Archived)
	require.NoError(t, os.WriteFile(filepath.Join(gate, "release"), nil, 0600))
	select {
	case err := <-pub:
		require.ErrorIs(t, err, history.ErrMaintenanceChanged)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	require.Empty(t, snapshots)
	body, err = original.Read(ctx, versions.Versions[1].ID, "local")
	require.NoError(t, err)
	require.Equal(t, "old draft", string(body))

	_, err = original.StepMaintenance(ctx, job, budget)
	require.NoError(t, err)
	ready, err = original.StepMaintenance(ctx, job, budget)
	require.NoError(t, err)
	require.Equal(t, "ready_to_verify", ready.Phase)
	require.Equal(t, 1, ready.TailVersions)
	published, err := original.PublishMaintenance(ctx, job, snapshot)
	require.NoError(t, err)
	require.Equal(t, job.CandidateEpoch, published.Epoch)
	require.Len(t, snapshots, 1)
	versions, err = original.List(ctx, history.Query{Kind: "local_saved"})
	require.NoError(t, err)
	require.Len(t, versions.Versions, 2)
	body, err = original.Read(ctx, versions.Versions[0].ID, "local")
	require.NoError(t, err)
	require.Equal(t, "archived while candidate is checked", string(body))
}
