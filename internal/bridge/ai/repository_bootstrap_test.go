package ai

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

func bootstrapRequest(dir string) RepositoryBootstrapRequest {
	return RepositoryBootstrapRequest{Root: dir, ConfigID: strings.Repeat("c", 64), Fence: uuid.NewString()}
}

func TestAIRepositoryBootstrapPreservesOriginalLegacyTaskAndProbeBudget(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(pipelineDir(t), "ai")
	r, err := OpenRepository(dir)
	require.NoError(t, err)
	task, err := r.Enqueue(ctx, model.AITarget{DiagnosticCycle: "original-accountless-probe"}, "probe", "original")
	require.NoError(t, err)
	task, err = r.Cancel(ctx, task.ID)
	require.NoError(t, err)
	now := time.Now().UTC()
	limits := config.DefaultAISettings().Budgets
	limits.DailyCalls, limits.CycleCalls = 1, 1
	_, err = r.ReserveCall(ctx, task.CycleID, "diagnose", limits, now)
	require.NoError(t, err)
	req := bootstrapRequest(dir)
	live, err := r.RepositoryBootstrap(ctx, req)
	require.NoError(t, err)
	require.True(t, ValidRepositoryBootstrap(req, live))
	require.Equal(t, "legacy_unattributed", live.State)
	require.Empty(t, live.Source)
	require.Nil(t, live.Scope)
	require.True(t, live.HasTasks)
	require.True(t, live.HasBudgets)
	require.True(t, live.HasAttempts)
	require.NoError(t, r.Close())
	before, err := os.ReadFile(filepath.Join(dir, "ai.db"))
	require.NoError(t, err)
	offline, err := ReadRepositoryBootstrap(ctx, req)
	require.NoError(t, err)
	require.Equal(t, live, offline)
	after, err := os.ReadFile(filepath.Join(dir, "ai.db"))
	require.NoError(t, err)
	require.Equal(t, before, after)
	public, err := json.Marshal(offline)
	require.NoError(t, err)
	for _, field := range []string{"complete", "body", "secret_ref", "auth_ref", "target", "cycle_id"} {
		require.NotContains(t, string(public), `"`+field+`"`)
	}
	r, err = OpenRepository(dir)
	require.NoError(t, err)
	defer r.Close()
	got, err := r.Task(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, task, got)
	_, err = r.ReserveCall(ctx, "different-probe", "diagnose", limits, now)
	require.ErrorIs(t, err, ErrBudget)
}

