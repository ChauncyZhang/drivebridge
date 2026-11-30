package vfscache

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	fsconfig "github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/rclone/rclone/vfs/vfscommon"
	"github.com/stretchr/testify/require"
)

type protectedSnapshotFS struct {
	*snapshotTestFS
	domain   string
	entered  chan struct{}
	archived chan struct{}
	retained map[string]string
}

func (f *protectedSnapshotFS) AdmitHistoryReferences(ctx context.Context) (context.Context, func(), error) {
	select {
	case f.entered <- struct{}{}:
	default:
	}
	return platform.AdmitHistoryProtection(ctx, f.domain, "cache-protection", true)
}
func (f *protectedSnapshotFS) ManagedSnapshotBase(ctx context.Context, name string) (string, error) {
	ctx, release, err := f.AdmitHistoryReferences(ctx)
	if err != nil {
		return "", err
	}
	defer release()
	return f.snapshotTestFS.ManagedSnapshotBase(ctx, name)
}
func (f *protectedSnapshotFS) Put(ctx context.Context, in io.Reader, src fs.ObjectInfo, opts ...fs.OpenOption) (fs.Object, error) {
	ctx, release, err := f.AdmitHistoryReferences(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	o, err := f.snapshotTestFS.Put(ctx, in, src, opts...)
	if err == nil {
		select {
		case f.archived <- struct{}{}:
		default:
		}
	}
	return o, err
}

func (f *protectedSnapshotFS) RetainManagedSnapshot(ctx context.Context, key, name, id string) error {
	_, release, err := f.AdmitHistoryReferences(ctx)
	if err != nil {
		return err
	}
	defer release()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.retained[key] = id
	return nil
}
func (f *protectedSnapshotFS) ReleaseManagedSnapshot(ctx context.Context, key string) error {
	_, release, err := f.AdmitHistoryReferences(ctx)
	if err != nil {
		return err
	}
	defer release()
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.retained, key)
	return nil
}
func (f *protectedSnapshotFS) ReconcileManagedSnapshots(ctx context.Context, live map[string]bool) error {
	_, release, err := f.AdmitHistoryReferences(ctx)
	if err != nil {
		return err
	}
	defer release()
	f.mu.Lock()
	defer f.mu.Unlock()
	for key := range f.retained {
		if !live[key] {
			delete(f.retained, key)
		}
	}
	return nil
}

func protectedJournalItem(t *testing.T) (*Cache, *Item, *protectedSnapshotFS) {
	return protectedJournalItemWithContext(t, context.Background())
}
func protectedJournalItemWithContext(t *testing.T, service context.Context) (*Cache, *Item, *protectedSnapshotFS) {
	t.Helper()
	previous := fsconfig.GetCacheDir()
	cacheDir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, fsconfig.SetCacheDir(cacheDir))
	t.Cleanup(func() { require.NoError(t, fsconfig.SetCacheDir(previous)) })
	remote, err := fs.NewFs(context.Background(), t.TempDir())
	require.NoError(t, err)
	domain, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	backend := &protectedSnapshotFS{snapshotTestFS: &snapshotTestFS{Fs: remote}, domain: domain, entered: make(chan struct{}, 32), archived: make(chan struct{}, 1), retained: map[string]string{}}
	opt := vfscommon.Opt
	opt.CachePollInterval = 0
	opt.WriteBack = 0
	opt.HandleCaching = 0
	life, cancel := context.WithCancel(service)
	c, err := New(life, backend, &opt, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, c.CleanUp()); cancel() })
	// As in journalItem, this explicit enable path has no background importer;
	// the test drives actual WAL checkpoints/archives itself.
	require.True(t, c.EnableManagedSync())
	i, _ := c.get("note.md")
	require.NoError(t, i.Open(nil))
	t.Cleanup(func() { i.closeManagedJournal() })
	return c, i, backend
}

