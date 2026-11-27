package overlay

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/fs"
	fsconfig "github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/object"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/rclone/rclone/internal/bridge/store"
	"github.com/rclone/rclone/lib/larkcli"
	"github.com/rclone/rclone/vfs"
	"github.com/rclone/rclone/vfs/vfscommon"
)

type protectionCatalogSource struct{ *fakeSource }

func (s protectionCatalogSource) accountDirectories(context.Context) ([]accountDirectory, error) {
	return []accountDirectory{{remote: "", token: "root", items: []larkcli.DriveItem{{Token: "catalog-entry", Name: "catalog.txt", Type: "file", ParentToken: "root"}}}}, nil
}

func protectedOverlay(t *testing.T) (*Fs, *store.Store, *fakeSource, string, string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	domain := filepath.Join(filepath.Dir(root), filepath.Base(root)+"-account-domain")
	scope := store.Scope{ProfileID: model.ProfileID(uuid.NewString()), MountID: model.MountID(uuid.NewString()), RemoteID: model.RemoteID(uuid.NewString()), IdentityHash: "overlay-protection", FolderToken: "root"}
	s, err := store.OpenProtected(ctx, root, scope, domain, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	source := &fakeSource{bodies: map[string]string{}, docs: map[string]string{}}
	raw, err := New(Dependencies{Store: s, Source: source, ProfileID: scope.ProfileID, MountID: scope.MountID})
	if err != nil {
		t.Fatal(err)
	}
	f := raw.(*Fs)
	t.Cleanup(func() { _ = f.Shutdown(ctx) })
	return f, s, source, root, domain
}

func protectedOverlaySnapshot(t *testing.T, s *store.Store, root string) model.HistoryProtectionSnapshot {
	t.Helper()
	scope, err := s.Scope(ctx)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(scope)
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.Sum256(raw)
	read, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	out, err := s.HistoryProtectionSnapshot(read, model.HistoryProtectionRequest{ProfileID: scope.ProfileID, MountID: scope.MountID, IdentityHash: scope.IdentityHash, Root: root, ScopeHash: hex.EncodeToString(h[:]), Fence: uuid.NewString()})
	if err != nil {
		t.Fatal("blocked producer prevented read-only snapshot", err)
	}
	return out
}

func TestProtectedOverlayAdmissionPrecedesLocalLocks(t *testing.T) {
	for _, op := range []string{"update", "modtime", "rename", "refresh", "catalog", "materialize", "directory-batch", "media"} {
		t.Run(op, func(t *testing.T) {
			f, s, source, root, domain := protectedOverlay(t)
			o := put(t, f, "note.txt", "before").(*Object)
			var mediaEntry model.Entry
			if op == "media" {
				f.source = &assetSource{Source: source, body: "image bytes"}
				mediaEntry = acceptAssets(t, s, "manual.md", "doc", "1", []model.DocAsset{{Token: "image", Path: assetPath("image")}})
			}
			if op == "catalog" {
				f.source = protectionCatalogSource{source}
			}
			if op == "materialize" {
				if _, err := s.ObserveEntry(ctx, store.Observation{Remote: "remote.bin", Kind: model.KindFile, Token: "remote-resource"}); err != nil {
					t.Fatal(err)
				}
			}
			before := protectedOverlaySnapshot(t, s, root)
			release, err := platform.AcquireHistoryProtectionAt(ctx, domain, f.scope.IdentityHash, false)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			wait, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				switch op {
				case "update":
					done <- o.Update(wait, strings.NewReader("after"), object.NewStaticObjectInfo("note.txt", time.Now(), 5, true, nil, f))
				case "modtime":
					done <- o.SetModTime(wait, time.Now())
				case "rename":
					_, err := f.BeginManagedRename(wait, "note.txt", "renamed.txt")
					done <- err
				case "refresh":
					done <- f.RefreshDirectory(wait, "")
				case "catalog":
					done <- f.RefreshCatalog(wait)
				case "materialize":
					_, err := f.MaterializeManaged(wait, "remote.bin")
					done <- err
				case "directory-batch":
					done <- f.WarmDirectories(wait)
				case "media":
					done <- f.ensureDocImages(wait, mediaEntry)
				}
			}()
			finished := false
			defer func() {
				cancel()
				release()
				if !finished {
					select {
					case <-done:
					case <-time.After(2 * time.Second):
						t.Error("overlay producer did not drain")
					}
				}
			}()
			for i := 0; i < 5; i++ {
				select {
				case err := <-done:
					finished = true
					t.Fatal("operation crossed profile barrier", err)
				case <-time.After(15 * time.Millisecond):
				}
				if !o.mu.TryLock() {
					t.Fatal("blocked producer retained Object.mu")
				}
				o.mu.Unlock()
				if !f.listMu.TryLock() {
					t.Fatal("blocked producer retained listMu")
				}
				f.listMu.Unlock()
				if !f.warmMu.TryLock() {
					t.Fatal("blocked producer retained warmMu")
				}
				f.warmMu.Unlock()
				f.materialMu.Lock()
				n := len(f.materializing)
				f.materialMu.Unlock()
				if n != 0 {
					t.Fatal("materialization registered before account admission", n)
				}
				f.docMediaMu.Lock()
				n = len(f.docMediaFlights)
				f.docMediaMu.Unlock()
				if n != 0 {
					t.Fatal("media flight registered before account admission", n)
				}
				f.refreshMu.Lock()
				n = len(f.refreshing)
				f.refreshMu.Unlock()
				if n != 0 {
					t.Fatal("refresh flight registered before account admission", n)
				}
				f.directorySchedule.mu.Lock()
				n = len(f.directorySchedule.active)
				f.directorySchedule.mu.Unlock()
				if n != 0 {
					t.Fatal("directory read registered before account admission", n)
				}
				if current := protectedOverlaySnapshot(t, s, root); current.Revision != before.Revision {
					t.Fatal("blocked producer changed accepted references")
				}
			}
			select {
			case err := <-done:
				finished = true
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatal(err)
				}
			case <-time.After(time.Second):
				t.Fatal("overlay producer ignored cancellation")
			}
			source.mu.Lock()
			lists := source.lists
			source.mu.Unlock()
			if lists != 0 {
				t.Fatal("blocked refresh reached source", lists)
			}
		})
	}
}

