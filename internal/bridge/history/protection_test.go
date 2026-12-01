package history_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gofrs/flock"
	"github.com/rclone/rclone/internal/bridge/history"
	"github.com/rclone/rclone/internal/bridge/platform"
)

// A missing admission, acquisition after local locks, or a second OS lock inside
// an inherited exclusive owner makes these real repository operations fail.
func TestHistoryProtectionPublicationBlocksRepositoryEntryPoints(t *testing.T) {
	for _, name := range []string{"open", "pin", "lease", "ingest", "list", "read", "diff", "compact", "clean"} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s, o, e := fixture(t)
			if _, _, err := s.Stage(ctx, e.ID, nil, strings.NewReader("original body")); err != nil {
				t.Fatal(err)
			}
			r, err := history.Open(ctx, o)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = r.Ingest(ctx, s); err != nil {
				t.Fatal(err)
			}
			page, err := r.List(ctx, history.Query{Kind: "local_saved"})
			if err != nil || len(page.Versions) != 1 {
				t.Fatal("fixture", err)
			}
			id := page.Versions[0].ID
			if _, _, err = s.Stage(ctx, e.ID, nil, strings.NewReader("pending body")); err != nil {
				t.Fatal(err)
			}
			operation := func(ctx context.Context) error {
				switch name {
				case "open":
					_, err := history.Open(ctx, o)
					return err
				case "pin":
					return r.Pin(ctx, id, true)
				case "lease":
					release, err := r.LeaseVersion(ctx, id)
					if release != nil {
						release()
					}
					return err
				case "ingest":
					_, err := r.Ingest(ctx, s)
					return err
				case "list":
					_, err := r.List(ctx, history.Query{})
					return err
				case "read":
					_, err := r.Read(ctx, id, "local")
					return err
				case "diff":
					_, err := r.Diff(ctx, id, id)
					return err
				case "compact":
					_, err := r.Compact(ctx, history.RetentionPolicy{})
					return err
				case "clean":
					_, err := r.Clean(ctx, time.Now())
					return err
				}
				panic(name)
			}
			release, err := platform.AcquireHistoryProtectionAt(ctx, o.ProtectionDomain, o.IdentityHash, false)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			blocked, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
			err = operation(blocked)
			cancel()
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("%s crossed publication barrier: %v", name, err)
			}
			release()
			if err := operation(ctx); err != nil {
				t.Fatal("operation did not resume", err)
			}
		})
	}
}
func TestHistoryProtectionBlockedOpenDoesNotCreateRepository(t *testing.T) {
	ctx := context.Background()
	_, o, _ := fixture(t)
	o.Dir = filepath.Join(filepath.Dir(o.Dir), "not-yet-created-history")
	release, err := platform.AcquireHistoryProtectionAt(ctx, o.ProtectionDomain, o.IdentityHash, false)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	blocked, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	if _, err := history.Open(blocked, o); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("cold open crossed coordinator: %v", err)
	}
	if _, err := os.Lstat(o.Dir); !os.IsNotExist(err) {
		t.Fatalf("cold open touched repository before admission: %v", err)
	}
	release()
	if _, err := history.Open(ctx, o); err != nil {
		t.Fatal(err)
	}
}
func TestHistoryProtectionWaitPrecedesLeaseRegistration(t *testing.T) {
	ctx := context.Background()
	s, o, e := fixture(t)
	if _, _, err := s.Stage(ctx, e.ID, nil, strings.NewReader("lease body")); err != nil {
		t.Fatal(err)
	}
	r, err := history.Open(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.Ingest(ctx, s); err != nil {
		t.Fatal(err)
	}
	page, err := r.List(ctx, history.Query{Kind: "local_saved"})
	if err != nil || len(page.Versions) != 1 {
		t.Fatal("fixture", err)
	}
	release, err := platform.AcquireHistoryProtectionAt(ctx, o.ProtectionDomain, o.IdentityHash, false)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	blocked, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	lease, err := r.LeaseVersion(blocked, page.Versions[0].ID)
	if lease != nil {
		lease()
	}
	if !errors.Is(err, context.DeadlineExceeded) || lease != nil {
		t.Fatalf("lease crossed coordinator: %v", err)
	}
	files, err := os.ReadDir(filepath.Join(o.Dir, "leases"))
	if err != nil || len(files) != 0 {
		t.Fatalf("lease registered before profile admission: %d %v", len(files), err)
	}
	release()
	lease, err = r.LeaseVersion(ctx, page.Versions[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	lease()
}

func TestHistoryProtectionWaitsOutsideOriginalHistoryLock(t *testing.T) {
	ctx := context.Background()
	s, o, e := fixture(t)
	if _, _, err := s.Stage(ctx, e.ID, nil, strings.NewReader("body")); err != nil {
		t.Fatal(err)
	}
	r, err := history.Open(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.Ingest(ctx, s); err != nil {
		t.Fatal(err)
	}
	page, _ := r.List(ctx, history.Query{Kind: "local_saved"})
	id := page.Versions[0].ID
	release, err := platform.AcquireHistoryProtectionAt(ctx, o.ProtectionDomain, o.IdentityHash, false)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	waiting, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- r.Pin(waiting, id, true) }()
	finished := false
	defer func() {
		cancel()
		if !finished {
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Error("pin goroutine failed to drain")
			}
		}
	}()
	// Observe the operation waiting through multiple scheduling opportunities.
	// The original lock must stay available throughout the profile wait.
	for i := 0; i < 8; i++ {
		select {
		case err := <-done:
			finished = true
			t.Fatalf("pin entered while coordinator owns protection: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
		local := flock.New(filepath.Join(o.Dir, "history.lock"))
		ok, err := local.TryLock()
		if err != nil || !ok {
			t.Fatalf("profile waiter retained original history.lock: %v", err)
		}
		_ = local.Unlock()
	}
	release()
	select {
	case err := <-done:
		finished = true
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("pin did not resume")
	}
}
func TestHistoryProtectionExistingReadLeaseSurvivesExclusivePublication(t *testing.T) {
	ctx := context.Background()
	s, o, e := fixture(t)
	for _, body := range []string{"one", "two", "three"} {
		if _, _, err := s.Stage(ctx, e.ID, nil, strings.NewReader(body)); err != nil {
			t.Fatal(err)
		}
	}
	r, err := history.Open(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.Ingest(ctx, s); err != nil {
		t.Fatal(err)
	}
	page, err := r.List(ctx, history.Query{Kind: "local_saved"})
	if err != nil || len(page.Versions) != 3 {
		t.Fatal("fixture", err)
	}
	id := page.Versions[2].ID
	stream, err := r.OpenBody(ctx, id, "local")
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	// Registration has finished. A long stream retains its original per-version
	// lease without monopolizing the profile-wide publication barrier.
	// This bounds the complete Git build/publication/cleanup, rather than an
	// acquisition-only timing assertion. Short admission cancellation is tested
	// separately; package-parallel filesystem work must not change this proof.
	limited, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	owned, release, err := platform.AdmitHistoryProtection(limited, o.ProtectionDomain, o.IdentityHash, false)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	source, ack, err := s.HistoryCursor(ctx)
	if err != nil {
		t.Fatal(err)
	}
	result, err := r.Compact(owned, history.RetentionPolicy{Now: time.Now().Add(60 * 24 * time.Hour), Keep: 30 * 24 * time.Hour, MinimumVersions: 1, Acknowledged: map[string]uint64{source: ack}})
	if err != nil || result.Epoch == "" {
		t.Fatal("exclusive owner could not publish", result, err)
	}
	if _, err = r.Version(owned, id); err != nil {
		t.Fatal("existing lease omitted from final retention", err)
	}
	if _, err = r.Clean(owned, time.Now().Add(80*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	release()
	body, err := io.ReadAll(stream)
	if err != nil || string(body) != "one" {
		t.Fatalf("protected stream %q %v", body, err)
	}
}

func TestHistoryProtectionActualOpenedWorkerWaitsForPublisher(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	s, o, e := fixture(t)
	if _, _, err := s.Stage(ctx, e.ID, nil, strings.NewReader("child pin body")); err != nil {
		t.Fatal(err)
	}
	r, err := history.Open(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.Ingest(ctx, s); err != nil {
		t.Fatal(err)
	}
	page, _ := r.List(ctx, history.Query{Kind: "local_saved"})
	id := page.Versions[0].ID
	input := struct {
		Options history.Options
		Version string
	}{o, id}
	raw, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(filepath.Dir(o.Dir), "protection-worker.json")
	if err = os.WriteFile(name, raw, 0600); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestHistoryProtectionWorkerHelper$")
	cmd.Env = append(os.Environ(), "DRIVEBRIDGE_TEST_HISTORY_PROTECTION_CASE="+name)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	defer func() {
		stdin.Close()
		if !waited {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	events := make(chan string, 8)
	go func() {
		defer close(events)
		scan := bufio.NewScanner(stdout)
		for scan.Scan() {
			events <- scan.Text()
		}
	}()
	expect := func(want string) {
		t.Helper()
		select {
		case got, ok := <-events:
			if !ok || got != want {
				t.Fatalf("worker %q open=%t want %q", got, ok, want)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	expect("READY")
	release, err := platform.AcquireHistoryProtectionAt(ctx, o.ProtectionDomain, o.IdentityHash, false)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err = stdin.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	expect("TRY")
	select {
	case got := <-events:
		t.Fatalf("already-open worker crossed publication: %q", got)
	case <-time.After(100 * time.Millisecond):
	}
	release()
	expect("PINNED")
	if err = cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	waited = true
	page, err = r.List(ctx, history.Query{})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, v := range page.Versions {
		if v.ID == id {
			found = v.Pinned
		}
	}
	if !found {
		t.Fatal("resumed child pin was not visible in original repository")
	}
}
func TestHistoryProtectionWorkerHelper(t *testing.T) {
	name := os.Getenv("DRIVEBRIDGE_TEST_HISTORY_PROTECTION_CASE")
	if name == "" {
		t.Skip("controlled worker subprocess only")
	}
	raw, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	var input struct {
		Options history.Options
		Version string
	}
	if err = json.Unmarshal(raw, &input); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	r, err := history.Open(ctx, input.Options)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Println("READY")
	var b [1]byte
	if _, err = io.ReadFull(os.Stdin, b[:]); err != nil {
		t.Fatal(err)
	}
	fmt.Println("TRY")
	if err = r.Pin(ctx, input.Version, true); err != nil {
		t.Fatal(err)
	}
	fmt.Println("PINNED")
}