func TestProtectedCacheAdmissionPrecedesItemAndArchiveLocks(t *testing.T) {
	for _, op := range []string{"write", "truncate", "flush", "archive", "namespace-checkpoint", "drain", "retry-local", "worker"} {
		t.Run(op, func(t *testing.T) {
			c, i, backend := protectedJournalItem(t)
			if op == "flush" || op == "archive" || op == "namespace-checkpoint" || op == "drain" || op == "retry-local" || op == "worker" {
				_, err := i.WriteAt([]byte("accepted WAL bytes"), 0)
				require.NoError(t, err)
				if op == "archive" || op == "drain" || op == "worker" {
					_, err = i.FlushManaged(context.Background(), nil)
					require.NoError(t, err)
				}
				if op == "retry-local" {
					real := c.managedIO.syncFile
					c.managedIO.syncFile = func(file *os.File) error {
						if file == i.journal.file {
							return syscall.EIO
						}
						return real(file)
					}
					require.ErrorIs(t, i.Close(nil), syscall.EIO)
					c.managedIO.syncFile = real
					require.NotEmpty(t, c.ManagedLocalSaveFailures())
				}
			}
			for len(backend.entered) > 0 {
				<-backend.entered
			}
			i.mu.Lock()
			before := i.info
			i.mu.Unlock()
			release, err := platform.AcquireHistoryProtectionAt(context.Background(), backend.domain, "cache-protection", false)
			require.NoError(t, err)
			defer release()
			done := make(chan error, 1)
			go func() {
				switch op {
				case "write":
					_, err := i.WriteAt([]byte("new WAL bytes"), 0)
					done <- err
				case "truncate":
					done <- i.Truncate(5)
				case "flush":
					_, err := i.FlushManaged(context.Background(), nil)
					done <- err
				case "archive":
					done <- i.stageManagedJournal(context.Background(), nil)
				case "drain":
					done <- c.DrainManagedArchives(context.Background())
				case "retry-local":
					done <- c.RetryManagedLocalSaves(context.Background())
				case "worker":
					life, cancel := context.WithTimeout(context.Background(), 3*time.Second)
					defer cancel()
					c.managedDone = make(chan struct{})
					c.managedWake = make(chan struct{}, 1)
					c.managedWake <- struct{}{}
					go c.managedJournalWorker(life)
					select {
					case <-backend.archived:
					case <-life.Done():
						cancel()
						<-c.managedDone
						done <- life.Err()
						return
					}
					cancel()
					<-c.managedDone
					done <- nil
				case "namespace-checkpoint":
					_, finish, err := c.PinManagedNamespaceTree(context.Background(), "note.md")
					if finish != nil {
						finish()
					}
					done <- err
				}
			}()
			finished := false
			defer func() {
				release()
				if !finished {
					select {
					case <-done:
					case <-time.After(3 * time.Second):
						t.Error("cache producer did not drain")
					}
				}
			}()
			select {
			case <-backend.entered:
			case err := <-done:
				finished = true
				t.Fatal("cache producer bypassed account admission", err)
			case <-time.After(time.Second):
				t.Fatal("cache producer did not reach admission")
			}
			if !c.mu.TryLock() {
				t.Fatal("profile waiter retained Cache.mu")
			}
			c.mu.Unlock()
			if !c.archiveMu.TryLock() {
				t.Fatal("profile waiter retained archiveMu")
			}
			c.archiveMu.Unlock()
			if !i.snapshotMu.TryLock() {
				t.Fatal("profile waiter retained snapshotMu")
			}
			i.snapshotMu.Unlock()
			if !i.mu.TryLock() {
				t.Fatal("profile waiter retained Item.mu")
			}
			changed := i.info.MutationSeq != before.MutationSeq || i.info.DurableSeq != before.DurableSeq || i.info.StagedSeq != before.StagedSeq || i.info.Journal != before.Journal || i.namespacePins != 0
			i.mu.Unlock()
			if changed {
				t.Fatal("blocked producer changed accepted WAL references")
			}
			if !i.stageMu.TryLock() {
				t.Fatal("profile waiter retained stageMu")
			}
			i.stageMu.Unlock()
			release()
			select {
			case err := <-done:
				finished = true
				require.NoError(t, err)
			case <-time.After(3 * time.Second):
				t.Fatal("cache producer did not resume")
			}
			if op == "retry-local" {
				require.Empty(t, c.ManagedLocalSaveFailures())
			}
		})
	}
}