func TestProtectedOverlayPublicationWaitResumesLocalAcceptance(t *testing.T) {
	for _, operation := range []string{"update", "rename", "refresh"} {
		t.Run(operation, func(t *testing.T) {
			f, s, source, root, domain := protectedOverlay(t)
			o := put(t, f, "note.txt", "before").(*Object)
			source.items = []larkcli.DriveItem{{Token: "new-resource", Name: "new.bin", Type: "file", ParentToken: "root"}}
			before := protectedOverlaySnapshot(t, s, root)
			release, err := platform.AcquireHistoryProtectionAt(ctx, domain, f.scope.IdentityHash, false)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			wait, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				switch operation {
				case "update":
					done <- o.Update(wait, strings.NewReader("after"), object.NewStaticObjectInfo("note.txt", time.Now(), 5, true, nil, f))
				case "rename":
					id, err := f.BeginManagedRename(wait, "note.txt", "renamed.txt")
					if err == nil {
						_, err = f.RenameManaged(wait, id)
					}
					if err == nil {
						err = f.FinishManagedRename(wait, id)
					}
					done <- err
				case "refresh":
					done <- f.RefreshDirectory(wait, "")
				}
			}()
			finished := false
			defer func() {
				cancel()
				release()
				if !finished {
					select {
					case <-done:
					case <-time.After(2 * time.Second):
						t.Error("resuming producer did not drain")
					}
				}
			}()
			select {
			case err := <-done:
				finished = true
				t.Fatal("producer crossed publication", err)
			case <-time.After(50 * time.Millisecond):
			}
			if got := protectedOverlaySnapshot(t, s, root); got.Revision != before.Revision {
				t.Fatal("producer committed during publication")
			}
			release()
			select {
			case err = <-done:
				finished = true
				if err != nil {
					t.Fatal("producer failed after publication released", err)
				}
			case <-wait.Done():
				t.Fatal("producer failed to resume", wait.Err())
			}
			if got := protectedOverlaySnapshot(t, s, root); got.Revision <= before.Revision {
				t.Fatal("successful producer lacked accepted revision")
			}
			switch operation {
			case "update":
				if got := body(t, o); got != "after" {
					t.Fatal(got)
				}
			case "rename":
				if _, err := s.EntryByRemote(ctx, "renamed.txt"); err != nil {
					t.Fatal(err)
				}
			case "refresh":
				if _, err := s.EntryByRemote(ctx, "new.bin"); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestProtectedOverlayExposesReferenceAdmissionForVFS(t *testing.T) {
	f, _, _, _, domain := protectedOverlay(t)
	backend, ok := any(f).(interface {
		AdmitHistoryReferences(context.Context) (context.Context, func(), error)
	})
	if !ok {
		t.Fatal("managed backend does not expose account reference admission")
	}
	release, err := platform.AcquireHistoryProtectionAt(ctx, domain, f.scope.IdentityHash, false)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	wait, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	_, finish, err := backend.AdmitHistoryReferences(wait)
	if finish != nil {
		finish()
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("managed admission bypassed protected Store scope", err)
	}
}

type observedProtectedOverlay struct {
	*Fs
	entered chan struct{}
}

func (f observedProtectedOverlay) AdmitHistoryReferences(ctx context.Context) (context.Context, func(), error) {
	f.entered <- struct{}{}
	return f.Fs.AdmitHistoryReferences(ctx)
}
func (f observedProtectedOverlay) BeginManagedRename(ctx context.Context, src, dst string) (string, error) {
	f.entered <- struct{}{}
	return f.Fs.BeginManagedRename(ctx, src, dst)
}

func TestProtectedOverlayVFSCompositionKeepsPublicationPathAvailable(t *testing.T) {
	f, s, _, _, domain := protectedOverlay(t)
	put(t, f, "note.txt", "accepted before rename")
	previous := fsconfig.GetCacheDir()
	if err := fsconfig.SetCacheDir(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fsconfig.SetCacheDir(previous) })
	observed := observedProtectedOverlay{Fs: f, entered: make(chan struct{}, 16)}
	options := vfscommon.Opt
	options.CachePollInterval = 0
	managed, err := vfs.NewManaged(ctx, observed, &options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { managed.Shutdown() })
	if _, err = managed.StatMetadata("note.txt"); err != nil {
		t.Fatal(err)
	}
	for len(observed.entered) > 0 {
		<-observed.entered
	}
	wait, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	owner, release, err := platform.AdmitHistoryProtection(wait, domain, f.scope.IdentityHash, false)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	done := make(chan error, 1)
	go func() { done <- managed.Rename("note.txt", "renamed.txt") }()
	finished := false
	defer func() {
		release()
		if !finished {
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Error("composed rename did not drain")
			}
		}
	}()
	select {
	case <-observed.entered:
	case err := <-done:
		finished = true
		t.Fatal("rename bypassed admission", err)
	case <-wait.Done():
		t.Fatal(wait.Err())
	}
	// The actual protected overlay and cache are used here. The coordinator's
	// existing exclusive context permits a local publication on the same path.
	if err = managed.TryExternalUpdate(owner, "note.txt", func() (fs.Object, error) { return f.NewObject(owner, "note.txt") }); err != nil {
		t.Fatal("blocked rename retained path needed by publication", err)
	}
	release()
	select {
	case err = <-done:
		finished = true
		if err != nil {
			t.Fatal(err)
		}
	case <-wait.Done():
		t.Fatal("rename did not resume", wait.Err())
	}
	entry, err := s.EntryByRemote(ctx, "renamed.txt")
	if err != nil || entry.Visible == "" {
		t.Fatal(entry, err)
	}
	o, err := f.NewObject(ctx, "renamed.txt")
	if err != nil {
		t.Fatal(err)
	}
	if got := body(t, o); got != "accepted before rename" {
		t.Fatal(got)
	}
}
