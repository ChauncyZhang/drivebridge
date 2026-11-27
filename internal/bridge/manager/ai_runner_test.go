package manager

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
)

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
