package manager

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/rclone/rclone/internal/bridge/store"
)

type rootResumeRequest struct {
	Domain string
	Owner  ownership
	Mode   string
}
type rootResumeResult struct {
	Fault     string
	Catalogue historyRootCatalogue
}

func TestHistoryRootResumeCrashHelper(t *testing.T) {
	path := os.Getenv("DRIVEBRIDGE_ROOT_RESUME_REQUEST")
	if path == "" {
		t.Skip("subprocess helper")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var request rootResumeRequest
	if err = json.Unmarshal(raw, &request); err != nil {
		t.Fatal(err)
	}
	m := &Manager{domain: request.Domain, options: Options{ConfigFile: request.Owner.ConfigFile}}
	ctx := context.Background()
	name := m.historyRootCataloguePath(request.Owner.Scope.IdentityHash)
	if strings.HasPrefix(request.Mode, "first_") {
		reached := false
		_, err = m.withHistoryRoots(ctx, request.Owner.Scope.IdentityHash, true, func(c *historyRootCatalogue) (bool, error) {
			c.Roots = append(c.Roots, historyRoot{Owner: request.Owner, State: "pending", InitialAbsent: true})
			want := *c
			want.Revision++
			fault := m.historyRootLineagePath(request.Owner.Scope.IdentityHash) + ".anchor"
			if request.Mode == "first_head" {
				fault = m.historyRootLineagePath(request.Owner.Scope.IdentityHash) + ".head"
			}
			if e := platform.EnsurePrivateDir(filepath.Dir(fault)); e != nil {
				return false, e
			}
			if e := os.Mkdir(fault, 0700); e != nil {
				return false, e
			}
			if e := atomicJSON(path+".result", rootResumeResult{Fault: fault, Catalogue: want}); e != nil {
				return false, e
			}
			reached = true
			return true, nil
		})
		if !reached || err == nil {
			t.Fatalf("did not reach original first-publication fault: %v", err)
		}
		os.Exit(78)
	}
	ctx, release, err := platform.AdmitHistoryProtection(ctx, m.domain, request.Owner.Scope.IdentityHash, true)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	lock, err := privateLock(name + ".lock")
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	ok, err := lock.TryLockContext(ctx, time.Millisecond)
	if err != nil || !ok {
		t.Fatal("original catalogue lock", err)
	}
	mirror := m.historyRootLineagePath(request.Owner.Scope.IdentityHash)
	j, err := loadHistoryRootJournal(ctx, mirror, request.Owner.Scope.IdentityHash)
	if err != nil {
		t.Fatal(err)
	}
	fault := name + ".head"
	if request.Mode == "copy_record" {
		fault = filepath.Join(name+".checkpoints", j.Tip+".json")
	}
	if err = platform.EnsurePrivateDir(filepath.Dir(fault)); err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(fault, 0700); err != nil {
		t.Fatal(err)
	}
	if err = atomicJSON(path+".result", rootResumeResult{Fault: fault, Catalogue: j.Records[j.Tip].Catalogue}); err != nil {
		t.Fatal(err)
	}
	if err = copyHistoryRootJournal(ctx, mirror, name, j); err == nil {
		t.Fatal("copy ignored actual destination fault")
	}
	os.Exit(79)
}

func runRootResumeCrash(t *testing.T, m *Manager, owner ownership, mode string) rootResumeResult {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	request := filepath.Join(dir, "request.json")
	if err = atomicJSON(request, rootResumeRequest{Domain: m.domain, Owner: owner, Mode: mode}); err != nil {
		t.Fatal(err)
	}
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(binary, "-test.run=^TestHistoryRootResumeCrashHelper$")
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "TMPDIR=" + t.TempDir(), "DRIVEBRIDGE_ROOT_RESUME_REQUEST=" + request}
	output, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	code := 79
	if strings.HasPrefix(mode, "first_") {
		code = 78
	}
	if !errors.As(err, &exit) || exit.ExitCode() != code {
		t.Fatalf("child did not reach actual publisher/copy failure: %v %s", err, output)
	}
	var result rootResumeResult
	if _, err = readHistoryRootJSON(request+".result", &result); err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(result.Fault); err != nil {
		t.Fatal(err)
	} // Remove ONLY the owned injected fault, not failed publication evidence.
	return result
}

