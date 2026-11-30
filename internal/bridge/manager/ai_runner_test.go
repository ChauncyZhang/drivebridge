package manager

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
)

type queueAdmissionContext struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func (c *queueAdmissionContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

func TestAIIPCQueueAdmissionWaitsForSettingsWriter(t *testing.T) {
	for _, route := range []string{"/enqueue", "/probe"} {
		t.Run(route[1:], func(t *testing.T) {
			m, mount, _, stop := fixture(t, nil)
			defer stop()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			path := config.AISettingsPath(m.ConfigFile())
			s := config.DefaultAISettings()
			s.Mode, s.Endpoint, s.Model, s.AllowedMounts = "auto", "https://example.invalid/responses", "controlled", []model.MountID{mount}
			if _, err := config.SaveAISettings(ctx, path, s.Revision, s); err != nil {
				t.Fatal(err)
			}
			root, err := m.aiRoot(ctx)
			if err != nil {
				t.Fatal(err)
			}
			repo, err := ai.OpenRepository(root)
			if err != nil {
				t.Fatal(err)
			}
			defer repo.Close()
			writer, err := privateLock(path + ".lock")
			if err != nil {
				t.Fatal(err)
			}
			if err := writer.Lock(); err != nil {
				t.Fatal(err)
			}
			defer writer.Close()
			body := []byte("{}")
			if route == "/enqueue" {
				body, err = json.Marshal(aiEnqueueRequest{Target: model.AITarget{MountID: mount, EntryID: "controlled"}, Failure: "controlled", InputHash: "controlled"})
				if err != nil {
					t.Fatal(err)
				}
			}
			call, stopCall := context.WithCancel(ctx)
			defer stopCall()
			wait := &queueAdmissionContext{Context: call, waiting: make(chan struct{})}
			req := httptest.NewRequest(http.MethodPost, route, bytes.NewReader(body)).WithContext(wait)
			done := make(chan error, 1)
			go func() {
				_, err := m.aiDispatch(req, repo, nil, nil)
				done <- err
			}()
			select {
			case <-wait.waiting:
			case err := <-done:
				t.Fatalf("request bypassed the held settings writer: %v", err)
			case <-ctx.Done():
				stopCall()
				<-done
				t.Fatal(ctx.Err())
			}
			stopCall()
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Fatalf("waiting admission was not canceled: %v", err)
			}
			tasks, err := repo.Tasks(ctx)
			if err != nil || len(tasks) != 0 {
				t.Fatalf("canceled admission persisted work: %d tasks, %v", len(tasks), err)
			}
		})
	}
}

func TestAIRunnerHTTPAndUIIndependence(t *testing.T) {
	m, _, _, cancelWorker := fixture(t, nil)
	defer cancelWorker()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- m.RunAIRunner(ctx) }()
	deadline := time.Now().Add(3 * time.Second)
	for {
		probe, stop := context.WithTimeout(context.Background(), 100*time.Millisecond)
		err := m.callAI(probe, "/status", nil, nil)
		stop()
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("runner did not start: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	ep, _, err := m.readAIEndpoint(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	res, err := http.Get(ep.Address + "/status")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusForbidden {
		t.Fatal("runner accepted an unauthenticated request")
	}
	if err = m.Close(); err != nil {
		t.Fatal(err)
	}
	if err = m.callAI(context.Background(), "/status", nil, nil); err != nil {
		t.Fatalf("UI manager close stopped independent runner: %v", err)
	}
	root, err := m.aiRoot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if other, err := ai.OpenRepository(root); err == nil {
		other.Close()
		t.Fatal("live runner lost exclusive state ownership")
	}
	// Normal core config remains credential-free and unaffected by starting AI.
	if _, err = config.Load(m.options.ConfigFile); err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("runner did not shut down")
	}
}

