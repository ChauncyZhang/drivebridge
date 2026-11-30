package history

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
	"github.com/rclone/rclone/lib/diskusage"
	"github.com/stretchr/testify/require"
)

const scaleChildEnv = "DRIVEBRIDGE_HISTORY_SCALE_STEP_CHILD"

func scalePolicy(corpus scaleCorpus) RetentionPolicy {
	return RetentionPolicy{Now: time.Now().UTC(), Acknowledged: map[string]uint64{scaleSource: uint64(corpus.Versions)}}
}

func scaleReadCorpus(t *testing.T, root string) scaleCorpus {
	t.Helper()
	var corpus scaleCorpus
	_, err := readMaintenanceJSON(filepath.Join(root, "scale-corpus.json"), 64<<10, &corpus)
	require.NoError(t, err)
	require.GreaterOrEqual(t, corpus.Versions, 50)
	require.Equal(t, int64(corpus.Versions)*scaleBodySize, corpus.PayloadBytes)
	require.GreaterOrEqual(t, corpus.PackBytes, corpus.PayloadBytes)
	require.True(t, validHistoryOID(corpus.Head))
	return corpus
}

func TestHistoryMaintenanceScaleStepChild(t *testing.T) {
	if os.Getenv(scaleChildEnv) != "1" {
		t.Skip("exercised by the scale supervisor")
	}
	root := os.Getenv(scaleRootEnv)
	require.True(t, filepath.IsAbs(root))
	exe, err := os.Executable()
	require.NoError(t, err)
	opt := scaleOptions(root)
	opt.GitExecutable = exe
	ctx := context.Background()
	r, err := Open(ctx, opt)
	require.NoError(t, err)
	job, err := r.ResumeMaintenance(ctx, scalePolicy(scaleReadCorpus(t, root)))
	require.NoError(t, err)
	require.NotEmpty(t, job.ID)
	_, err = r.StepMaintenance(ctx, job, MaintenanceBudget{MaxBytes: 64 << 10, MaxVersions: 1})
	require.NoError(t, err)
}

// Stop an actual child process while its Git transport is suspended. The
// supervisor checks that source operations finish before releasing the gate.
func interruptScaleChild(t *testing.T, ctx context.Context, root, git, oid string, during func()) {
	t.Helper()
	exe, err := os.Executable()
	require.NoError(t, err)
	gate := t.TempDir()
	release := filepath.Join(gate, "release")
	log, err := os.Create(filepath.Join(gate, "child.log"))
	require.NoError(t, err)
	defer log.Close()
	child := exec.CommandContext(ctx, exe, "-test.run", "^TestHistoryMaintenanceScaleStepChild$", "-test.v")
	child.Env = append(os.Environ(), scaleChildEnv+"=1", scaleRootEnv+"="+root,
		"DRIVEBRIDGE_TEST_MAINTENANCE_BLOCK_GIT="+git, "DRIVEBRIDGE_TEST_MAINTENANCE_BLOCK_DIR="+gate,
		"DRIVEBRIDGE_TEST_MAINTENANCE_BLOCK_OID="+oid, "GORACE=atexit_sleep_ms=0")
	child.Stdout, child.Stderr = log, log
	require.NoError(t, child.Start())
	waited := false
	defer func() {
		if !waited {
			_ = child.Process.Kill()
			_ = os.WriteFile(release, nil, 0600)
			_ = child.Wait()
		}
	}()
	require.Eventually(t, func() bool {
		_, err := os.Stat(filepath.Join(gate, "entered"))
		return err == nil
	}, 18*time.Second, 20*time.Millisecond)
	during()
	require.NoFileExists(t, release)
	require.NoError(t, child.Process.Kill())
	require.Error(t, child.Wait())
	waited = true
	require.NoError(t, os.WriteFile(release, nil, 0600))
}

