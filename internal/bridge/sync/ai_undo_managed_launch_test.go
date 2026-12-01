package syncer

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/cloud"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/lib/larkcli"
	"github.com/stretchr/testify/require"
)

type undoLaunchCredentialGate struct {
	waitForMutation atomic.Bool
	entered, resume chan struct{}
}

func (g *undoLaunchCredentialGate) WithCredentialLocks(ctx context.Context, _, _ string, fn func() error) error {
	if g.waitForMutation.Swap(false) {
		close(g.entered)
		select {
		case <-g.resume:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return fn()
}

func (g *undoLaunchCredentialGate) WithEnrollmentLock(ctx context.Context, fn func() error) error {
	return g.WithCredentialLocks(ctx, "", "", fn)
}

func TestUndoManagedCLIRejectsPolicyChangeAfterJournalAndCredentialWait(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("The full worker fixture uses a POSIX script; the CLI launch test uses a Windows test executable.")
	}
	for _, mode := range []string{"off", "canceled"} {
		t.Run(mode, func(t *testing.T) {
			e, entry, apply, prior, settings := aiPlanFixture(t)
			defer e.store.Close()
			first, err := e.ApplyAIPlan(bg, apply)
			require.NoError(t, err)
			require.NoError(t, e.SyncEntry(bg, entry.ID))
			_, _, err = e.store.Stage(bg, entry.ID, nil, strings.NewReader("alpha local and remote\n\nbeta two\n\nnew user paragraph\n"))
			require.NoError(t, err)
			capture, err := e.CaptureAI(bg, model.AITarget{MountID: entry.MountID, EntryID: entry.ID})
			require.NoError(t, err)
			undo, err := e.UndoAIPlan(bg, model.AIUndoRequest{RequestID: uuid.NewString(),
				OriginalRequestID: first.RequestID, Expected: capture.Expected})
			require.NoError(t, err)

			dir := t.TempDir()
			content, err := json.Marshal(map[string]any{"ok": true, "identity": "user", "data": map[string]any{
				"document": map[string]any{"document_id": entry.Token, "revision_id": prior.revision, "content": prior.xml},
			}})
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(filepath.Join(dir, "fetch.json"), content, 0600))
			const script = "#!/bin/sh\ncd -- \"$(dirname -- \"$0\")\" || exit 91\n" +
				"case \"$1:$2\" in\n" +
				"  docs:+fetch) cat fetch.json ;;\n" +
				"  docs:+update) printf written > mutation-launched; exit 92 ;;\n" +
				"  *) exit 93 ;;\nesac\n"
			exe := filepath.Join(dir, "lark-cli")
			require.NoError(t, os.WriteFile(exe, []byte(script), 0700))

			credential := &undoLaunchCredentialGate{entered: make(chan struct{}), resume: make(chan struct{})}
			var open sync.Once
			release := func() { open.Do(func() { close(credential.resume) }) }
			defer release()
			runner, err := larkcli.NewManaged(larkcli.ManagedOptions{Executable: exe, AuthRoot: dir, AuthRef: "test",
				Identity: larkcli.Identity{Brand: "feishu", AppID: "app", UserOpenID: "user"}, Coordinator: credential})
			require.NoError(t, err)
			client, err := cloud.New(runner, cloud.Options{Capabilities: prior.Capabilities(), CheckMutation: func(context.Context) error {
				credential.waitForMutation.Store(true)
				return nil
			}})
			require.NoError(t, err)
			e.source = phasedSource{cloudSource{client}}
			var revoked atomic.Bool
			var settingsLock sync.Mutex
			e.deps.AIAdmission = func(_ context.Context, fn func() error) error {
				settingsLock.Lock()
				defer settingsLock.Unlock()
				return fn()
			}
			e.deps.AISettings = func(context.Context) (config.AISettings, error) {
				read := *settings
				if mode == "off" && revoked.Load() {
					read.Mode = "off"
				}
				return read, nil
			}
			e.deps.AIRequestAllowed = func(_ context.Context, id string) error {
				if id == undo.RequestID && mode == "canceled" && revoked.Load() {
					return model.ErrVersionChanged
				}
				return nil
			}
			ctx, cancel := context.WithTimeout(bg, 15*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- e.SyncEntry(ctx, entry.ID) }()
			select {
			case <-credential.entered:
			case err := <-done:
				t.Fatal("original request must reach provider credential queue after local planning", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}

			journal, err := e.store.Journal(bg, undo.JobID)
			require.NoError(t, err)
			require.Len(t, journal.Operations, 1)
			require.Empty(t, journal.Results)
			settingsLock.Lock()
			revoked.Store(true)
			settingsLock.Unlock()
			release()
			err = <-done
			require.NoError(t, ignoredMutationMarker(dir))
			require.ErrorIs(t, err, cloud.ErrNotDispatched)
			require.ErrorIs(t, err, model.ErrVersionChanged)
			journal, err = e.store.Journal(bg, undo.JobID)
			require.NoError(t, err)
			require.Equal(t, model.StatusBlocked, journal.Job.State)
			want := map[string]string{"off": "ai_policy_changed", "canceled": "ai_canceled"}[mode]
			require.Equal(t, want, journal.ErrorCode)
			require.Len(t, journal.Operations, 1)
			require.Len(t, journal.Results, 1)
			var result stepResult
			require.NoError(t, json.Unmarshal(journal.Results[0], &result))
			require.True(t, result.NotDispatched)
		})
	}
}

func ignoredMutationMarker(dir string) error {
	_, err := os.Stat(filepath.Join(dir, "mutation-launched"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return errors.New("provider process launched a revoked operation")
}
