package vfs

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	fsconfig "github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/rclone/rclone/vfs/vfscommon"
	"github.com/stretchr/testify/require"
)

func protectedManagedCacheDirectory(t *testing.T) {
	t.Helper()
	previous := fsconfig.GetCacheDir()
	require.NoError(t, fsconfig.SetCacheDir(t.TempDir()))
	t.Cleanup(func() { require.NoError(t, fsconfig.SetCacheDir(previous)) })
}

// The original backend transaction is fenced just as the protected overlay is.
// The test observes the actual VFS reservation made before reaching that fence.
type protectedManagedTestFS struct {
	*managedTestFS
	domain  string
	entered chan struct{}
}

type protectedManagedTestObject struct {
	fs.Object
	backend *protectedManagedTestFS
}

func (o *protectedManagedTestObject) Remove(ctx context.Context) error {
	ctx, release, err := o.backend.AdmitHistoryReferences(ctx)
	if err != nil {
		return err
	}
	defer release()
	return o.Object.Remove(ctx)
}
func (f *protectedManagedTestFS) NewObject(ctx context.Context, name string) (fs.Object, error) {
	o, err := f.managedTestFS.NewObject(ctx, name)
	if err != nil {
		return nil, err
	}
	return &protectedManagedTestObject{o, f}, nil
}
func (f *protectedManagedTestFS) List(ctx context.Context, name string) (fs.DirEntries, error) {
	entries, err := f.managedTestFS.List(ctx, name)
	for i, entry := range entries {
		if o, ok := entry.(fs.Object); ok {
			entries[i] = &protectedManagedTestObject{o, f}
		}
	}
	return entries, err
}
func (f *protectedManagedTestFS) Rmdir(ctx context.Context, name string) error {
	ctx, release, err := f.AdmitHistoryReferences(ctx)
	if err != nil {
		return err
	}
	defer release()
	return f.Fs.Rmdir(ctx, name)
}
func (f *protectedManagedTestFS) ValidateManagedRemove(ctx context.Context, name string) error {
	_, release, err := f.AdmitHistoryReferences(ctx)
	if err != nil {
		return err
	}
	defer release()
	return nil
}

