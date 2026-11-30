package manager

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/rclone/rclone/internal/bridge/store"
	syncer "github.com/rclone/rclone/internal/bridge/sync"
	"github.com/rclone/rclone/lib/larkcli"
	"github.com/stretchr/testify/require"
)

type aiDiscoverySource struct {
	syncer.Source
	mu          sync.Mutex
	body        []byte
	parent      string
	writes      int
	uploadToken string
}

func TestAIProcessorSharesTechnicalDiagnosisThroughAuthenticatedWorker(t *testing.T) {
	m, mount, _, stop := fixture(t, nil)
	defer stop()
	ctx := context.Background()
	var probes, diagnoses atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Instructions string `json:"instructions"`
			Input        []struct {
				Content []struct{ Text string } `json:"content"`
			} `json:"input"`
		}
		if json.NewDecoder(r.Body).Decode(&request) != nil || len(request.Input) != 1 || len(request.Input[0].Content) != 1 {
			http.Error(w, "invalid fixture request", http.StatusBadRequest)
			return
		}
		wire := request.Input[0].Content[0].Text
		var in struct {
			Kind      string                     `json:"task_kind"`
			Objective string                     `json:"objective"`
			Facts     map[string]json.RawMessage `json:"technical_evidence"`
		}
		if err := json.Unmarshal([]byte(wire), &in); err != nil || in.Kind != "diagnose" {
			http.Error(w, "wrong fixture task", http.StatusBadRequest)
			return
		}
		summary := "上游服务暂不可用，等待恢复。"
		if _, marker, found := strings.Cut(in.Objective, "Set summary to exactly "); found {
			probes.Add(1)
			summary, _, _ = strings.Cut(marker, " and ")
		} else {
			diagnoses.Add(1)
			if string(in.Facts["cause"]) != `"service_unavailable"` || !strings.Contains(request.Instructions, "facts common") ||
				strings.Contains(wire, "controlled-provider-token") || strings.Contains(wire, string(mount)) || strings.Contains(wire, "capture") {
				t.Errorf("expected only allowlisted technical facts")
				http.Error(w, "invalid technical facts", http.StatusBadRequest)
				return
			}
		}
		response, _ := json.Marshal(map[string]any{"schema_version": "1", "task_kind": "diagnose", "assessment": "repairable", "summary": summary,
			"evidence_refs": []any{}, "patches": []any{}, "decisions": []any{}, "recovery_actions": []any{}, "rule_proposal": nil, "missing_evidence": []any{}, "stop_reason": nil})
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "completed", "usage": map[string]int{"input_tokens": 5, "output_tokens": 7},
			"output": []any{map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": string(response)}}}}})
	}))
	defer server.Close()
	s := config.DefaultAISettings()
	s.Mode, s.Endpoint, s.Model, s.AllowedMounts = "diagnose", server.URL, "fixture-responses", []model.MountID{mount}
	s.SecretRef = "local:" + uuid.NewString()
	require.NoError(t, platform.SaveLocalAISecret(ctx, m.aiLocalKeyDir(), s.SecretRef, []byte("sk-synthetic-model-server")))
	_, err := config.SaveAISettings(ctx, config.AISettingsPath(m.options.ConfigFile), 0, s)
	require.NoError(t, err)
	stores := make(chan *store.Store, 1)
	original := m.factory
	m.factory = func(ctx context.Context, spec mountSpec) (*workerServices, error) {
		worker, err := original(ctx, spec)
		if err != nil {
			return nil, err
		}
		engine, err := syncer.New(syncer.Dependencies{Store: worker.store, Source: &aiDiscoverySource{},
			Publisher: syncer.PublisherFunc(func(context.Context, model.PublishCandidate) error {
				return model.ErrUnsupportedContent
			}), AIRefreshDirectory: func(context.Context, model.EntryID) error {
				t.Error("diagnose mode dispatched a directory refresh")
				return model.ErrUnsupportedContent
			}, AISettings: func(context.Context) (config.AISettings, error) {
				return config.LoadAISettings(config.AISettingsPath(m.ConfigFile()))
			}, AIAdmission: m.withAIConfigAdmission, AIRequestAllowed: m.allowedAIRequest}, syncer.Options{})
		if err != nil {
			return nil, err
		}
		worker.captureAI, worker.recoveryDescriptorsAI = engine.CaptureAI, engine.AIRecoveryDescriptors
		stores <- worker.store
		return worker, nil
	}
	_, err = m.Start(ctx, mount, true)
	require.NoError(t, err)
	mountStore := <-stores
	spec, err := m.spec(ctx, mount)
	require.NoError(t, err)
	require.NoError(t, m.recordAICredentialEpoch(ctx, spec.Profile.ID, spec.Profile.IdentityHash))
	directories := map[model.EntryID]bool{}
	for _, path := range []string{"north/pending", "south/pending", "west/pending"} {
		entry, err := mountStore.ObserveEntry(ctx, store.Observation{Remote: path, Kind: model.KindFolder, Token: "controlled-provider-token:" + path})
		require.NoError(t, err)
		directories[entry.ID] = true
		f := model.OnlineFailure{SchemaVersion: 1, ID: uuid.NewString(), Operation: "directory_list", Phase: "directory_observation", Cause: "service_unavailable", Outcome: "not_dispatched", Action: "wait_backoff", At: time.Now().Add(-time.Hour)}
		require.NoError(t, mountStore.RecordDirectoryOnline(ctx, entry, &f))
	}
	root, err := m.aiRoot(ctx)
	require.NoError(t, err)
	repo, err := ai.OpenRepository(root)
	require.NoError(t, err)
	defer repo.Close()
	require.NoError(t, m.pollAIFailures(ctx, repo))
	tasks, err := repo.Tasks(ctx)
	require.NoError(t, err)
	tasks = slices.DeleteFunc(tasks, func(task ai.Task) bool { return task.Target.Type != "directory_entry" })
	require.Len(t, tasks, 3)
	secrets := platform.NewAISecretsWithLocalDir(m.aiLocalKeyDir())
	defer secrets.Close()
	process := m.aiProcessor(repo, secrets)
	for i, task := range tasks {
		require.True(t, directories[task.Target.EntryID])
		delete(directories, task.Target.EntryID)
		require.Equal(t, "queued", task.State)
		queued, err := process(ctx, task)
		require.NoError(t, err)
		require.Equal(t, "diagnosing", queued.State, queued.LastError)
		if i == 2 {
			require.NoError(t, m.recordAICredentialEpoch(ctx, spec.Profile.ID, spec.Profile.IdentityHash))
		}
		completed, err := process(ctx, queued)
		require.NoError(t, err)
		require.Equal(t, "completed", completed.State, completed.LastError)
		require.Equal(t, "上游服务暂不可用，等待恢复。", completed.Summary)
		require.Nil(t, completed.Recovery)
	}
	require.EqualValues(t, 1, probes.Load())
	require.EqualValues(t, 2, diagnoses.Load())
	usage, err := repo.BudgetUsage(ctx, s.Budgets.DailyCalls, time.Now())
	require.NoError(t, err)
	require.Equal(t, 3, usage.Used)
	require.EqualValues(t, 15, usage.InputTokens)
	require.EqualValues(t, 21, usage.OutputTokens)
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
	s.writes++
	s.uploadToken = token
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
	testAIFailureDiscoveredByRunnerAndWorker(t, "new")
}

