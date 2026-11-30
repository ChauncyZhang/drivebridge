package larkcli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type launchTestCoordinator struct {
	queued, granted chan struct{}
	inGate          atomic.Bool
}

func (c *launchTestCoordinator) WithCredentialLocks(ctx context.Context, _, _ string, fn func() error) error {
	close(c.queued)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c.granted:
		c.inGate.Store(true)
		defer c.inGate.Store(false)
		return fn()
	}
}

func (c *launchTestCoordinator) WithEnrollmentLock(ctx context.Context, fn func() error) error {
	return c.WithCredentialLocks(ctx, "", "", fn)
}

func TestCommandLaunchAdmissionUsesStateAfterCredentialWait(t *testing.T) {
	for _, revoked := range []bool{false, true} {
		t.Run(map[bool]string{false: "allowed", true: "revoked_while_waiting"}[revoked], func(t *testing.T) {
			c := &launchTestCoordinator{queued: make(chan struct{}), granted: make(chan struct{})}
			var open sync.Once
			release := func() { open.Do(func() { close(c.granted) }) }
			defer release()

			r, err := NewManaged(ManagedOptions{Executable: testExecutable(t, "stderr"), AuthRef: "ref", AuthRoot: t.TempDir(),
				Identity: Identity{Brand: "feishu", AppID: "app", UserOpenID: "user"}, Coordinator: c})
			if err != nil {
				t.Fatal(err)
			}
			var permitted, inside atomic.Bool
			permitted.Store(true)
			denied := errors.New("original write permission revoked")
			acquired, started, completed := 0, 0, 0
			r = r.WithProviderRequestScope(func(context.Context) string {
				if !inside.Load() || !c.inGate.Load() {
					t.Error("provider scope must be sampled at the actual guarded start")
				}
				started++
				return "test-scope"
			}).WithRequestHooks(nil, func(_ context.Context, err error) error {
				if inside.Load() || !c.inGate.Load() {
					t.Error("launch admission must have been released before response processing")
				}
				completed++
				return nil
			})
			ctx, stop := context.WithTimeout(context.Background(), 15*time.Second)
			defer stop()
			ctx = WithCommandLaunchAdmission(ctx, func(_ context.Context, launch func() error) error {
				acquired++
				if !c.inGate.Load() {
					t.Error("config admission ran before credential wait")
				}
				if !permitted.Load() {
					return denied
				}
				inside.Store(true)
				defer inside.Store(false)
				return launch()
			})
			done := make(chan error, 1)
			go func() {
				_, err := r.Run(ctx, Request{Args: []string{"drive", "files", "list"}})
				done <- err
			}()
			select {
			case <-c.queued:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if revoked {
				permitted.Store(false)
			}
			release()
			err = <-done
			if acquired != 1 {
				t.Fatal("expected one launch check", acquired)
			}
			if revoked {
				if !errors.Is(err, ErrNotDispatched) || !errors.Is(err, denied) || started != 0 || completed != 0 {
					t.Fatal("revocation did not stop the provider command", err, started, completed)
				}
				return
			}
			var api *Error
			if !errors.As(err, &api) || api.Code != "429" || api.ProviderRequestScope != "test-scope" || started != 1 || completed != 1 {
				t.Fatal("permitted request did not run with the original evidence", err, started, completed)
			}
		})
	}
}

func TestCommandLaunchAdmissionReleasesWhileBusinessProcessStillRuns(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	marker := filepath.Join(t.TempDir(), "provider")
	var settingsLock sync.Mutex
	released := make(chan struct{})
	r := NewDirect(testExecutable(t, "launch-admission-wait"))
	ctx = WithCommandLaunchAdmission(ctx, func(_ context.Context, launch func() error) error {
		settingsLock.Lock()
		err := launch()
		settingsLock.Unlock()
		close(released)
		return err
	})
	done := make(chan error, 1)
	go func() {
		_, err := r.Run(ctx, Request{Args: []string{marker}})
		done <- err
	}()
	select {
	case <-released:
	case <-ctx.Done():
		t.Fatal("settings gate is held while the provider command runs")
	}
	if !settingsLock.TryLock() {
		t.Fatal("settings writer could not proceed once the local program started")
	}
	settingsLock.Unlock()
	if err := os.WriteFile(marker+".release", nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