func (f *protectedManagedTestFS) AdmitHistoryReferences(ctx context.Context) (context.Context, func(), error) {
	select {
	case f.entered <- struct{}{}:
	default:
	}
	return platform.AdmitHistoryProtection(ctx, f.domain, "vfs-protection", true)
}
func (f *protectedManagedTestFS) BeginManagedRename(ctx context.Context, src, dst string) (string, error) {
	ctx, release, err := f.AdmitHistoryReferences(ctx)
	if err != nil {
		return "", err
	}
	defer release()
	return f.managedTestFS.BeginManagedRename(ctx, src, dst)
}
func (f *protectedManagedTestFS) Mkdir(ctx context.Context, name string) error {
	ctx, release, err := f.AdmitHistoryReferences(ctx)
	if err != nil {
		return err
	}
	defer release()
	return f.Fs.Mkdir(ctx, name)
}
func (f *protectedManagedTestFS) MaterializeManaged(ctx context.Context, name string) (fs.Object, error) {
	ctx, release, err := f.AdmitHistoryReferences(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	return f.managedTestFS.MaterializeManaged(ctx, name)
}

func TestProtectedManagedAdmissionPrecedesPathReservations(t *testing.T) {
	for _, op := range []string{"rename", "mkdir", "materialize", "publication", "open", "unlink", "rmdir", "remove-all", "delete-check"} {
		t.Run(op, func(t *testing.T) {
			protectedManagedCacheDirectory(t)
			root := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(root, "file"), []byte("before"), 0600))
			if op == "rmdir" || op == "remove-all" {
				require.NoError(t, os.Mkdir(filepath.Join(root, "folder"), 0700))
				if op == "remove-all" {
					require.NoError(t, os.WriteFile(filepath.Join(root, "folder", "child"), []byte("child"), 0600))
				}
			}
			remote, err := fs.NewFs(context.Background(), root)
			require.NoError(t, err)
			domain, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			backend := &protectedManagedTestFS{managedTestFS: &managedTestFS{Fs: remote, unknown: true}, domain: domain, entered: make(chan struct{}, 8)}
			if op == "unlink" || op == "rmdir" || op == "remove-all" || op == "delete-check" {
				backend.unknown = false
			}
			opt := vfscommon.Opt
			opt.CachePollInterval = 0
			v, err := NewManaged(context.Background(), backend, &opt)
			require.NoError(t, err)
			t.Cleanup(func() { cleanupVFS(t, v) })
			nodes, err := v.root.ReadDirAll()
			require.NoError(t, err)
			var node Node
			for _, n := range nodes {
				if n.Name() == "file" {
					node = n
				}
			}
			require.NotNil(t, node)
			for len(backend.entered) > 0 {
				<-backend.entered
			}
			release, err := platform.AcquireHistoryProtectionAt(context.Background(), domain, "vfs-protection", false)
			require.NoError(t, err)
			defer release()
			done := make(chan error, 1)
			go func() {
				switch op {
				case "rename":
					done <- v.Rename("file", "renamed")
				case "mkdir":
					done <- v.Mkdir("new", os.FileMode(0755))
				case "materialize":
					done <- node.(*File).MaterializeManaged(context.Background())
				case "open":
					h, err := node.Open(os.O_RDONLY)
					if err == nil {
						err = h.Close()
					}
					done <- err
				case "unlink":
					done <- node.Remove()
				case "rmdir":
					done <- v.Remove("folder")
				case "remove-all":
					for _, n := range nodes {
						if n.Name() == "folder" {
							done <- n.RemoveAll()
							return
						}
					}
					done <- ENOENT
				case "delete-check":
					done <- v.CheckManagedDelete("file")
				case "publication":
					done <- v.TryExternalUpdate(context.Background(), "file", func() (fs.Object, error) {
						ctx, finish, err := backend.AdmitHistoryReferences(context.Background())
						if err != nil {
							return nil, err
						}
						defer finish()
						return backend.NewObject(ctx, "file")
					})
				}
			}()
			finished := false
			defer func() {
				release()
				if !finished {
					select {
					case <-done:
					case <-time.After(3 * time.Second):
						t.Error("managed producer did not drain")
					}
				}
			}()
			select {
			case <-backend.entered:
			case err := <-done:
				finished = true
				t.Fatal("producer bypassed admission", err)
			case <-time.After(time.Second):
				t.Fatal("producer did not reach admission")
			}
			m := v.managed.Load()
			m.mu.Lock()
			reservations, handles := len(m.reservations), len(m.handles)
			m.mu.Unlock()
			if reservations != 0 || handles != 0 {
				t.Fatal("profile waiter retained managed path ownership", reservations, handles)
			}
			release()
			select {
			case err := <-done:
				finished = true
				require.NoError(t, err)
			case <-time.After(3 * time.Second):
				t.Fatal("managed producer did not resume")
			}
		})
	}
}

func TestProtectedManagedOpenReleasesAccountAdmissionBeforeHandleClose(t *testing.T) {
	protectedManagedCacheDirectory(t)
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "file"), []byte("before"), 0600))
	remote, err := fs.NewFs(context.Background(), root)
	require.NoError(t, err)
	domain, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	backend := &protectedManagedTestFS{managedTestFS: &managedTestFS{Fs: remote, unknown: true}, domain: domain, entered: make(chan struct{}, 8)}
	opt := vfscommon.Opt
	opt.CachePollInterval = 0
	v, err := NewManaged(context.Background(), backend, &opt)
	require.NoError(t, err)
	t.Cleanup(func() { cleanupVFS(t, v) })
	h, err := v.Open("file")
	require.NoError(t, err)
	defer h.Close()
	wait, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	release, err := platform.AcquireHistoryProtectionAt(wait, domain, "vfs-protection", false)
	require.NoError(t, err, "open read handle retained operation account admission")
	release()
	require.NoError(t, h.Close())
}