func TestRuleHistorySupervisorRunsWithoutEnablingModel(t *testing.T) {
	s := config.DefaultAISettings()
	s.AllowedMounts = []model.MountID{"mount"}
	if !shouldSuperviseAIRunner(s, "mount") {
		t.Fatal("enabled learned rules lost offline history reconciliation")
	}
	s.UseLearnedRules = false
	if shouldSuperviseAIRunner(s, "mount") {
		t.Fatal("disabled AI and rules still supervised")
	}
	s.Mode = "auto"
	if !shouldSuperviseAIRunner(s, "mount") || shouldSuperviseAIRunner(s, "other") {
		t.Fatal("supervisor crossed mount scope")
	}
}

func TestAIRunnerPassivePromotionUsesCurrentConfiguredCapacity(t *testing.T) {
	m, mount, _, stop := fixture(t, nil)
	defer stop()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := m.Start(ctx, mount, true); err != nil {
		t.Fatal(err)
	}
	path := config.AISettingsPath(m.ConfigFile())
	settings := config.DefaultAISettings()
	settings.Mode, settings.Endpoint, settings.Model, settings.AllowedMounts = "auto", "https://example.invalid/responses", "controlled", []model.MountID{mount}
	settings.Budgets.QueueSize = 2
	settings, err := config.SaveAISettings(ctx, path, settings.Revision, settings)
	if err != nil {
		t.Fatal(err)
	}
	root, err := m.aiRoot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	repo, err := ai.OpenRepository(root)
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	task, err := repo.EnqueueWithLimit(ctx, model.AITarget{MountID: mount, EntryID: "waiting"}, "original", "input", 2)
	if err != nil {
		t.Fatal(err)
	}
	task.State, task.ResumeState = "waiting_worker", "diagnosing"
	task, err = repo.SaveTask(ctx, task)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = repo.EnqueueWithLimit(ctx, model.AITarget{MountID: mount, EntryID: "active"}, "original", "input", 2); err != nil {
		t.Fatal(err)
	}
	runner := &ai.Runner{Repository: repo, WithQueueAdmission: m.aiRunnerQueueAdmission(repo), BindQueueObservation: m.bindAIWorkerObservation}
	runner.Process = func(ctx context.Context, current ai.Task) (ai.Task, error) {
		if current.ID != task.ID {
			t.Fatalf("expected the older waiting task first, got %s", current.ID)
		}
		// A user lowers the limit after processing starts but before it
		// can publish the active transition.
		settings.Budgets.QueueSize = 1
		if _, err := config.SaveAISettings(ctx, path, settings.Revision, settings); err != nil {
			t.Fatal(err)
		}
		current.State, current.ResumeState = "diagnosing", ""
		return current, nil
	}
	if err = runner.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := repo.Task(ctx, task.ID)
	if err != nil || got.State != "waiting_worker" || got.ResumeState != task.ResumeState || got.CycleID != task.CycleID || !got.NextAt.After(time.Now()) {
		t.Fatalf("configured capacity was not applied at publication: state=%s retry=%v err=%v", got.State, got.NextAt, err)
	}
}

func TestAIStatusSeparatesServerReadinessFromFailureCoverage(t *testing.T) {
	m, mount, _, stop := fixture(t, nil)
	defer stop()
	ctx := context.Background()
	root, err := m.aiRoot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	repo, err := ai.OpenRepository(root)
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	spec, err := m.spec(ctx, mount)
	if err != nil {
		t.Fatal(err)
	}
	scope := ai.FailureScope{ConfigID: hashConfig(m.options.ConfigFile), MountID: mount, ProfileID: spec.Profile.ID, IdentityHash: spec.Profile.IdentityHash}
	if err := repo.NoteFailureScan(ctx, scope, "waiting_upgrade", "unsupported_protocol"); err != nil {
		t.Fatal(err)
	}
	closeServer, err := m.serveAI(ctx, root, repo, nil, &ai.Runner{Repository: repo})
	if err != nil {
		t.Fatal(err)
	}
	defer closeServer()
	var status struct {
		Ready  bool             `json:"ready"`
		Health ai.FailureHealth `json:"health"`
	}
	if err := m.callAI(ctx, "/status", nil, &status); err != nil {
		t.Fatal(err)
	}
	if !status.Ready || status.Health.State != "incomplete" || len(status.Health.Scans) != 1 {
		t.Fatalf("readiness hid incomplete discovery: %+v", status)
	}
}