func TestProtectedCacheCancellationPreservesWAL(t *testing.T) {
	for _, op := range []string{"flush", "archive", "drain", "namespace-checkpoint"} {
		t.Run(op, func(t *testing.T) {
			c, i, backend := protectedJournalItem(t)
			_, err := i.WriteAt([]byte("preserved WAL bytes"), 0)
			require.NoError(t, err)
			if op == "archive" || op == "drain" {
				_, err = i.FlushManaged(context.Background(), nil)
				require.NoError(t, err)
			}
			i.mu.Lock()
			before := i.info
			i.mu.Unlock()
			release, err := platform.AcquireHistoryProtectionAt(context.Background(), backend.domain, "cache-protection", false)
			require.NoError(t, err)
			defer release()
			wait, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			switch op {
			case "flush":
				_, err = i.FlushManaged(wait, nil)
			case "archive":
				err = i.stageManagedJournal(wait, nil)
			case "drain":
				err = c.DrainManagedArchives(wait)
			case "namespace-checkpoint":
				var finish func()
				_, finish, err = c.PinManagedNamespaceTree(wait, "note.md")
				if finish != nil {
					finish()
				}
			}
			require.True(t, errors.Is(err, context.DeadlineExceeded), "wrong cancellation: %v", err)
			i.mu.Lock()
			after := i.info
			i.mu.Unlock()
			require.Equal(t, before.MutationSeq, after.MutationSeq)
			require.Equal(t, before.DurableSeq, after.DurableSeq)
			require.Equal(t, before.StagedSeq, after.StagedSeq)
			require.Equal(t, before.Journal, after.Journal)
			release()
			check, stop := context.WithTimeout(context.Background(), time.Second)
			defer stop()
			drain, err := platform.AcquireHistoryProtectionAt(check, backend.domain, "cache-protection", false)
			require.NoError(t, err)
			drain()
			require.Equal(t, "preserved WAL bytes", readJournal(t, i))
		})
	}
}

func TestProtectedCacheArchiveReusesExclusiveOwner(t *testing.T) {
	_, i, backend := protectedJournalItem(t)
	_, err := i.WriteAt([]byte("archive bytes"), 0)
	require.NoError(t, err)
	_, err = i.FlushManaged(context.Background(), nil)
	require.NoError(t, err)
	wait, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	owner, release, err := platform.AdmitHistoryProtection(wait, backend.domain, "cache-protection", false)
	require.NoError(t, err)
	defer release()
	require.NoError(t, i.stageManagedJournal(owner, nil))
	backend.mu.Lock()
	updates := append([]string(nil), backend.updates...)
	backend.mu.Unlock()
	require.Equal(t, []string{"archive bytes"}, updates)
	release()
	// The operation's owner must never replace the cache's live service context.
	_, err = i.WriteAt([]byte("next save"), 0)
	require.NoError(t, err)
}