func TestAIRepositoryBootstrapReadsOriginalProtectedScopeWithoutAdmissionOrRotation(t *testing.T) {
	ctx := context.Background()
	root := pipelineDir(t)
	dir, domain := filepath.Join(root, "ai"), filepath.Join(root, "domain")
	scope := repositoryProtectionScope()
	r, err := OpenProtectedRepository(ctx, dir, scope, domain, RepositoryOptions{})
	require.NoError(t, err)
	header, err := r.ProtectionIdentity(ctx)
	require.NoError(t, err)
	req := bootstrapRequest(dir)
	req.ExpectedSource = header.Source
	release, err := platform.AcquireHistoryProtectionAt(ctx, domain, scope.Accounts[0].IdentityHash, false)
	require.NoError(t, err)
	defer release()
	limited, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	live, err := r.RepositoryBootstrap(limited, req)
	require.NoError(t, err, "bootstrap is readonly and must not reenter account admission")
	require.True(t, ValidRepositoryBootstrap(req, live))
	require.Equal(t, header.Source, live.Source)
	require.Equal(t, header.Instance, live.Instance)
	require.Equal(t, header.Scope, *live.Scope)
	require.Equal(t, header.Revision, live.Revision)
	require.NoError(t, r.Close())
	before, err := os.ReadFile(filepath.Join(dir, "ai.db"))
	require.NoError(t, err)
	offline, err := ReadRepositoryBootstrap(limited, req)
	require.NoError(t, err)
	require.Equal(t, live, offline)
	after, err := os.ReadFile(filepath.Join(dir, "ai.db"))
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestAIRepositoryBootstrapRejectsUnavailableOriginalWithoutCreatingState(t *testing.T) {
	ctx := context.Background()
	root := pipelineDir(t)
	for _, mode := range []string{"missing_root", "metadata_only", "empty_db", "symlink_db", "live_writer", "canceled"} {
		t.Run(mode, func(t *testing.T) {
			dir := filepath.Join(root, mode)
			requestCtx := ctx
			switch mode {
			case "metadata_only":
				require.NoError(t, os.MkdirAll(dir, 0700))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "credential-events.json"), []byte("original metadata"), 0600))
			case "empty_db":
				require.NoError(t, os.MkdirAll(dir, 0700))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "ai.db"), nil, 0600))
			case "symlink_db":
				require.NoError(t, os.MkdirAll(dir, 0700))
				require.NoError(t, os.Symlink(filepath.Join(root, "absent-target"), filepath.Join(dir, "ai.db")))
			case "live_writer":
				r, err := OpenRepository(dir)
				require.NoError(t, err)
				defer r.Close()
			case "canceled":
				canceled, cancel := context.WithCancel(ctx)
				cancel()
				requestCtx = canceled
			}
			before := bootstrapTree(t, root)
			limited, cancel := context.WithTimeout(requestCtx, 150*time.Millisecond)
			defer cancel()
			out, err := ReadRepositoryBootstrap(limited, bootstrapRequest(dir))
			require.Error(t, err)
			require.Equal(t, RepositoryBootstrap{}, out)
			require.Equal(t, before, bootstrapTree(t, root))
		})
	}
}

func bootstrapTree(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	require.NoError(t, filepath.WalkDir(root, func(path string, e os.DirEntry, err error) error {
		if os.IsNotExist(err) && path == root {
			return nil
		}
		if err != nil {
			return err
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		value := info.Mode().String()
		if info.Mode().IsRegular() {
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			value += hashBytes(raw)
		}
		out[path] = value
		return nil
	}))
	return out
}

func TestAIRepositoryBootstrapRejectsChangedOrForeignHeaderAndDamagedUpgrade(t *testing.T) {
	for _, mode := range []string{"config", "source", "fence", "scope", "upgrade", "instance", "legacy_marker", "backup"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			root := pipelineDir(t)
			dir := filepath.Join(root, "ai")
			legacy, err := OpenRepository(dir)
			require.NoError(t, err)
			require.NoError(t, legacy.Close())
			r, err := OpenProtectedRepository(ctx, dir, repositoryProtectionScope(), filepath.Join(root, "domain"), RepositoryOptions{})
			require.NoError(t, err)
			header, err := r.ProtectionIdentity(ctx)
			require.NoError(t, err)
			require.NoError(t, r.Close())
			req := bootstrapRequest(dir)
			req.ExpectedSource = header.Source
			switch mode {
			case "config":
				req.ConfigID = strings.Repeat("d", 64)
			case "source":
				req.ExpectedSource = uuid.NewString()
			case "fence":
				req.Fence = "invalid"
			case "backup":
				paths, err := filepath.Glob(filepath.Join(dir, "upgrades", "*", "ai.db"))
				require.NoError(t, err)
				require.Len(t, paths, 1)
				require.NoError(t, os.WriteFile(paths[0], []byte("damaged original backup"), 0600))
			default:
				db, err := bolt.Open(filepath.Join(dir, "ai.db"), 0600, nil)
				require.NoError(t, err)
				require.NoError(t, db.Update(func(tx *bolt.Tx) error {
					m := tx.Bucket([]byte("meta"))
					switch mode {
					case "scope":
						return m.Put([]byte("protection_scope"), []byte(`{}`))
					case "upgrade":
						return m.Put([]byte("protection_upgrade"), []byte(`{}`))
					case "instance":
						return m.Put([]byte("protection_instance"), []byte("invalid"))
					case "legacy_marker":
						return m.Put([]byte("schema_version"), []byte("2"))
					}
					return nil
				}))
				require.NoError(t, db.Close())
			}
			before := bootstrapTree(t, dir)
			out, err := ReadRepositoryBootstrap(ctx, req)
			require.Error(t, err)
			require.Equal(t, RepositoryBootstrap{}, out)
			require.Equal(t, before, bootstrapTree(t, dir))
		})
	}
}