func checkScaleBodies(ctx context.Context, r *Repository, refs []Ref) (int64, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var query strings.Builder
	for _, ref := range refs {
		query.WriteString(ref.OID)
		query.WriteByte('\n')
	}
	cmd := r.gitCommand(ctx, strings.NewReader(query.String()), "cat-file", "--batch")
	out, err := cmd.StdoutPipe()
	if err != nil {
		return 0, err
	}
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	read := bufio.NewReaderSize(out, 128<<10)
	var verified int64
	for _, ref := range refs {
		header, err := read.ReadString('\n')
		if err != nil || header != fmt.Sprintf("%s blob %d\n", ref.OID, ref.Size) {
			cancel()
			_ = cmd.Wait()
			return verified, ErrIntegrity
		}
		digest := sha256.New()
		n, err := io.CopyN(digest, read, ref.Size)
		if err != nil || hex.EncodeToString(digest.Sum(nil)) != ref.SHA256 {
			cancel()
			_ = cmd.Wait()
			return verified, ErrIntegrity
		}
		end, err := read.ReadByte()
		if err != nil || end != '\n' {
			cancel()
			_ = cmd.Wait()
			return verified, ErrIntegrity
		}
		verified += n
	}
	return verified, cmd.Wait()
}

func TestHistoryMaintenanceScaleResumeAndPublish(t *testing.T) {
	root := os.Getenv(scaleRootEnv)
	if root == "" {
		t.Skip("large independent Git fixture is opt-in")
	}
	corpus := scaleReadCorpus(t, root)
	ctx := context.Background()
	opt := scaleOptions(root)
	indexStart := time.Now()
	fmt.Fprintln(os.Stdout, "scale indexing original Git history")
	r, err := Open(ctx, opt)
	require.NoError(t, err)
	original, err := r.head(ctx)
	require.NoError(t, err)
	require.Equal(t, corpus.Head, original)
	fmt.Fprintf(os.Stdout, "scale original index opened elapsed=%s\n", time.Since(indexStart))
	pinned := scaleSource + ":1"
	pinnedVersion, err := r.Version(ctx, pinned)
	require.NoError(t, err)
	pinnedRef := pinnedVersion.Bodies["local"]
	require.Equal(t, int64(scaleBodySize), pinnedRef.Size)
	require.NoError(t, r.Pin(ctx, pinned, true))
	policy := scalePolicy(corpus)
	over := policy
	over.Protected = make(map[string]bool, corpus.Versions)
	for seq := 1; seq <= corpus.Versions; seq++ {
		over.Protected[scaleSource+":"+strconv.Itoa(seq)] = true
	}
	if corpus.Versions != scaleVersions {
		over.MaxBytes = corpus.PayloadBytes - 1
	}
	_, err = r.StartMaintenance(ctx, over)
	require.ErrorIs(t, err, ErrMaintenanceProtectedBudget)
	var space *MaintenanceSpaceError
	require.ErrorAs(t, err, &space)
	require.Equal(t, uint64(corpus.PayloadBytes), space.Storage.ProtectedBytes)
	require.NoFileExists(t, filepath.Join(opt.Dir, maintenanceRecordName))
	fmt.Fprintf(os.Stdout, "scale protected budget verified protected=%d budget=%d\n", space.Storage.ProtectedBytes, space.Storage.BudgetBytes)
	job, err := r.StartMaintenance(ctx, policy)
	require.NoError(t, err)
	require.Equal(t, corpus.Recent+1, job.PlannedVersions)
	require.Equal(t, uint64(corpus.PayloadBytes), job.Storage.LogicalBytes)
	require.Equal(t, uint64(corpus.Recent+1)*scaleBodySize, job.Storage.ProtectedBytes)
	budget := MaintenanceBudget{MaxBytes: 64 << 10, MaxVersions: 1}
	current, err := r.StepMaintenance(ctx, job, budget)
	require.NoError(t, err)
	require.Equal(t, budget.MaxBytes, current.CopiedBytesInVersion)
	git := r.executable
	liveScope := store.Scope{ProfileID: scaleProfile, IdentityHash: scaleIdentity, MountID: scaleMount,
		RemoteID: model.RemoteID("dde8c9b4-e1d5-48d6-9311-34722b33e414"), FolderToken: "scale-root"}
	live, err := store.OpenProtected(ctx, filepath.Join(root, "live-store"), liveScope, opt.ProtectionDomain, store.Options{})
	require.NoError(t, err)
	defer live.Close()
	liveEntry, err := live.EnsureEntry(ctx, "archived-during-scale-copy.txt", model.KindFile)
	require.NoError(t, err)
	var offsets []int64
	for attempt := 1; attempt <= 3; attempt++ {
		interruptScaleChild(t, ctx, root, git, pinnedRef.OID, func() {
			body, err := r.Read(ctx, pinned, "local")
			require.NoError(t, err)
			sum := sha256.Sum256(body)
			require.Equal(t, pinnedRef.SHA256, hex.EncodeToString(sum[:]))
			if attempt == 1 {
				_, _, err = live.Stage(ctx, liveEntry.ID, nil, strings.NewReader("concurrent real archive"))
				require.NoError(t, err)
				out, err := r.Ingest(ctx, live)
				require.NoError(t, err)
				require.Positive(t, out.Archived)
			}
		})
		r, err = Open(ctx, opt)
		require.NoError(t, err)
		resumed, err := r.ResumeMaintenance(ctx, policy)
		require.NoError(t, err)
		require.Equal(t, current, resumed)
		current, err = r.StepMaintenance(ctx, job, budget)
		require.NoError(t, err)
		require.Equal(t, int64(attempt+1)*budget.MaxBytes, current.CopiedBytesInVersion)
		offsets = append(offsets, current.CopiedBytesInVersion)
		fmt.Fprintf(os.Stdout, "scale process interruption=%d resumed_blob_offset=%d\n", attempt, current.CopiedBytesInVersion)
	}
	ackSource, ack, err := live.HistoryCursor(ctx)
	require.NoError(t, err)
	policy.Acknowledged[ackSource] = ack
	copyBudget := MaintenanceBudget{MaxBytes: 64 << 20, MaxVersions: 128}
	for step := 0; current.Phase != "ready_to_verify" && step < job.PlannedVersions+100; step++ {
		current, err = r.StepMaintenance(ctx, job, copyBudget)
		require.NoError(t, err)
		if step%4 == 0 || current.Phase == "ready_to_verify" {
			fmt.Fprintf(os.Stdout, "scale copy phase=%s completed=%d/%d tail=%d step=%d\n", current.Phase,
				current.CompletedVersions, job.PlannedVersions, current.TailVersions, step)
		}
	}
	require.Equal(t, "ready_to_verify", current.Phase)
	require.Equal(t, job.PlannedVersions, current.CompletedVersions)
	require.Positive(t, current.TailVersions)
	availableBefore, err := diskusage.New(opt.Dir)
	require.NoError(t, err)
	fmt.Fprintln(os.Stdout, "scale verifying and publishing candidate")
	proof, err := r.PublishMaintenance(ctx, job, func(context.Context) (RetentionPolicy, error) { return policy, nil })
	require.NoError(t, err)
	require.Equal(t, job.CandidateEpoch, proof.Epoch)
	require.Equal(t, corpus.Versions-job.PlannedVersions, proof.Expired)
	require.Equal(t, job.PlannedVersions+current.TailVersions, proof.Retained)
	catalogue, err := r.loadCatalogue()
	require.NoError(t, err)
	require.Equal(t, job.CandidateEpoch, catalogue.Active)
	require.DirExists(t, filepath.Join(opt.Dir, filepath.FromSlash(job.SourceEpoch)))
	body, err := r.Read(ctx, pinned, "local")
	require.NoError(t, err)
	pinnedHash := sha256.Sum256(body)
	require.Equal(t, pinnedRef.SHA256, hex.EncodeToString(pinnedHash[:]))
	_, err = r.Read(ctx, scaleSource+":"+strconv.Itoa(corpus.Versions-corpus.Recent), "local")
	require.ErrorIs(t, err, ErrBodyUnavailable)
	actual, err := r.allVersions(ctx)
	require.NoError(t, err)
	require.Len(t, actual, proof.Retained)
	refs := make([]Ref, 0, len(actual))
	for _, v := range actual {
		if ref, ok := v.Bodies["local"]; ok {
			refs = append(refs, ref)
		}
	}
	nBytes, err := checkScaleBodies(ctx, r, refs)
	require.NoError(t, err)
	require.GreaterOrEqual(t, nBytes, int64(job.PlannedVersions)*scaleBodySize)
	availableAfter, err := diskusage.New(opt.Dir)
	require.NoError(t, err)
	report := map[string]any{"source": corpus, "interruptions": len(offsets), "resumed_offsets": offsets,
		"retained_verified_bytes": nBytes, "retained_verified_blobs": len(refs), "result": proof,
		"candidate_free_before_publication": availableBefore.Available, "free_after_publication": availableAfter.Available,
		"elapsed": time.Since(indexStart).String()}
	raw, err := json.MarshalIndent(report, "", "  ")
	require.NoError(t, err)
	require.NoError(t, writePrivate(filepath.Join(root, "scale-acceptance.json"), raw))
	fmt.Fprintln(os.Stdout, string(raw))
}