func TestProtectedCacheWorkerReleasesAdmissionDuringIdle(t *testing.T) {
	c, i, backend := protectedJournalItem(t)
	_, err := i.WriteAt([]byte("background bytes"), 0)
	require.NoError(t, err)
	_, err = i.FlushManaged(context.Background(), nil)
	require.NoError(t, err)
	life, cancel := context.WithCancel(context.Background())
	c.managedDone = make(chan struct{})
	c.managedWake = make(chan struct{}, 1)
	c.managedWake <- struct{}{}
	go c.managedJournalWorker(life)
	defer func() {
		cancel()
		select {
		case <-c.managedDone:
		case <-time.After(3 * time.Second):
			t.Error("worker did not stop")
		}
	}()
	select {
	case <-backend.archived:
	case <-time.After(time.Second):
		t.Fatal("worker did not archive accepted checkpoint")
	}
	wait, stop := context.WithTimeout(context.Background(), time.Second)
	defer stop()
	release, err := platform.AcquireHistoryProtectionAt(wait, backend.domain, "cache-protection", false)
	require.NoError(t, err, "idle worker retained profile admission")
	release()
	i.mu.Lock()
	durable, staged := i.info.DurableSeq, i.info.StagedSeq
	i.mu.Unlock()
	require.NotZero(t, durable)
	require.Equal(t, durable, staged)
}

func TestProtectedCacheDetachedRetirementRetainsExclusiveContext(t *testing.T) {
	service, stop := context.WithTimeout(context.Background(), 2*time.Second)
	defer stop()
	c, i, backend := protectedJournalItemWithContext(t, service)
	_, err := i.WriteAt([]byte("detached accepted bytes"), 0)
	require.NoError(t, err)
	require.NoError(t, i.Close(nil))
	require.NoError(t, c.DetachManagedTree("note.md"))
	i.mu.Lock()
	detached := i.info.Detached
	i.mu.Unlock()
	require.True(t, detached)
	backend.mu.Lock()
	retained := len(backend.retained)
	backend.mu.Unlock()
	require.Equal(t, 1, retained)
	wait, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	owner, release, err := platform.AdmitHistoryProtection(wait, backend.domain, "cache-protection", false)
	require.NoError(t, err)
	defer release()
	// The service timeout bounds the old context-loss deadlock. The accepted
	// operation carries a separate, live owner through removal of the base pin.
	require.NoError(t, i.stageManagedJournal(owner, nil))
	backend.mu.Lock()
	retained = len(backend.retained)
	backend.mu.Unlock()
	require.Zero(t, retained)
}

func TestProtectedCacheServiceDoesNotRetainConstructorOwner(t *testing.T) {
	for _, mode := range []string{"managed", "legacy-enable"} {
		t.Run(mode, func(t *testing.T) {

			domain, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			service, cancel := context.WithCancel(context.WithValue(context.Background(), protectedCacheConfigKey{}, "retained-config"))
			defer cancel()
			owner, release, err := platform.AdmitHistoryProtection(service, domain, "cache-protection", false)
			require.NoError(t, err)
			defer release()
			previous := fsconfig.GetCacheDir()
			cacheDir, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			require.NoError(t, fsconfig.SetCacheDir(cacheDir))
			t.Cleanup(func() { require.NoError(t, fsconfig.SetCacheDir(previous)) })
			remote, err := fs.NewFs(context.Background(), t.TempDir())
			require.NoError(t, err)
			backend := &protectedSnapshotFS{snapshotTestFS: &snapshotTestFS{Fs: remote}, domain: domain, entered: make(chan struct{}, 32), archived: make(chan struct{}, 1), retained: map[string]string{}}
			options := vfscommon.Opt
			options.CachePollInterval, options.WriteBack, options.HandleCaching = 0, 0, 0
			var c *Cache
			if mode == "managed" {
				c, err = NewManaged(owner, backend, &options, nil, nil)
			} else {
				c, err = New(owner, backend, &options, nil)
			}
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, c.CleanUp()) })
			require.True(t, c.EnableManagedSync())
			release()
			i, _ := c.get("after-constructor.md")
			require.NoError(t, i.Open(nil))

			_, err = i.WriteAt([]byte("new operation after constructor"), 0)
			require.NoError(t, err, "service reused an expired constructor admission")
			require.Equal(t, "retained-config", c.ctx.Value(protectedCacheConfigKey{}))
			cancel()
			_, err = i.WriteAt([]byte("must not write after cancellation"), 0)
			require.ErrorIs(t, err, context.Canceled)

		})
	}
}