func TestAIRepositoryBootstrapReadsExactOldProducerWithoutUpgrade(t *testing.T) {
	dir := filepath.Join(pipelineDir(t), "ai")
	produceOldRepository(t, dir)
	before := bootstrapTree(t, dir)
	out, err := ReadRepositoryBootstrap(context.Background(), bootstrapRequest(dir))
	require.NoError(t, err)
	require.Equal(t, "2", out.Floor)
	require.Equal(t, "legacy_unattributed", out.State)
	require.True(t, out.HasTasks)
	require.True(t, out.HasBudgets)
	require.True(t, out.HasAttempts)
	require.Equal(t, before, bootstrapTree(t, dir))
}

type bootstrapMutationContext struct {
	context.Context
	calls, at int
	mutate    func()
}

func (c *bootstrapMutationContext) Err() error {
	c.calls++
	if c.calls == c.at {
		c.mutate()
	}
	return c.Context.Err()
}

func TestAIRepositoryBootstrapRejectsReplacedOriginalInodeWithIdenticalBytes(t *testing.T) {
	dir := filepath.Join(pipelineDir(t), "ai")
	r, err := OpenRepository(dir)
	require.NoError(t, err)
	require.NoError(t, r.Close())
	path := filepath.Join(dir, "ai.db")
	original, err := os.ReadFile(path)
	require.NoError(t, err)
	info, err := os.Stat(path)
	require.NoError(t, err)
	mutated, denied := false, false
	ctx := &bootstrapMutationContext{Context: context.Background(), at: 2, mutate: func() {
		// After readonly open, before reading its original transaction. A copy
		// with equal bytes/size/time still cannot replace the original file owner.
		if renameErr := os.Rename(path, path+".original"); renameErr != nil {
			require.Equal(t, "windows", runtime.GOOS)
			require.ErrorIs(t, renameErr, syscall.Errno(32), "only Windows sharing exclusion may prevent this race")
			denied = true
			return
		}
		require.NoError(t, os.WriteFile(path, original, 0600))
		require.NoError(t, os.Chtimes(path, info.ModTime(), info.ModTime()))
		mutated = true
	}}
	out, err := ReadRepositoryBootstrap(ctx, bootstrapRequest(dir))
	if denied {
		require.False(t, mutated)
		require.NoError(t, err)
		require.NotEmpty(t, out.FileIdentity)
		raw, readErr := os.ReadFile(path)
		require.NoError(t, readErr)
		require.Equal(t, original, raw)
		_, statErr := os.Stat(path + ".original")
		require.True(t, os.IsNotExist(statErr))
		return
	}
	require.True(t, mutated)
	require.ErrorIs(t, err, model.ErrVersionChanged)
	require.Equal(t, RepositoryBootstrap{}, out)
	for _, name := range []string{path, path + ".original"} {
		raw, err := os.ReadFile(name)
		require.NoError(t, err)
		require.Equal(t, original, raw)
	}
}

