package manager

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/rclone/rclone/internal/bridge/store"
)

func snapshotFixture(t *testing.T) (*Manager, ownership, *store.Store) {
	t.Helper()
	m, id, _, _ := fixture(t, nil)
	spec, err := m.spec(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	o := ownershipFor(m.options.ConfigFile, spec)
	s, err := store.OpenProtected(context.Background(), o.Root, o.Scope, m.domain, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return m, o, s
}

func snapshotOwnerRequest(t *testing.T, o ownership, s *store.Store) model.HistoryProtectionRequest {
	t.Helper()
	p, err := s.HistoryProtection(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return historyOwnerSnapshotRequest(o, uuid.NewString(), p.Source)
}

func TestHistorySnapshotAuthenticatedWorkerDoesNotReenterAccountBarrier(t *testing.T) {
	m, o, s := snapshotFixture(t)
	ctx := context.Background()
	spec, err := m.spec(ctx, o.Scope.MountID)
	if err != nil {
		t.Fatal(err)
	}
	w := &worker{manager: m, spec: spec, instance: uuid.NewString(), services: &workerServices{store: s}, ready: true}
	closeServer, err := m.serveWorker(w)
	if err != nil {
		t.Fatal(err)
	}
	defer closeServer()
	req := snapshotOwnerRequest(t, o, s)
	want, err := s.HistoryProtectionSnapshot(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	owned, release, err := platform.AdmitHistoryProtection(ctx, m.domain, o.Scope.IdentityHash, false)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	limited, cancel := context.WithTimeout(owned, time.Second)
	defer cancel()
	got, err := m.snapshotHistoryOwner(limited, o, req)
	if err != nil || got.Offline || got.WorkerInstance != w.instance || !reflect.DeepEqual(got.Snapshot, want) {
		t.Fatalf("authenticated snapshot failed: %+v %v", got, err)
	}
	// The request is POST-only and bound to the worker's immutable live scope,
	// independent of the current config's mutable profile/root.
	for _, field := range []string{"method", "mount", "profile", "identity", "root", "scope", "fence", "source", "instance"} {
		t.Run(field, func(t *testing.T) {
			bad := req
			switch field {
			case "mount":
				bad.MountID = model.MountID(uuid.NewString())
			case "profile":
				bad.ProfileID = model.ProfileID(uuid.NewString())
			case "identity":
				bad.IdentityHash = "other-account"
			case "root":
				bad.Root = filepath.Dir(o.Root)
			case "scope":
				bad.ScopeHash = "other-scope"
			case "fence":
				bad.Fence = ""
			case "source":
				bad.ExpectedSource = uuid.NewString()
			case "instance":
				bad.ExpectedInstance = uuid.NewString()
			}
			var reply model.HistoryProtectionSnapshot
			var input any = bad
			if field == "method" {
				input = nil
			}
			if err := m.call(limited, o.Scope.MountID, "/history/protection-snapshot", input, &reply); err == nil {
				t.Fatal("invalid worker snapshot request accepted")
			}
		})
	}
}

func TestHistorySnapshotUnreachableWorkerRequiresBothOriginalOwners(t *testing.T) {
	for _, owner := range []string{"runtime", "store", "offline"} {
		t.Run(owner, func(t *testing.T) {
			m, o, s := snapshotFixture(t)
			req := snapshotOwnerRequest(t, o, s)
			want, err := s.HistoryProtectionSnapshot(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			var unlock func()
			if owner == "runtime" {
				if err = s.Close(); err != nil {
					t.Fatal(err)
				}
				l, err := privateLock(m.runtimeLockPath(o.Scope.MountID))
				if err != nil {
					t.Fatal(err)
				}
				ok, err := l.TryLock()
				if err != nil || !ok {
					t.Fatal(ok, err)
				}
				unlock = func() { _ = l.Unlock() }
				defer unlock()
			} else if owner == "offline" {
				if err = s.Close(); err != nil {
					t.Fatal(err)
				}
			}
			owned, release, err := platform.AdmitHistoryProtection(context.Background(), m.domain, o.Scope.IdentityHash, false)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			limited, cancel := context.WithTimeout(owned, time.Second)
			defer cancel()
			got, err := m.snapshotHistoryOwner(limited, o, req)
			if owner == "offline" {
				if err != nil || !got.Offline || got.WorkerInstance != "" || !reflect.DeepEqual(got.Snapshot, want) {
					t.Fatalf("offline snapshot: %+v %v", got, err)
				}
			} else if !errors.Is(err, ErrHistoryProtectionSnapshot) || historyError(err) != "waiting_protection_snapshot" {
				t.Fatalf("unreachable live %s owner was bypassed: %+v %v", owner, got, err)
			}
		})
	}
}

func TestHistorySnapshotHistoricalOwnerUsesRecordedRootAndConfig(t *testing.T) {
	m, o, s := snapshotFixture(t)
	req := snapshotOwnerRequest(t, o, s)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	// A different manager config/profile and state root cannot redirect this
	// historical record into the current mutable config's Store.
	other, _, _, _ := fixture(t, nil)
	other.domain = m.domain
	got, err := other.snapshotHistoryOwner(context.Background(), o, req)
	if err != nil || !got.Offline || got.Snapshot.Root != o.Root || got.Snapshot.ProfileID != o.Scope.ProfileID {
		t.Fatalf("historical owner redirected: %+v %v", got, err)
	}
	if err = os.Remove(filepath.Join(o.Root, "store.db")); err != nil {
		t.Fatal(err)
	}
	if _, err = other.snapshotHistoryOwner(context.Background(), o, req); !errors.Is(err, ErrHistoryProtectionSnapshot) {
		t.Fatalf("missing known historical root skipped: %v", err)
	}
	if _, err = os.Stat(filepath.Join(o.Root, "store.db")); !os.IsNotExist(err) {
		t.Fatalf("missing historical database recreated: %v", err)
	}
}

func TestHistorySnapshotRejectsAuthenticatedMismatchedReply(t *testing.T) {
	m, o, s := snapshotFixture(t)
	req := snapshotOwnerRequest(t, o, s)
	want, err := s.HistoryProtectionSnapshot(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	// The active Store remains owned. A malformed authenticated response must
	// fail closed, never be accepted or fall back to ordinary Store.Open.
	for _, field := range []string{"schema", "mount", "profile", "identity", "root", "scope", "fence", "source", "instance", "revision", "missing_body", "stale_instance"} {
		t.Run(field, func(t *testing.T) {
			bad := want
			request := req
			switch field {
			case "schema":
				bad.SchemaVersion = 0
			case "mount":
				bad.MountID = model.MountID(uuid.NewString())
			case "profile":
				bad.ProfileID = model.ProfileID(uuid.NewString())
			case "identity":
				bad.IdentityHash = "other-account"
			case "root":
				bad.Root = filepath.Dir(o.Root)
			case "scope":
				bad.ScopeHash = "other-scope"
			case "fence":
				bad.Fence = uuid.NewString()
			case "source":
				bad.Protection.Source = uuid.NewString()
			case "instance":
				bad.Instance = ""
			case "revision":
				bad.Revision = 0
			case "stale_instance":
				request.ExpectedInstance = uuid.NewString()
			}
			instance := uuid.NewString()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("X-DriveBridge-Instance") != instance || r.Header.Get("Authorization") != "Bearer "+strings.Repeat("a", 64) {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				var raw json.RawMessage
				if field != "missing_body" {
					raw, _ = json.Marshal(bad)
				}
				_ = json.NewEncoder(w).Encode(envelope{InstanceID: instance, PID: os.Getpid(), MountID: o.Scope.MountID, ConfigFile: o.ConfigFile, Ready: true, Data: raw})
			}))
			defer server.Close()
			if err := os.WriteFile(filepath.Join(o.Root, "ipc.key"), []byte(strings.Repeat("a", 64)), 0600); err != nil {
				t.Fatal(err)
			}
			if err := atomicJSON(filepath.Join(o.Root, "ipc.json"), endpoint{SchemaVersion: 1, MountID: o.Scope.MountID, ConfigFile: o.ConfigFile, InstanceID: instance, PID: os.Getpid(), Address: server.URL, KeyRef: "ipc.key"}); err != nil {
				t.Fatal(err)
			}
			if got, err := m.snapshotHistoryOwner(context.Background(), o, request); !errors.Is(err, ErrHistoryProtectionSnapshot) || got.Snapshot.Revision != 0 {
				t.Fatalf("invalid reply accepted: %+v %v", got, err)
			}
		})
	}
}

func TestHistorySnapshotSeesLateReferenceWhileWriterWaitsOutsideLocalLocks(t *testing.T) {
	m, o, s := snapshotFixture(t)
	ctx := context.Background()
	spec, err := m.spec(ctx, o.Scope.MountID)
	if err != nil {
		t.Fatal(err)
	}
	w := &worker{manager: m, spec: spec, instance: uuid.NewString(), services: &workerServices{store: s}, ready: true}
	closeServer, err := m.serveWorker(w)
	if err != nil {
		t.Fatal(err)
	}
	defer closeServer()
	e, err := s.EnsureEntry(ctx, "late.txt", model.KindFile)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.Stage(ctx, e.ID, nil, strings.NewReader("early accepted")); err != nil {
		t.Fatal(err)
	}
	req := snapshotOwnerRequest(t, o, s)
	early, err := m.snapshotHistoryOwner(ctx, o, req)
	if err != nil {
		t.Fatal(err)
	}
	laterEntry, _, err := s.Stage(ctx, e.ID, nil, strings.NewReader("late accepted before fence"))
	if err != nil {
		t.Fatal(err)
	}
	events, err := s.HistoryEvents(ctx, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	latest := events[len(events)-1]
	if latest.Bodies["local"] != laterEntry.Local {
		t.Fatal("original event does not prove latest body")
	}
	owned, release, err := platform.AdmitHistoryProtection(ctx, m.domain, o.Scope.IdentityHash, false)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	writerCtx, cancelWriter := context.WithTimeout(ctx, 8*time.Second)
	started, admitted := make(chan struct{}), make(chan struct{})
	type writeResult struct {
		entry model.Entry
		err   error
	}
	done := make(chan writeResult, 1)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		close(started)
		writer, releaseWriter, err := s.AdmitHistoryReferences(writerCtx)
		if err != nil {
			done <- writeResult{err: err}
			return
		}
		defer releaseWriter()
		close(admitted)
		entry, _, err := s.Stage(writer, e.ID, nil, strings.NewReader("after publication"))
		done <- writeResult{entry: entry, err: err}
	}()
	defer func() {
		cancelWriter()
		release()
		select {
		case <-finished:
		case <-time.After(time.Second):
			t.Error("writer did not drain")
		}
	}()
	<-started
	select {
	case <-admitted:
		t.Fatal("writer crossed exclusion")
	case result := <-done:
		t.Fatalf("writer stopped while waiting for admission: %v", result.err)
	case <-time.After(50 * time.Millisecond):
	}
	limited, cancel := context.WithTimeout(owned, time.Second)
	defer cancel()
	current, err := m.snapshotHistoryOwner(limited, o, historyOwnerSnapshotRequest(o, uuid.NewString(), req.ExpectedSource))
	if err != nil || current.Snapshot.Instance != early.Snapshot.Instance || current.Snapshot.Revision <= early.Snapshot.Revision {
		t.Fatalf("late snapshot blocked/stale: %+v %v", current, err)
	}
	contains := func(ids []string, id string) bool {
		for _, v := range ids {
			if v == id {
				return true
			}
		}
		return false
	}
	if contains(early.Snapshot.Protection.Versions, latest.ID) || !contains(current.Snapshot.Protection.Versions, latest.ID) {
		t.Fatal("early snapshot hid newly accepted original reference")
	}
	select {
	case <-admitted:
		t.Fatal("writer acquired the account while the snapshot was in progress")
	default:
	}
	release()
	// Time the lock handoff independently of the durable blob and database
	// flushes. A slow Windows volume must not be reported as a lock stall.
	select {
	case <-admitted:
	case <-time.After(time.Second):
		t.Fatal("writer did not acquire admission after the exclusive release")
	}
	select {
	case result := <-done:
		if result.err != nil {
			t.Fatal("writer acquired admission but could not commit", result.err)
		}
		committed, err := s.Entry(ctx, e.ID)
		if err != nil || committed != result.entry || committed.Local == laterEntry.Local || committed.Generation <= laterEntry.Generation {
			t.Fatal("writer admission did not produce a new durable local revision", committed, err)
		}
	case <-writerCtx.Done():
		t.Fatal("writer acquired admission but durable save timed out", writerCtx.Err())
	}
}

func TestHistorySnapshotWaitClassificationSurvivesIPC(t *testing.T) {
	err := errors.Join(ErrHistoryProtectionSnapshot, store.ErrLocked)
	info := ErrorInfo(err)
	if info.Code != "waiting_protection_snapshot" || !info.Retryable || ExitCode(err) != 6 || !errors.Is(info, ErrHistoryProtectionSnapshot) || info.Message == info.Code {
		t.Fatalf("snapshot wait misclassified: %+v exit%d", info, ExitCode(err))
	}
}
