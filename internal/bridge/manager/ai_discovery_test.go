package manager

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
	syncer "github.com/rclone/rclone/internal/bridge/sync"
	"github.com/rclone/rclone/lib/larkcli"
)

type aiDiscoverySource struct {
	syncer.Source
	mu     sync.Mutex
	body   []byte
	parent string
}

func (s *aiDiscoverySource) ObserveFile(_ context.Context, token string) (syncer.ObservedFile, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	body := bytes.Clone(s.body)
	hash := sha256.Sum256(body)
	now := time.Now()
	return syncer.ObservedFile{Token: token, Identity: model.FileIdentity{Kind: model.FileIdentityObservation, ObservationID: uuid.NewString(), SHA256: hex.EncodeToString(hash[:]), StartedAt: now, CompletedAt: now}, Size: int64(len(body)), Reader: io.NopCloser(bytes.NewReader(body))}, nil
}
func (s *aiDiscoverySource) UploadFile(_ context.Context, _, token, _ string, r io.Reader) (larkcli.UploadResult, error) {
	body, err := io.ReadAll(r)
	if err != nil {
		return larkcli.UploadResult{}, err
	}
	s.mu.Lock()
	s.body = body
	s.mu.Unlock()
	return larkcli.UploadResult{FileToken: token, Size: int64(len(body))}, nil
}
func (s *aiDiscoverySource) List(context.Context, string) ([]larkcli.DriveItem, error) {
	return []larkcli.DriveItem{{Token: "document", Name: "document.md", Type: "file", ParentToken: s.parent}}, nil
}

