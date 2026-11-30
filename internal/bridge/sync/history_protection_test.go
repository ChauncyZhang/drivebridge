package syncer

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
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/rclone/rclone/internal/bridge/store"
)

func protectedEngine(t *testing.T) (*store.Store, *Engine, *fixtureCloud, model.Entry, string) {
	t.Helper()
	_, e, c, en := setup(t, model.KindDocx)
	s, domain := protectExistingEngine(t, e, c)
	return s, e, c, en, domain
}
func protectExistingEngine(t *testing.T, e *Engine, c *fixtureCloud) (*store.Store, string) {
	t.Helper()
	old := e.store
	scope, err := old.Scope(bg)
	if err != nil {
		t.Fatal(err)
	}
	if err = old.Close(); err != nil {
		t.Fatal(err)
	}
	domain := filepath.Join(filepath.Dir(c.directory), filepath.Base(c.directory)+"-account-domain")
	s, err := store.OpenProtected(bg, c.directory, scope, domain, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	e.store = s
	e.deps.Store = s
	e.publisher = PublisherFunc(func(ctx context.Context, p model.PublishCandidate) error {
		_, err := s.CommitPublication(ctx, p)
		return err
	})
	return s, domain
}
func requireEngineSnapshot(t *testing.T, s *store.Store, root string) model.HistoryProtectionSnapshot {
	t.Helper()
	sc, err := s.Scope(bg)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(sc)
	h := sha256.Sum256(raw)
	ctx, cancel := context.WithTimeout(bg, time.Second)
	defer cancel()
	got, err := s.HistoryProtectionSnapshot(ctx, model.HistoryProtectionRequest{ProfileID: sc.ProfileID, MountID: sc.MountID, IdentityHash: sc.IdentityHash, Root: root, ScopeHash: hex.EncodeToString(h[:]), Fence: uuid.NewString()})
	if err != nil {
		t.Fatal("read-only snapshot blocked by producer", err)
	}
	return got
}
func TestProtectedEngineAdmissionPrecedesLocalSchedulingLocks(t *testing.T) {
	for _, operation := range []string{"sync", "background-sync", "refresh", "cycle", "namespace"} {
		t.Run(operation, func(t *testing.T) {
			s, e, c, en, domain := protectedEngine(t)
			if _, _, err := s.Stage(bg, en.ID, nil, strings.NewReader("# Title\n\nchanged\n")); err != nil {
				t.Fatal(err)
			}
			if operation == "namespace" {
				finishRecoveryNamespace(t, s, model.NamespaceOp{Kind: "mkdir", Dst: "protected-folder"})
			}
			scope, err := s.Scope(bg)
			if err != nil {
				t.Fatal(err)
			}
			release, err := platform.AcquireHistoryProtectionAt(bg, domain, scope.IdentityHash, false)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			// A pre-existing real entry gate lets the test observe ownership directly.
			entry := make(chan struct{}, 1)
			entry <- struct{}{}
			e.locks.Store(en.ID, entry)
			blocked, cancel := context.WithTimeout(bg, 500*time.Millisecond)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				switch operation {
				case "sync":
					done <- e.SyncEntry(blocked, en.ID)
				case "background-sync":
					done <- e.syncEntry(context.WithValue(blocked, quantumKey{}, dispatchQuantum{operations: 1, duration: time.Second}), en.ID, nil, true)
				case "refresh":
					done <- e.RefreshEntry(blocked, en.ID)
				case "cycle":
					done <- e.SyncNow(blocked)
				case "namespace":
					done <- e.syncNamespace(blocked)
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
						t.Error("producer did not drain")
					}
				}
			}()
			before := requireEngineSnapshot(t, s, c.directory)
			for i := 0; i < 5; i++ {
				select {
				case err := <-done:
					finished = true
					t.Fatalf("operation crossed held profile barrier: %v", err)
				case <-time.After(15 * time.Millisecond):
				}
				for name, ch := range map[string]chan struct{}{"entry": entry, "cycle": e.cycleGate, "namespace": e.namespaceGate} {
					select {
					case <-ch:
						ch <- struct{}{}
					default:
						t.Fatalf("%s held %s before account admission", operation, name)
					}
				}
				if current := requireEngineSnapshot(t, s, c.directory); current.Revision != before.Revision {
					t.Fatal("blocked operation committed new references")
				}
			}
			select {
			case err := <-done:
				finished = true
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatal("wrong publication wait result", err)
				}
			case <-time.After(time.Second):
				t.Fatal("producer ignored deadline")
			}
			if c.writes != 0 || c.creates != 0 {
				t.Fatal("blocked producer dispatched cloud mutation")
			}
		})
	}
}
func TestProtectedEngineKeepsAdmissionForAcceptedFileOperation(t *testing.T) {
	s, e, _, en, domain := protectedEngine(t)
	scope, _ := s.Scope(bg)
	entered := make(chan struct{})
	finish := make(chan struct{})
	e.deps.ShouldSync = func(ctx context.Context, _ model.EntryID) (bool, error) {
		close(entered)
		select {
		case <-finish:
			return false, nil
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
	ctx, cancel := context.WithTimeout(bg, 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- e.SyncEntry(ctx, en.ID) }()
	finished := false
	defer func() {
		if !finished {
			cancel()
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Error("file operation did not drain")
			}
		}
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	wait, stop := context.WithTimeout(bg, 100*time.Millisecond)
	release, err := platform.AcquireHistoryProtectionAt(wait, domain, scope.IdentityHash, false)
	stop()
	if release != nil {
		release()
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("file lock owner had no account protection", err)
	}
	close(finish)
	select {
	case err := <-done:
		finished = true
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	release, err = platform.AcquireHistoryProtectionAt(ctx, domain, scope.IdentityHash, false)
	if err != nil {
		t.Fatal("completed file operation leaked account admission", err)
	}
	release()
}
func TestProtectedEngineAccountAdmissionPrecedesAIPolicyLock(t *testing.T) {
	s, e, _, _, domain := protectedEngine(t)
	scope, _ := s.Scope(bg)
	entered := make(chan struct{}, 1)
	e.deps.AIAdmission = func(_ context.Context, fn func() error) error { entered <- struct{}{}; return fn() }
	release, err := platform.AcquireHistoryProtectionAt(bg, domain, scope.IdentityHash, false)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, cancel := context.WithTimeout(bg, 150*time.Millisecond)
	defer cancel()
	err = e.QuarantineAIRule(ctx, "missing-rule", "test")
	select {
	case <-entered:
		t.Fatal("AI policy lock entered before account admission")
	default:
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("policy operation did not wait for account publication", err)
	}
}
func TestProtectedEngineAICaptureReleasesAdmissionForModelWait(t *testing.T) {
	s, e, _, en, domain := protectedEngine(t)
	_, job, err := s.Stage(bg, en.ID, nil, strings.NewReader("local edit\n"))
	if err != nil {
		t.Fatal(err)
	}
	scope, _ := s.Scope(bg)
	settings := config.DefaultAISettings()
	settings.Mode = "auto"
	settings.PolicyRevision = 1
	settings.AllowedMounts = []model.MountID{scope.MountID}
	e.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }
	capture, err := e.CaptureAI(bg, model.AITarget{MountID: scope.MountID, EntryID: en.ID, JobID: job.ID, DiagnosticCycle: "capture"})
	if err != nil || capture.Expected.Bundle.ID == "" {
		t.Fatal("capture failed", err)
	}
	ctx, cancel := context.WithTimeout(bg, time.Second)
	defer cancel()
	release, err := platform.AcquireHistoryProtectionAt(ctx, domain, scope.IdentityHash, false)
	if err != nil {
		t.Fatal("capture retained account admission during model wait", err)
	}
	release()
	_, unlock, err := e.entryLock(ctx, en.ID)
	if err != nil {
		t.Fatal("capture retained entry lock", err)
	}
	unlock()
}

func TestProtectedEngineEntryWaitCancellationReleasesAdmission(t *testing.T) {
	s, e, _, en, domain := protectedEngine(t)
	entry := make(chan struct{}, 1)
	e.locks.Store(en.ID, entry)
	ctx, cancel := context.WithTimeout(bg, 100*time.Millisecond)
	defer cancel()
	_, unlock, err := e.entryLock(ctx, en.ID)
	if unlock != nil {
		unlock()
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("busy entry did not honor cancellation", err)
	}
	scope, _ := s.Scope(bg)
	ctx, cancel = context.WithTimeout(bg, time.Second)
	defer cancel()
	release, err := platform.AcquireHistoryProtectionAt(ctx, domain, scope.IdentityHash, false)
	if err != nil {
		t.Fatal("canceled entry waiter leaked profile admission", err)
	}
	release()
}

func TestProtectedEngineInheritedExclusiveAdmissionReachesPolicyTransaction(t *testing.T) {
	s, e, _, _, domain := protectedEngine(t)
	if err := s.PublishAIRules(bg, model.AIBundleRef{}, []model.AIRuleRecord{{Rule: model.AILearnedRule{ID: "protected-rule", Kind: "recovery"}}}); err != nil {
		t.Fatal(err)
	}
	scope, _ := s.Scope(bg)
	ctx, cancel := context.WithTimeout(bg, time.Second)
	defer cancel()
	ctx, release, err := platform.AdmitHistoryProtection(ctx, domain, scope.IdentityHash, false)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	called := 0
	e.deps.AIAdmission = func(_ context.Context, fn func() error) error { called++; return fn() }
	if err = e.QuarantineAIRule(ctx, "protected-rule", "test"); err != nil || called != 1 {
		t.Fatal("inherited owner did not reach original Store transaction", err, called)
	}
	rules, err := s.AIRules(ctx)
	if err != nil || len(rules) != 1 || !rules[0].Quarantined {
		t.Fatal("policy transaction did not quarantine original rule", rules, err)
	}
}

func TestProtectedEngineAIApplySynchronizesAndProvesOriginalReceipt(t *testing.T) {
	e, en, req, source, _ := aiPlanFixture(t)
	s, _ := protectExistingEngine(t, e, source)
	before := requireEngineSnapshot(t, s, source.directory)
	receipt, err := e.ApplyAIPlan(bg, req)
	if err != nil {
		t.Fatal(err)
	}
	if err = e.SyncEntry(bg, en.ID); err != nil {
		t.Fatal(err)
	}
	proof, err := e.CompletedAIRepair(bg, req.RequestID)
	if err != nil || proof.Receipt != receipt || proof.FinalSnapshot == "" || source.writes != 1 || !strings.Contains(source.xml, "alpha local and remote") {
		t.Fatal("accepted AI operation lacked independent original completion", proof, err, source.writes)
	}
	if after := requireEngineSnapshot(t, s, source.directory); after.Revision <= before.Revision || after.Instance != before.Instance {
		t.Fatal("original accepted mutation was not in protected instance revision", before, after)
	}
}