func TestHistoryRootFirstPublicationActualProcessResume(t *testing.T) {
	for _, mode := range []string{"first_anchor", "first_head"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			m, owner := historyStoreOwner(t)
			result := runRootResumeCrash(t, m, owner, mode)
			got, err := m.historyRootSnapshot(ctx, owner.Scope.IdentityHash)
			if err != nil || !reflect.DeepEqual(got, result.Catalogue) {
				t.Fatalf("first publication did not resume original instance/intent: %+v %v", got, err)
			}
			s, err := m.openHistoryStore(ctx, owner, store.Options{}, true)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if r, present, err := readHistoryRootSourceReceipt(owner); err != nil || !present || r.Instance != result.Catalogue.Instance {
				t.Fatal("recovered initial absence could not complete original producer handshake", r, err)
			}
		})
	}
}

func TestHistoryRootCopyActualProcessResumePreservesOriginalProducers(t *testing.T) {
	for _, mode := range []string{"copy_head", "copy_record"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			m, first := historyStoreOwner(t)
			second := first
			second.Root = filepath.Join(filepath.Dir(filepath.Dir(first.Root)), "original-other", "mounts", string(first.Scope.MountID))
			second.VFSRoot = filepath.Join(second.Root, "vfs")
			owners := []ownership{first, second}
			entries := make([]model.Entry, 2)
			jobs := make([]model.Job, 2)
			sources := make([]string, 2)
			databases := make([][]byte, 2)
			for i, owner := range owners {
				s, err := m.openHistoryStore(ctx, owner, store.Options{}, true)
				if err != nil {
					t.Fatal(err)
				}
				e, err := s.EnsureEntry(ctx, "accepted.txt", model.KindFile)
				if err != nil {
					t.Fatal(err)
				}
				e, job, err := s.Stage(ctx, e.ID, nil, strings.NewReader(owner.Root))
				if err != nil {
					t.Fatal(err)
				}
				p, err := s.HistoryProtection(ctx)
				if err != nil {
					t.Fatal(err)
				}
				entries[i], jobs[i], sources[i] = e, job, p.Source
				if err = s.Close(); err != nil {
					t.Fatal(err)
				}
				databases[i], err = os.ReadFile(filepath.Join(owner.Root, "store.db"))
				if err != nil {
					t.Fatal(err)
				}
			}
			name := m.historyRootCataloguePath(first.Scope.IdentityHash)
			removeRootJournal(t, name)
			result := runRootResumeCrash(t, m, first, mode)
			got, err := m.historyRootSnapshot(ctx, first.Scope.IdentityHash)
			if err != nil || !reflect.DeepEqual(got, result.Catalogue) {
				t.Fatalf("partial copy did not resume complete original membership: %+v %v", got, err)
			}
			for i, owner := range owners {
				raw, err := os.ReadFile(filepath.Join(owner.Root, "store.db"))
				if err != nil || !bytes.Equal(raw, databases[i]) {
					t.Fatal("metadata recovery changed original producer bytes", err)
				}
				s, err := m.openHistoryStore(ctx, owner, store.Options{}, false)
				if err != nil {
					t.Fatal(err)
				}
				p, err := s.HistoryProtection(ctx)
				if err != nil || p.Source != sources[i] {
					t.Fatal("original source changed", p, err)
				}
				pending, err := s.Pending(ctx)
				if err != nil || len(pending) != 1 || pending[0].ID != jobs[i].ID {
					t.Fatal("accepted original job changed", pending, err)
				}
				body, err := s.ReadBlob(ctx, entries[i].Local)
				if err != nil {
					t.Fatal(err)
				}
				raw, err = io.ReadAll(body)
				body.Close()
				if err != nil || string(raw) != owner.Root {
					t.Fatal("accepted original body changed", err)
				}
				if err = s.Close(); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
