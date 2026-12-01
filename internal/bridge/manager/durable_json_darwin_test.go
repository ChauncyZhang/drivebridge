//go:build darwin

package manager

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"testing"
	"time"
)

// Real metadata publication must allow GC while the filesystem is waiting for
// another goroutine in this process (for example, a FUSE server). The dylib
// delays only FULLFSYNC on this child's private staging file; all actual writes,
// descriptor ownership, rename and directory durability remain production code.
func TestDurableJSONFullSyncDoesNotBlockGarbageCollection(t *testing.T) {
	compiler, err := exec.LookPath("clang")
	if err != nil {
		t.Skip("Darwin syscall regression requires clang")
	}
	library := filepath.Join(t.TempDir(), "block_fullsync.dylib")
	compile := exec.Command(compiler, "-dynamiclib", "testdata/block_fullsync_darwin.c", "-o", library)
	if out, err := compile.CombinedOutput(); err != nil {
		t.Fatalf("compile owned filesystem gate: %v\n%s", err, out)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"settings", "root_evidence"} {
		t.Run(kind, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			command := exec.CommandContext(ctx, executable, "-test.run=^TestDurableJSONFullSyncGCChild$", "-test.timeout=15s")
			command.Env = []string{
				"PATH=" + os.Getenv("PATH"), "TMPDIR=" + os.TempDir(),
				"DYLD_INSERT_LIBRARIES=" + library,
				"DRIVEBRIDGE_OWNED_SYNC_ROOT=" + root,
				"DRIVEBRIDGE_OWNED_SYNC_KIND=" + kind,
			}
			out, childErr := command.CombinedOutput()
			for _, event := range []string{"entered", "gc_requested"} {
				if _, err := os.Stat(filepath.Join(root, event)); err != nil {
					t.Fatalf("filesystem gate did not reach %s: %v; child %v\n%s", event, err, childErr, out)
				}
			}
			if childErr != nil {
				t.Fatalf("GC could not complete while original metadata sync was blocked: %v (deadline %v)\n%s", childErr, ctx.Err(), out)
			}
			for _, event := range []string{"gc_done", "release"} {
				if _, err := os.Stat(filepath.Join(root, event)); err != nil {
					t.Fatal(event, err)
				}
			}
			raw, err := os.ReadFile(filepath.Join(root, "published.json"))
			var published struct{ Observed bool }
			if err != nil || json.Unmarshal(raw, &published) != nil || !published.Observed {
				t.Fatalf("original metadata was not published after GC: %q %v", raw, err)
			}
		})
	}
}

func TestDurableJSONFullSyncGCChild(t *testing.T) {
	root := os.Getenv("DRIVEBRIDGE_OWNED_SYNC_ROOT")
	if root == "" {
		t.Skip("owned blocked-filesystem child")
	}
	runtime.GOMAXPROCS(2)
	debug.SetGCPercent(-1)
	done := make(chan error, 1)
	go func() {
		path := filepath.Join(root, "published.json")
		if os.Getenv("DRIVEBRIDGE_OWNED_SYNC_KIND") == "settings" {
			done <- atomicJSON(path, map[string]bool{"observed": true})
		} else {
			done <- atomicHistoryRootBytes(path, []byte(`{"observed":true}`))
		}
	}()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(root, "entered")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("filesystem gate did not engage")
		}
		time.Sleep(time.Millisecond)
	}
	event := func(name string) {
		if err := os.WriteFile(filepath.Join(root, name), []byte("yes"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	event("gc_requested")
	runtime.GC()
	event("gc_done")
	event("release")
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("metadata publication did not finish after filesystem release")
	}
}