func TestAIRepositoryBootstrapRejectsOriginalRevisionChangeDuringVerification(t *testing.T) {
	root := pipelineDir(t)
	scope := repositoryProtectionScope()
	r, err := OpenProtectedRepository(context.Background(), filepath.Join(root, "ai"), scope, filepath.Join(root, "domain"), RepositoryOptions{})
	require.NoError(t, err)
	defer r.Close()
	before, err := r.ProtectionIdentity(context.Background())
	require.NoError(t, err)
	limits := config.DefaultAISettings().Budgets
	limits.DailyCalls, limits.CycleCalls = 1, 1
	now := time.Now().UTC()
	mutated := false
	ctx := &bootstrapMutationContext{Context: context.Background(), at: 4, mutate: func() {
		// Original snapshot is released; verification may not hide a concurrent
		// accepted reservation even when the ownership header itself is unchanged.
		_, err := r.ReserveCall(context.Background(), "accepted-during-bootstrap", "diagnose", limits, now)
		require.NoError(t, err)
		mutated = true
	}}
	out, err := r.RepositoryBootstrap(ctx, bootstrapRequest(r.dir))
	require.True(t, mutated)
	require.ErrorIs(t, err, model.ErrVersionChanged)
	require.Equal(t, RepositoryBootstrap{}, out)
	after, err := r.ProtectionIdentity(context.Background())
	require.NoError(t, err)
	require.Equal(t, before.Source, after.Source)
	require.Greater(t, after.Revision, before.Revision)
	_, err = r.ReserveCall(context.Background(), "different-cycle", "diagnose", limits, now)
	require.ErrorIs(t, err, ErrBudget, "original accepted allowance cannot be refunded by stale bootstrap")
}

type bootstrapOpenSwapContext struct {
	context.Context
	calls         int
	swap, restore func()
}

func (c *bootstrapOpenSwapContext) Deadline() (time.Time, bool) {
	c.swap()
	return c.Context.Deadline()
}
func (c *bootstrapOpenSwapContext) Err() error {
	c.calls++
	if c.calls == 2 {
		c.restore()
	}
	return c.Context.Err()
}

