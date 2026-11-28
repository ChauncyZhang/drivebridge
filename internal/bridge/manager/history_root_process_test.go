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
	"testing"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
)

type rootCrashRequest struct {
	Domain    string
	Name      string
	Mode      string
	Catalogue historyRootCatalogue
}

func TestHistoryRootCheckpointCrashHelper(t *testing.T) {
	path := os.Getenv("DRIVEBRIDGE_ROOT_CRASH_REQUEST")
	if path == "" {
		t.Skip("subprocess helper")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var request rootCrashRequest
	if err = json.Unmarshal(raw, &request); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	j, err := loadHistoryRootJournal(ctx, request.Name, request.Catalogue.IdentityHash)
	if err != nil {
		t.Fatal(err)
	}
	if !validHistoryRootSuccessor(j.Records[j.Tip].Catalogue, request.Catalogue) {
		t.Fatal("invalid original successor")
	}
	m := &Manager{domain: request.Domain}
	if request.Mode == "mirror_only" {
		if _, err = publishHistoryRootCheckpoint(ctx, m.historyRootLineagePath(request.Catalogue.IdentityHash), request.Catalogue, j.Tip, nil, nil); err != nil {
			t.Fatal(err)
		}
		os.Exit(77)
	}
	hash, err := m.publishHistoryRootCheckpoint(ctx, request.Name, request.Catalogue, j.Tip, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if request.Mode == "origin_only" {
		err = atomicJSON(request.Name+".origin", historyRootOrigin{Schema: request.Catalogue.Schema, IdentityHash: request.Catalogue.IdentityHash, Instance: request.Catalogue.Instance, Revision: request.Catalogue.Revision, Checkpoint: hash})
	} else if request.Mode == "pair" {
		err = publishHistoryRootPair(request.Name, request.Catalogue, hash)
	}
	if err != nil {
		t.Fatal(err)
	}
	os.Exit(76) // No defers, Close, or successful caller reply.
}

func TestHistoryRootCheckpointActualProcessRestart(t *testing.T) {
	for _, mode := range []string{"mirror_only", "checkpoint", "origin_only", "pair"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			m, o := historyStoreOwner(t)
			want, err := m.registerHistoryRoot(ctx, o)
			if err != nil {
				t.Fatal(err)
			}
			want.Revision++
			want.Roots[0].State, want.Roots[0].Source = "ready", uuid.NewString()
			name := m.historyRootCataloguePath(o.Scope.IdentityHash)
			requestDir, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			request := filepath.Join(requestDir, "request.json")
			if err = atomicJSON(request, rootCrashRequest{Domain: m.domain, Name: name, Mode: mode, Catalogue: want}); err != nil {
				t.Fatal(err)
			}
			binary, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(binary, "-test.run=^TestHistoryRootCheckpointCrashHelper$")
			cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "TMPDIR=" + t.TempDir(), "DRIVEBRIDGE_ROOT_CRASH_REQUEST=" + request}
			output, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			expectedExit := 76
			if mode == "mirror_only" {
				expectedExit = 77
			}
			if !errors.As(err, &exit) || exit.ExitCode() != expectedExit {
				t.Fatalf("child did not reach durable seam: %v %s", err, output)
			}
			got, err := m.historyRootSnapshot(ctx, o.Scope.IdentityHash)
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("process restart lost prepared original intent: %+v %v", got, err)
			}
			j, err := loadHistoryRootJournal(ctx, name, o.Scope.IdentityHash)
			if err != nil || len(j.Records) != 2 || j.Head != j.Tip {
				t.Fatal("restart duplicated/forgot checkpoint", j, err)
			}
		})
	}
}

type oldRootRequest struct {
	Domain string
	Owner  ownership
	Mode   string
}
type oldRootResult struct {
	Entry  model.Entry
	Job    model.Job
	Source string
}

func TestHistoryRootCheckpointsExactOldProducerAndReaderFloor(t *testing.T) {
	binary := os.Getenv("DRIVEBRIDGE_TEST_OLD_ROOT_BINARY")
	if binary == "" {
		t.Skip("exact previous manager binary required")
	}
	ctx := context.Background()
	m, o := historyStoreOwner(t)
	requestDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	request := filepath.Join(requestDir, "request.json")
	run := func(mode string, code int) {
		t.Helper()
		if err := atomicJSON(request, oldRootRequest{Domain: m.domain, Owner: o, Mode: mode}); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(binary, "-test.run=^TestOldRootProtocolProcess$")
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "TMPDIR=" + t.TempDir(), "DRIVEBRIDGE_OLD_ROOT_REQUEST=" + request}
		output, err := cmd.CombinedOutput()
		if code == 0 {
			if err != nil {
				t.Fatalf("old producer failed: %v %s", err, output)
			}
		} else {
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != code {
				t.Fatalf("old reader did not refuse new floor: %v %s", err, output)
			}
		}
	}
	run("produce", 0)
	var original oldRootResult
	if _, err := readHistoryRootJSON(request+".result", &original); err != nil {
		t.Fatal(err)
	}
	name := m.historyRootCataloguePath(o.Scope.IdentityHash)
	before, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	origin, err := os.ReadFile(name + ".origin")
	if err != nil {
		t.Fatal(err)
	}
	oldJournal, err := loadHistoryRootJournal(ctx, name, o.Scope.IdentityHash)
	if err != nil {
		t.Fatal(err)
	}
	oldRecords := map[string][]byte{}
	for hash := range oldJournal.Records {
		raw, err := os.ReadFile(filepath.Join(name+".checkpoints", hash+".json"))
		if err != nil {
			t.Fatal(err)
		}
		oldRecords[hash] = raw
	}
	s, err := m.openHistoryStore(ctx, o, store.Options{}, false)
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.HistoryProtection(ctx)
	if err != nil || p.Source != original.Source {
		t.Fatal("old original source changed", p, err)
	}
	jobs, err := s.Pending(ctx)
	if err != nil || len(jobs) != 1 || jobs[0].ID != original.Job.ID {
		t.Fatal("old accepted job changed", jobs, err)
	}
	body, err := s.ReadBlob(ctx, original.Entry.Local)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(body)
	body.Close()
	if err != nil || string(raw) != "original old root producer body" {
		t.Fatal("old body changed", err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	j, err := loadHistoryRootJournal(ctx, name, o.Scope.IdentityHash)
	if err != nil {
		t.Fatal(err)
	}
	if len(j.Records) != len(oldRecords)+1 || !bytes.Equal(j.Records[j.Tip].LegacyCatalogue, before) || !bytes.Equal(j.Records[j.Tip].LegacyOrigin, origin) {
		t.Fatal("old raw pair not preserved")
	}
	for hash, raw := range oldRecords {
		for _, root := range []string{name, m.historyRootLineagePath(o.Scope.IdentityHash)} {
			after, err := os.ReadFile(filepath.Join(root+".checkpoints", hash+".json"))
			if err != nil || !bytes.Equal(raw, after) {
				t.Fatal("old immutable checkpoint bytes changed", err)
			}
		}
	}
	upgraded, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	run("refuse", 75)
	after, err := os.ReadFile(name)
	if err != nil || !bytes.Equal(upgraded, after) {
		t.Fatal("old reader rewrote upgraded catalogue", err)
	}
}