// Exercises automatic discovery, hidden runner command selection, authenticated
// worker IPC and the normal Engine background executor without UI/Enqueue/Process
// or direct SyncEntry calls. Process hosting and the upstream are synthetic.
func TestAIFailureDiscoveredByRunnerAndWorkerWithoutUI(t *testing.T) {
	m, mount, _, stopWorker := fixture(t, nil)
	defer stopWorker()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	originalSpawn := m.spawn
	runnerDone := make(chan error, 2)
	m.spawn = func(call context.Context, args []string, log string) (int, error) {
		if len(args) > 0 && args[len(args)-1] == "_ai_runner" {
			go func() { runnerDone <- m.RunAIRunner(ctx) }()
			return os.Getpid(), nil
		}
		return originalSpawn(call, args, log)
	}
	originalFactory := m.factory
	var source *aiDiscoverySource
	var entryID model.EntryID
	m.factory = func(call context.Context, spec mountSpec) (*workerServices, error) {
		services, err := originalFactory(call, spec)
		if err != nil {
			return nil, err
		}
		s := services.store
		source = &aiDiscoverySource{body: []byte("amount 100\n\nstable\n"), parent: spec.Remote.FolderToken}
		en, err := s.ObserveEntry(call, store.Observation{Remote: "document.md", CloudName: "document.md", Kind: model.KindFile, Token: "document"})
		if err != nil {
			return nil, err
		}
		observed, err := source.ObserveFile(call, en.Token)
		if err != nil {
			return nil, err
		}
		sn, err := s.SaveFileSnapshot(call, en.Token, observed.Identity, observed.Reader)
		observed.Reader.Close()
		if err != nil {
			return nil, err
		}
		if _, err = s.AdoptFileSnapshot(call, en.ID, en.Generation, sn.ID); err != nil {
			return nil, err
		}
		if _, _, err = s.Stage(call, en.ID, nil, strings.NewReader("amount 120\n\nstable\n")); err != nil {
			return nil, err
		}
		source.body = []byte("amount 110\n\nstable\n")
		entryID = en.ID
		clockStart := time.Now()
		engine, err := syncer.New(syncer.Dependencies{Store: s, Source: source, Publisher: syncer.PublisherFunc(func(ctx context.Context, c model.PublishCandidate) error {
			_, er := s.CommitPublication(ctx, c)
			return er
		}), AISettings: func(context.Context) (config.AISettings, error) {
			return config.LoadAISettings(config.AISettingsPath(m.options.ConfigFile))
		}, AIAdmission: m.withAIConfigAdmission, AIRequestAllowed: m.allowedAIRequest}, syncer.Options{Now: func() time.Time { return clockStart.Add(time.Since(clockStart) * 120) }, PollInterval: time.Second, DirectoryInterval: time.Hour})
		if err != nil {
			return nil, err
		}
		services.run = engine.Run
		services.captureAI = engine.CaptureAI
		services.validateAI = engine.ValidateAIPlan
		services.applyAI = engine.ApplyAIPlan
		services.completeAI = engine.CompletedAIRepair
		services.learnAI = engine.LearnAIResult
		return services, nil
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Input []struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"input"`
		}
		if json.NewDecoder(r.Body).Decode(&payload) != nil {
			return
		}
		var in struct {
			Kind      string `json:"task_kind"`
			Objective string `json:"objective"`
			Capture   struct {
				Sources []struct {
					Ref, SHA256, Body string
					ByteLength        int `json:"byte_length"`
				} `json:"sources"`
			} `json:"capture"`
		}
		_ = json.Unmarshal([]byte(payload.Input[0].Content[0].Text), &in)
		response := map[string]any{"schema_version": "1", "task_kind": in.Kind, "assessment": "repairable", "summary": "ready", "evidence_refs": []any{}, "patches": []any{}, "decisions": []any{}, "recovery_actions": []any{}, "rule_proposal": nil, "missing_evidence": []any{}, "stop_reason": nil}
		if strings.Contains(in.Objective, "Set summary to exactly ") {
			response["summary"] = strings.Split(strings.Split(in.Objective, "exactly ")[1], " and ")[0]
		}
		if in.Kind == "merge" {
			for _, s := range in.Capture.Sources {
				if s.Ref != "local" {
					continue
				}
				result := s.Body
				if s.Body == "alpha\n" {
					result = "alpha\nbeta\n"
				}
				span := map[string]any{"source_ref": "local", "start": 0, "end": s.ByteLength}
				response["patches"] = []any{map[string]any{"range": span, "before_text": nil, "before_sha256": s.SHA256, "replacement": result, "transform_id": ""}}
				response["decisions"] = []any{map[string]any{"hunk_id": "choice", "choice": "selected_local", "reason": "preserve source local intent", "sources": []any{span}, "discarded": func() []any {
					for _, remote := range in.Capture.Sources {
						if remote.Ref == "remote" {
							return []any{map[string]any{"source_ref": "remote", "start": 0, "end": remote.ByteLength}}
						}
					}
					return []any{}
				}()}}
			}
		}
		text, _ := json.Marshal(response)
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "completed", "output": []any{map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": string(text)}}}}})
	}))
	defer server.Close()
	settings := config.DefaultAISettings()
	settings.Mode = "auto"
	settings.Endpoint = server.URL
	settings.Model = "synthetic"
	settings.AllowedMounts = []model.MountID{mount}
	secret := "sk-synthetic-session"
	if _, err := m.SaveAISettings(ctx, AISetupRequest{Settings: settings, Secret: &secret, SessionOnly: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Start(ctx, mount, true); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	worker := m.workers[mount]
	m.mu.Unlock()
	worker.mu.Lock()
	worker.mu.Unlock()
	deadline := time.Now().Add(35 * time.Second)
	for time.Now().Before(deadline) {
		var tasks []ai.Task
		if er := m.callAI(ctx, "/tasks", nil, &tasks); er == nil {
			for _, task := range tasks {
				if task.Target.EntryID == entryID && task.Completed != nil {
					source.mu.Lock()
					body := string(source.body)
					source.mu.Unlock()
					if body != "amount 120\n\nstable\n" {
						t.Fatal("background repair bytes", body)
					}
					cancel()
					select {
					case err := <-runnerDone:
						if err != nil {
							t.Fatal(err)
						}
					case <-time.After(5 * time.Second):
						t.Fatal("runner did not exit")
					}
					return
				}
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	var tasks []ai.Task
	_ = m.callAI(ctx, "/tasks", nil, &tasks)
	status, statusErr := m.Status(ctx, mount)
	t.Fatalf("automatic worker/runner did not finish: tasks=%+v status=%+v err=%v", tasks, status, statusErr)
}