func TestAINativeAdoptsPersistedFailureTaskWithoutRequeue(t *testing.T) {
	testAIFailureDiscoveredByRunnerAndWorker(t, "adopted")
}

func TestAINativeUpgradeArchivesSavedPlanBeforeRepair(t *testing.T) {
	for _, mode := range []string{"saved_plan", "protected_saved_plan"} {
		t.Run(mode, func(t *testing.T) { testAIFailureDiscoveredByRunnerAndWorker(t, mode) })
	}
}

func TestAIRetainedFileRepairUsesOriginalWorkerAndProviderReadback(t *testing.T) {
	testAIFailureDiscoveredByRunnerAndWorker(t, "moved")
}

func TestAIRetainedFileRepairRecoversAuthoritativelyUnacceptedApply(t *testing.T) {
	testAIFailureDiscoveredByRunnerAndWorker(t, "unsent")
}

func testAIFailureDiscoveredByRunnerAndWorker(t *testing.T, mode string) {
	t.Helper()
	retained, moved := mode != "new", mode == "moved" || mode == "unsent"
	savedPlan := mode == "saved_plan" || mode == "protected_saved_plan"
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
	var applyCalls atomic.Int32
	var originalApply atomic.Pointer[model.AIApplyRequest]
	var unaccepted atomic.Pointer[model.AIApplyRequest]
	var lateDeliveryFenced atomic.Bool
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
		if moved {
			services.applyAI = func(ctx context.Context, req model.AIApplyRequest) (model.AIApplyReceipt, error) {
				attempt := applyCalls.Add(1)
				if mode == "unsent" {
					if attempt == 1 {
						unaccepted.Store(&req)
						return model.AIApplyReceipt{}, model.ErrUnknownResult
					}
					_, lateErr := engine.ApplyAIPlan(ctx, *unaccepted.Load())
					lateDeliveryFenced.Store(errors.Is(lateErr, model.ErrVersionChanged))
				}
				if _, err := engine.ApplyAIPlan(ctx, req); err != nil {
					return model.AIApplyReceipt{}, err
				}
				originalApply.Store(&req)
				return model.AIApplyReceipt{}, model.ErrUnknownResult
			}
		}
		services.completeAI = engine.CompletedAIRepair
		services.learnAI = engine.LearnAIResult
		return services, nil
	}
	var historicalBodySent atomic.Bool
	var paidCalls atomic.Int32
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
		paidCalls.Add(1)
		if strings.Contains(payload.Input[0].Content[0].Text, "historical draft used only for audit") {
			historicalBodySent.Store(true)
		}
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
	var originalTaskID, originalCycleID string
	var originalWorkerRoot, originalAIRoot string
	var oldPlan ai.Task
	originalChargeAt := time.Now().UTC()
	if retained {
		if _, err := m.Start(ctx, mount, true); err != nil {
			t.Fatal(err)
		}
		spec, err := m.spec(ctx, mount)
		if err != nil {
			t.Fatal(err)
		}
		scope := ai.FailureScope{ConfigID: hashConfig(m.ConfigFile()), MountID: mount, ProfileID: spec.Profile.ID, IdentityHash: spec.Profile.IdentityHash}
		root, err := m.aiRoot(ctx)
		if err != nil {
			t.Fatal(err)
		}
		originalAIRoot = root
		var original *ai.Repository
		switch {
		case moved:
			original = newNativeRetainedReceiptRepository(t, ctx, m, root)
			originalWorkerRoot = spec.Paths.Root
		case mode == "protected_saved_plan":
			account := ai.RepositoryAccount{ProfileID: scope.ProfileID, IdentityHash: scope.IdentityHash}
			original, err = ai.OpenProtectedRepository(ctx, root, ai.RepositoryScope{ConfigID: scope.ConfigID, Accounts: []ai.RepositoryAccount{account}}, m.domain, ai.RepositoryOptions{})
			require.NoError(t, err)
		default:
			original, err = ai.OpenRepository(root)
			require.NoError(t, err)
		}
		defer original.Close()
		deadline := time.Now().Add(10 * time.Second)
		for originalTaskID == "" && time.Now().Before(deadline) {
			cursor, err := original.FailureCursor(ctx, scope)
			if err != nil {
				t.Fatal(err)
			}
			req := model.AIFailurePageRequest{MountID: mount, After: cursor.After, Limit: 100}
			if !cursor.Complete {
				req.Through = cursor.Through
			}
			page, err := m.AIFailuresPage(ctx, mount, req)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = original.AcceptFailurePage(ctx, scope, page, 1); err != nil {
				t.Fatal(err)
			}
			tasks, err := original.Tasks(ctx)
			if err != nil {
				t.Fatal(err)
			}
			for _, task := range tasks {
				if task.Target.EntryID == entryID && task.OriginalFailure != nil && (!(moved || savedPlan) || task.Target.ConflictID != "") {
					originalTaskID, originalCycleID = task.ID, task.CycleID
					if moved {
						task.State, task.ResumeState = "waiting_condition", "diagnosing"
						task.Wait = &ai.WaitState{Reason: ai.WaitAIConfiguration, TaskID: task.ID, CycleID: task.CycleID, OwnerKey: task.OwnerKey,
							EpisodeID: task.EpisodeID, Target: task.Target, ResumeState: task.ResumeState,
							Condition: ai.ResumeCondition{Event: "model_configuration_changed", Epoch: ai.ModelConfigurationEpoch(config.DefaultAISettings())}}
						_, err = original.SaveTask(ctx, task)
						require.NoError(t, err)
					}
					if savedPlan {
						task.State = "validating"
						task.Capture = &model.AICapture{Expected: model.AIExpected{Target: task.Target, InputHash: strings.Repeat("a", 64)},
							Sources: []model.AISource{{Ref: "local", Side: "local", Body: []byte("historical draft used only for audit")}}}
						task.Response = &model.AIResponse{Summary: "original saved plan"}
						oldPlan, err = original.SaveTask(ctx, task)
						require.NoError(t, err)
						attempt, err := original.ReserveCall(ctx, task.CycleID, "merge", settings.Budgets, originalChargeAt)
						require.NoError(t, err)
						require.NoError(t, original.FinishCall(ctx, attempt, ai.Usage{InputTokens: 5, OutputTokens: 4}, originalChargeAt))
					}
					break
				}
			}
			if originalTaskID == "" {
				time.Sleep(50 * time.Millisecond)
			}
		}
		if originalTaskID == "" {
			t.Fatal("the actual worker produced no original persisted failure")
		}
		if err := original.Close(); err != nil {
			t.Fatal(err)
		}
		if moved {
			require.NoError(t, m.updateConfig(ctx, func(c *config.Config) error {
				c.StateDir = filepath.Join(filepath.Dir(c.StateDir), "moved-file-ai")
				return nil
			}))
		}
	}
	secret := "sk-synthetic-session"
	if _, err := m.SaveAISettings(ctx, AISetupRequest{Settings: settings, Secret: &secret, SessionOnly: true}); err != nil {
		t.Fatal(err)
	}
	if !retained {
		if _, err := m.Start(ctx, mount, true); err != nil {
			t.Fatal(err)
		}
	}
	m.mu.Lock()
	worker := m.workers[mount]
	m.mu.Unlock()
	worker.mu.Lock()
	worker.mu.Unlock()
	testTimeout := 35 * time.Second
	if mode == "unsent" {
		testTimeout = 55 * time.Second
	}
	deadline := time.Now().Add(testTimeout)
	for time.Now().Before(deadline) {
		var tasks []ai.Task
		var readErr error
		if moved {
			var task ai.Task
			readErr = m.callAI(ctx, "/task", struct{ ID string }{originalTaskID}, &task)
			tasks = []ai.Task{task}
		} else {
			readErr = m.callAI(ctx, "/tasks", nil, &tasks)
		}
		if readErr == nil {
			for _, task := range tasks {
				if task.Target.EntryID == entryID && task.Completed != nil {
					if retained && (task.ID != originalTaskID || task.CycleID != originalCycleID) {
						t.Fatal("rebound legacy episode did not retain original task and cycle")
					}
					source.mu.Lock()
					body := string(source.body)
					source.mu.Unlock()
					if body != "amount 120\n\nstable\n" {
						t.Fatal("background repair bytes", body)
					}
					if moved {
						request := originalApply.Load()
						require.NotNil(t, request)
						if mode == "unsent" {
							require.EqualValues(t, 2, applyCalls.Load())
							prior := unaccepted.Load()
							require.NotNil(t, prior)
							require.NotEqual(t, prior.RequestID, request.RequestID)
							require.True(t, lateDeliveryFenced.Load(), "the unaccepted prior request was durably retired")
						} else {
							require.EqualValues(t, 1, applyCalls.Load())
						}
						require.Equal(t, request.RequestID, task.Completed.Receipt.RequestID)
						require.Equal(t, request.CandidateHash, task.Completed.OutputHash)
						ep, key, err := readEndpointAt(originalWorkerRoot, mount, m.ConfigFile())
						require.NoError(t, err)
						var actual model.AICompletedRepair
						require.NoError(t, callEndpoint(ctx, ep, key, "/ai/completed", struct{ ID string }{request.RequestID}, &actual))
						require.Equal(t, *task.Completed, actual, "the retained result must match the original Worker receipt")
						observation, err := source.ObserveFile(ctx, "document")
						require.NoError(t, err)
						defer observation.Reader.Close()
						readback, err := io.ReadAll(observation.Reader)
						require.NoError(t, err)
						require.Equal(t, "amount 120\n\nstable\n", string(readback))
						require.Equal(t, task.Completed.OutputHash, observation.Identity.SHA256)
						source.mu.Lock()
						writes, token := source.writes, source.uploadToken
						source.mu.Unlock()
						require.Equal(t, 1, writes)
						require.Equal(t, "document", token)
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
					if savedPlan {
						before := context.Background()
						old := offlineCoordinatedChargeRepository(t, m, originalAIRoot)
						defer old.Close()
						evidence, err := old.Evidence(before, oldPlan.ID)
						require.NoError(t, err)
						require.Contains(t, evidence.Archived, oldPlan)
						usage, err := old.BudgetUsage(before, settings.Budgets.DailyCalls, originalChargeAt)
						require.NoError(t, err)
						require.Equal(t, 1+int(paidCalls.Load()), usage.Used)
						require.False(t, historicalBodySent.Load())
						source.mu.Lock()
						writes := source.writes
						source.mu.Unlock()
						require.Equal(t, 1, writes)
					}
					return
				}
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	var tasks []ai.Task
	if moved {
		var task ai.Task
		err := m.callAI(ctx, "/task", struct{ ID string }{originalTaskID}, &task)
		t.Fatalf("retained file repair stayed %q (%s) after %d apply calls: %v", task.State, task.LastError, applyCalls.Load(), err)
	}
	_ = m.callAI(ctx, "/tasks", nil, &tasks)
	status, statusErr := m.Status(ctx, mount)
	t.Fatalf("automatic worker/runner did not finish: tasks=%+v status=%+v err=%v", tasks, status, statusErr)
}