func TestAIRepositoryBootstrapPinsActualOpenedOriginalFile(t *testing.T) {
	root := pipelineDir(t)
	dir, other := filepath.Join(root, "original"), filepath.Join(root, "foreign")
	r, err := OpenRepository(dir)
	require.NoError(t, err)
	require.NoError(t, r.Close())
	r, err = OpenRepository(other)
	require.NoError(t, err)
	_, err = r.Enqueue(context.Background(), model.AITarget{DiagnosticCycle: "foreign-only"}, "foreign", "foreign")
	require.NoError(t, err)
	require.NoError(t, r.Close())
	path, foreign := filepath.Join(dir, "ai.db"), filepath.Join(other, "ai.db")
	originalRaw, err := os.ReadFile(path)
	require.NoError(t, err)
	foreignRaw, err := os.ReadFile(foreign)
	require.NoError(t, err)
	swapped, restored := false, false
	ctx := &bootstrapOpenSwapContext{Context: context.Background(), swap: func() {
		// Real rename after named-file observation, immediately before bbolt opens.
		require.False(t, swapped)
		require.NoError(t, os.Rename(path, path+".original"))
		require.NoError(t, os.Rename(foreign, path))
		swapped = true
	}, restore: func() {
		require.NoError(t, os.Rename(path, foreign))
		require.NoError(t, os.Rename(path+".original", path))
		restored = true
	}}
	out, err := ReadRepositoryBootstrap(ctx, bootstrapRequest(dir))
	require.True(t, swapped)
	// A reader may refuse before the restore callback once it pins its actual
	// handle. Restore only the fixture-owned rename so both originals survive.
	if !restored {
		ctx.restore()
	}
	require.ErrorIs(t, err, model.ErrVersionChanged, "matching before/after pathname does not prove which file was opened")
	require.Equal(t, RepositoryBootstrap{}, out)
	for name, want := range map[string][]byte{path: originalRaw, foreign: foreignRaw} {
		got, err := os.ReadFile(name)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
}

func TestAIRepositoryBootstrapBindsLiveHandleToOriginalPath(t *testing.T) {
	ctx := context.Background()
	root := filepath.Join(pipelineDir(t), "ai")
	repo, err := OpenRepository(root)
	require.NoError(t, err)
	defer func() { require.NoError(t, repo.Close()) }()
	request := bootstrapRequest(root)
	before, err := repo.RepositoryBootstrap(ctx, request)
	require.NoError(t, err)
	path := filepath.Join(root, "ai.db")
	original, err := os.ReadFile(path)
	require.NoError(t, err)
	moved := path + ".retained"
	if err := os.Rename(path, moved); err != nil {
		require.Equal(t, "windows", runtime.GOOS)
		require.ErrorIs(t, err, syscall.Errno(32), "Windows sharing exclusion may prevent live detachment")
		same, err := repo.RepositoryBootstrap(ctx, request)
		require.NoError(t, err)
		require.Equal(t, before, same)
		return
	}
	require.NoError(t, os.WriteFile(path, original, 0600))
	stale, err := repo.RepositoryBootstrap(ctx, request)
	require.ErrorIs(t, err, model.ErrVersionChanged, "a live stale handle cannot identify its replacement")
	require.Equal(t, RepositoryBootstrap{}, stale)
	require.NoError(t, os.Remove(path))
	require.NoError(t, os.Rename(moved, path))
	restored, err := repo.RepositoryBootstrap(ctx, request)
	require.NoError(t, err)
	require.Equal(t, before, restored)
}

func TestAIOpenObservedLegacyRechecksOriginalRevisionBeforeOwnership(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(pipelineDir(t), "observed-legacy")
	repo, err := OpenRepository(dir)
	require.NoError(t, err)
	require.NoError(t, repo.Close())
	request := bootstrapRequest(dir)
	earlier, err := ReadRepositoryBootstrap(ctx, request)
	require.NoError(t, err)
	repo, err = OpenRepository(dir)
	require.NoError(t, err)
	limits := config.DefaultAISettings().Budgets
	limits.DailyCalls = 1
	now := time.Now().UTC()
	_, err = repo.ReserveCall(ctx, "original-late-reservation", "diagnose", limits, now)
	require.NoError(t, err)
	require.NoError(t, repo.Close())
	file := filepath.Join(dir, "ai.db")
	expected, err := os.ReadFile(file)
	require.NoError(t, err)
	refused, err := OpenObservedLegacyRepository(ctx, dir, request.ConfigID, earlier)
	require.ErrorIs(t, err, model.ErrVersionChanged)
	require.Nil(t, refused)
	unchanged, err := os.ReadFile(file)
	require.NoError(t, err)
	require.Equal(t, expected, unchanged)
	current, err := ReadRepositoryBootstrap(ctx, request)
	require.NoError(t, err)
	require.Greater(t, current.Revision, earlier.Revision)
	repo, err = OpenObservedLegacyRepository(ctx, dir, request.ConfigID, current)
	require.NoError(t, err)
	defer func() { require.NoError(t, repo.Close()) }()
	_, err = repo.ReserveCall(ctx, "new-cycle-cannot-reset", "diagnose", limits, now)
	require.ErrorIs(t, err, ErrBudget)
}

func TestAIRepositoryOriginalIdentityRefusesNonRegularPathWithoutBlocking(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix filesystem FIFO")
	}
	for _, entry := range []string{"offline", "live_path_identity"} {
		t.Run(entry, func(t *testing.T) {
			root := filepath.Join(pipelineDir(t), "ai")
			repo, err := OpenRepository(root)
			require.NoError(t, err)
			require.NoError(t, repo.Close())
			request := bootstrapRequest(root)
			before, err := ReadRepositoryBootstrap(context.Background(), request)
			require.NoError(t, err)
			path := filepath.Join(root, "ai.db")
			require.NoError(t, os.Rename(path, path+".retained"))
			require.NoError(t, exec.Command("mkfifo", path).Run())
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			result := make(chan error, 1)
			go func() {
				if entry == "offline" {
					_, err := ReadRepositoryBootstrap(ctx, request)
					result <- err
				} else {
					result <- VerifyRepositoryFileIdentity(root, before.FileIdentity)
				}
			}()
			select {
			case err := <-result:
				require.ErrorIs(t, err, ErrEvidenceIntegrity, "nonregular path is immediate integrity failure")
			case <-ctx.Done():
				t.Fatal("original identity probe blocked in a nonregular file open")
			}
		})
	}
}