type protectedCacheConfigKey struct{}

func TestProtectedCacheAsyncWritebackDoesNotRetainConstructorOwner(t *testing.T) {
	previous := fsconfig.GetCacheDir()
	cacheDir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, fsconfig.SetCacheDir(cacheDir))
	t.Cleanup(func() { require.NoError(t, fsconfig.SetCacheDir(previous)) })
	remote, err := fs.NewFs(context.Background(), t.TempDir())
	require.NoError(t, err)
	domain, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	service, cancel := context.WithCancel(context.Background())
	defer cancel()
	owner, release, err := platform.AdmitHistoryProtection(service, domain, "cache-protection", false)
	require.NoError(t, err)
	defer release()
	backend := &protectedSnapshotFS{snapshotTestFS: &snapshotTestFS{Fs: remote}, domain: domain, entered: make(chan struct{}, 32), archived: make(chan struct{}, 1), retained: map[string]string{}}
	options := vfscommon.Opt
	options.CachePollInterval, options.HandleCaching = 0, 0
	options.WriteBack = fs.Duration(time.Millisecond)
	requestContext, requestConfig := fs.AddConfig(owner)
	// This provider wraps objects to observe accepted bytes; its fixture uses
	// direct upload instead of the local backend's concrete-object rename.
	requestConfig.Inplace = true
	c, err := New(requestContext, backend, &options, nil)
	require.NoError(t, err)
	t.Cleanup(func() { cancel(); require.NoError(t, c.CleanUp()) })
	release()
	i, _ := c.get("async-body.txt")
	require.NoError(t, i.Open(nil))
	_, err = i.WriteAt([]byte("async body after constructor"), 0)
	require.NoError(t, err)
	require.NoError(t, i.Close(nil))
	select {
	case <-backend.archived:
	case <-time.After(3 * time.Second):
		t.Fatal("asynchronous writeback reused expired constructor ownership")
	}
	backend.mu.Lock()
	updates := append([]string(nil), backend.updates...)
	backend.mu.Unlock()
	require.Equal(t, []string{"async body after constructor"}, updates)
	require.Eventually(t, func() bool {
		running, queued := c.writeback.Stats()
		return running == 0 && queued == 0
	}, 3*time.Second, time.Millisecond, "writeback did not finish before service cleanup")
}

func TestProtectedCacheConstructorAdmissionBeforeFilesystem(t *testing.T) {
	for _, mode := range []string{"managed", "legacy-enable"} {
		t.Run(mode, func(t *testing.T) {
			previous := fsconfig.GetCacheDir()
			cacheDir, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			require.NoError(t, fsconfig.SetCacheDir(cacheDir))
			t.Cleanup(func() { require.NoError(t, fsconfig.SetCacheDir(previous)) })
			remote, err := fs.NewFs(context.Background(), t.TempDir())
			require.NoError(t, err)
			domain, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			backend := &protectedSnapshotFS{snapshotTestFS: &snapshotTestFS{Fs: remote}, domain: domain, entered: make(chan struct{}, 32), archived: make(chan struct{}, 1), retained: map[string]string{}}
			options := vfscommon.Opt
			options.CachePollInterval = 0
			release, err := platform.AcquireHistoryProtectionAt(context.Background(), domain, "cache-protection", false)
			require.NoError(t, err)
			defer release()
			wait, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			var c *Cache
			if mode == "managed" {
				c, err = NewManaged(wait, backend, &options, nil, nil)
			} else {
				c, err = New(wait, backend, &options, nil)
			}
			if c != nil {
				defer c.CleanUp()
			}
			entries, readErr := os.ReadDir(cacheDir)
			require.NoError(t, readErr)
			require.Empty(t, entries, "constructor created reference roots before account admission")
			require.ErrorIs(t, err, context.DeadlineExceeded)
		})
	}
}
