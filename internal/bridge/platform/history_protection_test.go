package platform

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// Removing the OS lock, using config-local lock paths, truncating/unlinking the
// file, or releasing admission on context cancellation breaks these contracts.
func protectionTestDomain(t *testing.T) string {
	t.Helper()
	p, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return p
}
func acquireProtection(t *testing.T, domain, identity string, shared bool) func() {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	release, err := AcquireHistoryProtectionAt(ctx, domain, identity, shared)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release)
	return release
}
func requireProtectionBlocked(t *testing.T, domain, identity string, shared bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	release, err := AcquireHistoryProtectionAt(ctx, domain, identity, shared)
	if release != nil {
		release()
	}
	if !errors.Is(err, context.DeadlineExceeded) || release != nil {
		t.Fatalf("admission crossed held barrier: release=%v err=%v", release != nil, err)
	}
}
func TestHistoryProtectionSharedWritersAndExclusivePublication(t *testing.T) {
	domain := protectionTestDomain(t)
	a := acquireProtection(t, domain, "account-a", true)
	b := acquireProtection(t, domain, "account-a", true)
	requireProtectionBlocked(t, domain, "account-a", false)
	a()
	requireProtectionBlocked(t, domain, "account-a", false)
	b()
	exclusive := acquireProtection(t, domain, "account-a", false)
	requireProtectionBlocked(t, domain, "account-a", true)
	requireProtectionBlocked(t, domain, "account-a", false)
	// A different verified account can progress independently.
	acquireProtection(t, domain, "account-b", false)()
	exclusive()
	acquireProtection(t, domain, "account-a", true)()
}
func TestHistoryProtectionAdmissionRetainsFixedInodeAndBytes(t *testing.T) {
	domain := protectionTestDomain(t)
	acquireProtection(t, domain, "account-a", false)()
	files, err := filepath.Glob(filepath.Join(domain, "history", "protection", "*.lock"))
	if err != nil || len(files) != 1 {
		t.Fatalf("lock inventory %v: %v", files, err)
	}
	name := files[0]
	original, err := os.Stat(name)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte("owned fixed inode\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				release, err := AcquireHistoryProtectionAt(ctx, domain, "account-a", j%2 == 0)
				cancel()
				if err != nil {
					errs <- err
					return
				}
				release()
				release()
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	after, err := os.Stat(name)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(original, after) {
		t.Fatal("admission replaced the lock inode")
	}
	body, err := os.ReadFile(name)
	if err != nil || string(body) != "owned fixed inode\n" {
		t.Fatalf("lock truncated: %q %v", body, err)
	}
	if runtime.GOOS != "windows" && after.Mode().Perm() != 0600 {
		t.Fatalf("lock permissions: %v", after.Mode())
	}
}
func TestHistoryProtectionContextOnlyBoundsAcquisition(t *testing.T) {
	domain := protectionTestDomain(t)
	ctx, cancel := context.WithCancel(context.Background())
	release, err := AcquireHistoryProtectionAt(ctx, domain, "account-a", true)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	cancel()
	requireProtectionBlocked(t, domain, "account-a", false)
	release()
	acquireProtection(t, domain, "account-a", false)()
	// An already canceled request cannot create files or acquire an idle lock.
	untouched := filepath.Join(domain, "untouched")
	r, err := AcquireHistoryProtectionAt(ctx, untouched, "account-a", true)
	if r != nil {
		r()
	}
	if !errors.Is(err, context.Canceled) || r != nil {
		t.Fatalf("canceled admission %v", err)
	}
	if _, err := os.Lstat(untouched); !os.IsNotExist(err) {
		t.Fatalf("canceled admission changed disk: %v", err)
	}
}
func TestHistoryProtectionRejectsUnboundIdentityAndAliasedPaths(t *testing.T) {
	for _, identity := range []string{"", " ", "account\x00other", " account-a", "account-a\n"} {
		t.Run(fmt.Sprintf("identity-%q", identity), func(t *testing.T) {
			domain := protectionTestDomain(t)
			release, err := AcquireHistoryProtectionAt(context.Background(), domain, identity, false)
			if release != nil {
				release()
			}
			if err == nil || release != nil {
				t.Fatal("accepted unbound identity")
			}
		})
	}
	t.Run("relative-domain", func(t *testing.T) {
		r, err := AcquireHistoryProtectionAt(context.Background(), "relative", "account-a", true)
		if r != nil {
			r()
		}
		if err == nil {
			t.Fatal("relative domain admitted")
		}
	})
	t.Run("symlink-domain", func(t *testing.T) {
		root := protectionTestDomain(t)
		alias := filepath.Join(root, "alias")
		if err := os.Symlink(root, alias); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		r, err := AcquireHistoryProtectionAt(context.Background(), alias, "account-a", true)
		if r != nil {
			r()
		}
		if err == nil {
			t.Fatal("aliased domain admitted")
		}
	})
	t.Run("nonregular-lock", func(t *testing.T) {
		domain := protectionTestDomain(t)
		acquireProtection(t, domain, "account-a", false)()
		files, _ := filepath.Glob(filepath.Join(domain, "history", "protection", "*.lock"))
		if len(files) != 1 {
			t.Fatal(files)
		}
		if err := os.Remove(files[0]); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(files[0], 0700); err != nil {
			t.Fatal(err)
		}
		r, err := AcquireHistoryProtectionAt(context.Background(), domain, "account-a", true)
		if r != nil {
			r()
		}
		if err == nil {
			t.Fatal("directory lock admitted")
		}
	})
}

type protectionChild struct {
	cmd    *exec.Cmd
	input  io.WriteCloser
	events <-chan string
	waited bool
}

func startProtectionChild(t *testing.T, domain string, shared bool) *protectionChild {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestHistoryProtectionProcessHelper$")
	cmd.Env = append(os.Environ(), "DRIVEBRIDGE_TEST_PROTECTION_DOMAIN="+domain, fmt.Sprintf("DRIVEBRIDGE_TEST_PROTECTION_SHARED=%t", shared))
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	events := make(chan string, 8)
	go func() {
		defer close(events)
		s := bufio.NewScanner(out)
		for s.Scan() {
			events <- s.Text()
		}
	}()
	child := &protectionChild{cmd: cmd, input: in, events: events}
	t.Cleanup(func() {
		in.Close()
		if !child.waited {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			child.waited = true
		}
	})
	child.expect(t, "TRY")
	return child
}
func (p *protectionChild) expect(t *testing.T, want string) {
	t.Helper()
	select {
	case got, ok := <-p.events:
		if !ok || got != want {
			t.Fatalf("child event=%q open=%t, want %q", got, ok, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("child timeout waiting %s", want)
	}
}
func (p *protectionChild) stop(t *testing.T, crash bool) {
	t.Helper()
	if crash {
		if err := p.cmd.Process.Kill(); err != nil {
			t.Fatal(err)
		}
	} else {
		if _, err := p.input.Write([]byte("x")); err != nil {
			t.Fatal(err)
		}
	}
	err := p.cmd.Wait()
	p.waited = true
	if !crash && err != nil {
		t.Fatalf("helper failed: %v", err)
	}
}
func TestHistoryProtectionAcrossRealProcesses(t *testing.T) {
	t.Run("worker-before-publisher", func(t *testing.T) {
		domain := protectionTestDomain(t)
		child := startProtectionChild(t, domain, true)
		child.expect(t, "ACQUIRED")
		acquireProtection(t, domain, "account-a", true)()
		requireProtectionBlocked(t, domain, "account-a", false)
		child.stop(t, false)
		acquireProtection(t, domain, "account-a", false)()
	})
	t.Run("publisher-before-worker", func(t *testing.T) {
		domain := protectionTestDomain(t)
		release := acquireProtection(t, domain, "account-a", false)
		child := startProtectionChild(t, domain, true)
		select {
		case got := <-child.events:
			t.Fatalf("worker entered publication: %q", got)
		case <-time.After(80 * time.Millisecond):
		}
		release()
		child.expect(t, "ACQUIRED")
		child.stop(t, false)
	})
	t.Run("crashed-holder-and-restart", func(t *testing.T) {
		domain := protectionTestDomain(t)
		child := startProtectionChild(t, domain, false)
		child.expect(t, "ACQUIRED")
		requireProtectionBlocked(t, domain, "account-a", true)
		child.stop(t, true)
		next := startProtectionChild(t, domain, true)
		next.expect(t, "ACQUIRED")
		requireProtectionBlocked(t, domain, "account-a", false)
		next.stop(t, false)
		acquireProtection(t, domain, "account-a", false)()
	})
}
func TestHistoryProtectionProcessHelper(t *testing.T) {
	domain := os.Getenv("DRIVEBRIDGE_TEST_PROTECTION_DOMAIN")
	if domain == "" {
		t.Skip("subprocess only")
	}
	shared := strings.EqualFold(os.Getenv("DRIVEBRIDGE_TEST_PROTECTION_SHARED"), "true")
	fmt.Println("TRY")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	release, err := AcquireHistoryProtectionAt(ctx, domain, "account-a", shared)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	fmt.Println("ACQUIRED")
	var b [1]byte
	if _, err := io.ReadFull(os.Stdin, b[:]); err != nil {
		t.Fatal(err)
	}
}
