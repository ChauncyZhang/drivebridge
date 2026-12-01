package manager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
)

func TestAIFailureIntakeUsesCapacityAtAuthenticatedPageCommit(t *testing.T) {
	m, mount, _, stop := fixture(t, nil)
	defer stop()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := m.Start(ctx, mount, true); err != nil {
		t.Fatal(err)
	}
	spec, err := m.spec(ctx, mount)
	if err != nil {
		t.Fatal(err)
	}
	ep, _, err := m.readEndpoint(mount)
	if err != nil {
		t.Fatal(err)
	}
	path := config.AISettingsPath(m.ConfigFile())
	s := config.DefaultAISettings()
	s.Mode, s.Endpoint, s.Model, s.AllowedMounts = "auto", "https://example.invalid/responses", "controlled", []model.MountID{mount}
	s.Budgets.QueueSize = 3
	s, err = config.SaveAISettings(ctx, path, s.Revision, s)
	if err != nil {
		t.Fatal(err)
	}
	repo, err := ai.OpenRepository(filepath.Join(spec.Paths.Root, "test-queue"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	if _, err := repo.EnqueueWithLimit(ctx, model.AITarget{MountID: mount, EntryID: "occupied"}, "controlled", "input", s.Budgets.QueueSize); err != nil {
		t.Fatal(err)
	}
	page := model.AIFailurePage{SchemaVersion: 1, MountID: mount, ProfileID: spec.Profile.ID, IdentityHash: spec.Profile.IdentityHash, Done: true, Next: 1, Through: 1}
	page.Items = []model.AIFailure{{SchemaVersion: 1, Seq: 1, EpisodeID: "original", Domain: "directory", EvidenceHash: "original-evidence", Target: model.AITarget{Type: "directory_entry", MountID: mount, ProfileID: spec.Profile.ID, EntryID: model.EntryID(uuid.NewString())}, Failure: model.OnlineFailure{Cause: "api_error_unknown"}}}
	result := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		out := envelope{InstanceID: ep.InstanceID, PID: ep.PID, MountID: mount, ConfigFile: ep.ConfigFile, Ready: true, Data: json.RawMessage(`[]`)}
		if r.URL.Path == "/ai/failures" {
			next := s
			next.Budgets.QueueSize = 1
			_, err := config.SaveAISettings(r.Context(), path, s.Revision, next)
			result <- err
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			out.Data, _ = json.Marshal(page)
		} else if r.URL.Path == "/history/status" {
			out.Data, _ = json.Marshal(model.HistoryStatus{State: "synced", UsageAt: time.Now()})
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	defer server.Close()
	fake := ep
	fake.Address = server.URL
	if err := m.writeEndpoint(mount, fake); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.writeEndpoint(mount, ep) }()
	if err := m.pollAIFailures(ctx, repo); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		if err != nil {
			t.Fatal("settings lock blocked a worker response", err)
		}
	default:
		t.Fatal("did not read authenticated page")
	}
	tasks, err := repo.Tasks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 2 {
		t.Fatalf("expected both tasks in the durable queue, got %d", len(tasks))
	}
	if tasks[1].Target != page.Items[0].Target || tasks[1].State != "waiting_slot" {
		t.Fatalf("failure claimed an already occupied slot: state=%s", tasks[1].State)
	}
}

// This uses the real authenticated worker port and its real store. The worker
// UI status can show only queued rows without hiding any failure from this API.
func TestAIFailurePageAuthenticatedScopeAndIndependentFacts(t *testing.T) {
	m, mount, _, stop := fixture(t, nil)
	defer stop()
	ctx := context.Background()
	stores := make(chan *store.Store, 1)
	original := m.factory
	m.factory = func(ctx context.Context, spec mountSpec) (*workerServices, error) {
		s, err := original(ctx, spec)
		if err == nil {
			s.directoryStatus = func(context.Context) (model.DirectoryIndexStatus, error) {
				return model.DirectoryIndexStatus{Failed: 3, Recent: []model.DirectoryRefreshStatus{{State: "queued"}}}, nil
			}
			stores <- s.store
		}
		return s, err
	}
	if _, err := m.Start(ctx, mount, true); err != nil {
		t.Fatal(err)
	}
	s := <-stores
	want := map[model.EntryID]string{}
	for i := 0; i < 11; i++ {
		e, err := s.ObserveEntry(ctx, store.Observation{Remote: fmt.Sprintf("directory-%d", i), Kind: model.KindFolder, Token: fmt.Sprintf("provider-token-%d", i)})
		if err != nil {
			t.Fatal(err)
		}
		if i < 3 {
			code := fmt.Sprintf("controlled-%d", i)
			f := model.OnlineFailure{SchemaVersion: 1, ID: code, Cause: "api_error_unknown", APICode: code, At: time.Now()}
			if err := s.RecordDirectoryOnline(ctx, e, &f); err != nil {
				t.Fatal(err)
			}
			want[e.ID] = code
		}
	}
	req := model.AIFailurePageRequest{MountID: mount, Limit: 2}
	for scans := 0; scans < 10; scans++ {
		page, err := m.AIFailuresPage(ctx, mount, req)
		if err != nil {
			t.Fatal(err)
		}
		if page.Indexing {
			continue
		}
		for _, f := range page.Items {
			if code, ok := want[f.Target.EntryID]; !ok || code != f.Failure.APICode || f.Target.MountID != mount {
				t.Fatalf("wrong individual evidence: %+v", f)
			}
			delete(want, f.Target.EntryID)
		}
		if page.Done {
			break
		}
		req.After, req.Through = page.Next, page.Through
	}
	if len(want) != 0 {
		t.Fatalf("authenticated discovery lost %d failures", len(want))
	}
	bad := model.AIFailurePageRequest{MountID: "different-mount"}
	if _, err := m.AIFailuresPage(ctx, mount, bad); err == nil {
		t.Fatal("manager accepted another scope")
	}
	var result model.AIFailurePage
	if err := m.call(ctx, mount, "/ai/failures", bad, &result); err == nil {
		t.Fatal("worker accepted another scope")
	}
	c, err := m.LoadConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	originalProfile, originalRemote := c.Profiles[0], c.Remotes[0]
	for _, scenario := range []string{"different_profile", "different_identity"} {
		c.Profiles[0], c.Remotes[0] = originalProfile, originalRemote
		if scenario == "different_profile" {
			c.Profiles[0].ID = model.ProfileID(uuid.NewString())
			c.Remotes[0].ProfileID = c.Profiles[0].ID
		} else {
			c.Profiles[0].IdentityHash = strings.Repeat("b", 64)
		}
		if err := config.Save(m.options.ConfigFile, c); err != nil {
			t.Fatal(err)
		}
		if _, err := m.AIFailuresPage(ctx, mount, model.AIFailurePageRequest{MountID: mount}); !errors.Is(err, ErrInstanceChanged) {
			t.Fatalf("%s: old worker facts accepted after account change: %v", scenario, err)
		}
	}
	c.Profiles[0], c.Remotes[0] = originalProfile, originalRemote
	if err := config.Save(m.options.ConfigFile, c); err != nil {
		t.Fatal(err)
	}
}

func TestAIFailurePollFindsAllBehindQueuedRecentAndFullQueue(t *testing.T) {
	m, mount, _, stop := fixture(t, nil)
	defer stop()
	ctx := context.Background()
	// This fixture's launcher can start only a mount worker. A supervisor tick
	// racing this discovery-only test must not start a second mount worker for
	// the _ai_runner role: its ownership probe would itself read /status.
	workerSpawn := m.spawn
	m.spawn = func(ctx context.Context, args []string, log string) (int, error) {
		for _, arg := range args {
			if arg == "_ai_runner" {
				return 0, ErrUnavailable
			}
		}
		return workerSpawn(ctx, args, log)
	}
	stores := make(chan *store.Store, 1)
	var statusReads, modelCalls atomic.Int32
	original := m.factory
	m.factory = func(ctx context.Context, spec mountSpec) (*workerServices, error) {
		s, err := original(ctx, spec)
		if err == nil {
			s.directoryStatus = func(context.Context) (model.DirectoryIndexStatus, error) {
				statusReads.Add(1)
				recent := make([]model.DirectoryRefreshStatus, 8)
				for i := range recent {
					recent[i].State = "queued"
				}
				return model.DirectoryIndexStatus{Known: 10100, Failed: 100, Recent: recent, Online: &model.OnlineRecord{Last: &model.OnlineFailure{ID: "global-last", Cause: "api_error_unknown"}}}, nil
			}
			stores <- s.store
		}
		return s, err
	}
	if _, err := m.Start(ctx, mount, true); err != nil {
		t.Fatal(err)
	}
	s := <-stores
	want := map[model.EntryID]string{}
	seedStart := time.Now()
	parent, err := s.EnsureEntry(ctx, "", model.KindFolder)
	if err != nil {
		t.Fatal(err)
	}
	seedRows := make([]store.Observation, 10100)
	for i := range seedRows {
		seedRows[i] = store.Observation{Remote: fmt.Sprintf("controlled-folder-%05d", i), Kind: model.KindFolder, Token: fmt.Sprintf("controlled-token-%d", i)}
	}
	// Use the production atomic listing API. Ten thousand separate durable
	// commits test filesystem latency rather than discovery completeness.
	if err := s.AdoptDirectory(ctx, parent, seedRows); err != nil {
		t.Fatal(err)
	}
	entries, err := s.Entries(ctx, "")
	if err != nil || len(entries) != len(seedRows) {
		t.Fatalf("listing seed: %d entries, %v", len(entries), err)
	}
	for i := 0; i < 10100; i++ {
		if i < 100 {
			en, err := s.EntryByRemote(ctx, seedRows[i].Remote)
			if err != nil {
				t.Fatal(err)
			}
			code := fmt.Sprintf("upstream-%d", i)
			// V01 measures discovery and capacity after normal directory
			// retry backoff has elapsed. Cooling tasks have a separate test.
			f := model.OnlineFailure{SchemaVersion: 1, ID: code, Cause: "api_error_unknown", APICode: code, At: time.Now().Add(-time.Minute)}
			if err := s.RecordDirectoryOnline(ctx, en, &f); err != nil {
				t.Fatal(err)
			}
			want[en.ID] = code
		}
	}
	t.Logf("seeded 10000 healthy +100 failed source objects in %s", time.Since(seedStart))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { modelCalls.Add(1); w.WriteHeader(500) }))
	defer server.Close()
	settings := config.DefaultAISettings()
	settings.Mode, settings.Endpoint, settings.Model, settings.AllowedMounts = "auto", server.URL, "controlled", []model.MountID{mount}
	if _, err := config.SaveAISettings(ctx, config.AISettingsPath(m.options.ConfigFile), 0, settings); err != nil {
		t.Fatal(err)
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo, err := ai.OpenRepository(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	beforeStatus := statusReads.Load()
	// Force that competing role launch instead of depending on the 30s tick.
	if err := m.EnsureAIRunner(ctx); !errors.Is(err, ErrUnavailable) {
		t.Fatal("discovery fixture admitted a runner as a mount worker", err)
	}
	start := time.Now()
	call, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	for i := 0; i < 2; i++ {
		if err := m.pollAIFailures(call, repo); err != nil {
			t.Fatal(err)
		}
		tasks, err := repo.Tasks(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(tasks) == 100 {
			break
		}
	}
	tasks, err := repo.Tasks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	queued, waiting := 0, 0
	for _, task := range tasks {
		if task.State == "queued" {
			queued++
		}
		if task.State == "waiting_slot" {
			waiting++
		}
	}
	if len(tasks) != 100 || queued != 20 || waiting != 80 {
		t.Fatalf("lost overflow/Recent failures: %d tasks, %d queued, %d waiting", len(tasks), queued, waiting)
	}
	if time.Since(start) > 20*time.Second {
		t.Fatal("discovery exceeded two scan intervals")
	}
	spec, err := m.spec(ctx, mount)
	if err != nil {
		t.Fatal(err)
	}
	scope := ai.FailureScope{ConfigID: hashConfig(m.options.ConfigFile), MountID: mount, ProfileID: spec.Profile.ID, IdentityHash: spec.Profile.IdentityHash}
	rows, err := repo.FailureInventory(ctx, scope)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		code, ok := want[row.Failure.Target.EntryID]
		if !ok || code != row.Failure.Failure.APICode {
			t.Fatalf("shared/lost per-object evidence: %+v", row)
		}
		delete(want, row.Failure.Target.EntryID)
	}
	if len(want) != 0 {
		t.Fatalf("lost %d failure owners", len(want))
	}
	if statusReads.Load() != beforeStatus || modelCalls.Load() != 0 {
		t.Fatal("pure discovery used UI status or invoked model")
	}
	if err := repo.Close(); err != nil {
		t.Fatal(err)
	}
	repo, err = ai.OpenRepository(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.pollAIFailures(ctx, repo); err != nil {
		t.Fatal(err)
	}
	after, err := repo.Tasks(ctx)
	if err != nil || len(after) != 100 {
		t.Fatalf("restart duplicated or lost intake: %d, %v", len(after), err)
	}
}

func TestAIFailurePollUnsupportedProtocolNeverBecomesHealthyEmpty(t *testing.T) {
	m, mount, _, stop := fixture(t, nil)
	defer stop()
	ctx := context.Background()
	if _, err := m.Start(ctx, mount, true); err != nil {
		t.Fatal(err)
	}
	spec, err := m.spec(ctx, mount)
	if err != nil {
		t.Fatal(err)
	}
	settings := config.DefaultAISettings()
	settings.Mode, settings.Endpoint, settings.Model, settings.AllowedMounts = "auto", "https://example.invalid/responses", "controlled", []model.MountID{mount}
	if _, err := config.SaveAISettings(ctx, config.AISettingsPath(m.options.ConfigFile), 0, settings); err != nil {
		t.Fatal(err)
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo, err := ai.OpenRepository(root)
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	ep, key, err := m.readEndpoint(mount)
	if err != nil {
		t.Fatal(err)
	}
	var malformed atomic.Bool
	var uiReads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+key {
			w.WriteHeader(403)
			return
		}
		out := envelope{InstanceID: ep.InstanceID, PID: ep.PID, MountID: mount, ConfigFile: ep.ConfigFile, Ready: true}
		switch r.URL.Path {
		case "/ai/rule-resolutions":
			out.Data = json.RawMessage(`[]`)
		case "/ai/failures":
			if !malformed.Load() {
				out.Error = &Error{Code: "config"}
			} else {
				p := model.AIFailurePage{SchemaVersion: 1, MountID: mount, ProfileID: spec.Profile.ID, IdentityHash: spec.Profile.IdentityHash, Through: 1, Next: 1, Done: true, Items: []model.AIFailure{{SchemaVersion: 1, Seq: 1, Domain: "file", EpisodeID: "episode", EvidenceHash: "hash", Target: model.AITarget{Type: "invented", MountID: mount, ProfileID: spec.Profile.ID, EntryID: "entry"}}}}
				out.Data, _ = json.Marshal(p)
			}
		case "/status":
			uiReads.Add(1)
			out.Data, _ = json.Marshal(model.MountStatus{SchemaVersion: 1, MountID: mount, Running: true, CloudState: "synced"})
		default:
			out.Error = &Error{Code: "config"}
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	defer server.Close()
	defer func() { _ = m.writeEndpoint(mount, ep) }()
	scope := ai.FailureScope{ConfigID: hashConfig(m.options.ConfigFile), MountID: mount, ProfileID: spec.Profile.ID, IdentityHash: spec.Profile.IdentityHash}
	for _, invalid := range []bool{false, true} {
		malformed.Store(invalid)
		legacy := ep
		legacy.Address = server.URL
		if err := m.writeEndpoint(mount, legacy); err != nil {
			t.Fatal(err)
		}
		if err := m.pollAIFailures(ctx, repo); err != nil {
			t.Fatalf("failed to retain explicit protocol wait: %v", err)
		}
		cursor, err := repo.FailureCursor(ctx, scope)
		if err != nil || cursor.State != "waiting_upgrade" || cursor.Complete {
			t.Fatalf("missing explicit upgrade wait: %+v, %v", cursor, err)
		}
		health, err := repo.FailureHealth(ctx)
		if err != nil || health.State != "incomplete" {
			t.Fatalf("legacy/malformed port treated as healthy: %+v, %v", health, err)
		}
		if err := m.writeEndpoint(mount, ep); err != nil {
			t.Fatal(err)
		}
		if err := m.pollAIFailures(ctx, repo); err != nil {
			t.Fatal(err)
		}
		cursor, err = repo.FailureCursor(ctx, scope)
		if err != nil || !cursor.Complete || cursor.State != "ready" {
			t.Fatalf("new worker did not resume original cursor: %+v, %v", cursor, err)
		}
	}
	if uiReads.Load() != 0 {
		t.Fatal("protocol failure fell back to a truncated UI status")
	}
}

func TestAIFailurePollHistoryUsesProfileOwnerAndIndependentResolution(t *testing.T) {
	m, mount, _, stop := fixture(t, nil)
	defer stop()
	ctx := context.Background()
	if _, err := m.Start(ctx, mount, true); err != nil {
		t.Fatal(err)
	}
	spec, err := m.spec(ctx, mount)
	if err != nil {
		t.Fatal(err)
	}
	w := m.localWorker(mount)
	w.mu.Lock()
	w.historyState = model.HistoryStatus{State: "synced", MaintenanceError: "history_timeout", Bytes: 6 << 30, BudgetBytes: 5 << 30, OverBudget: true, UsageAt: time.Now()}
	w.mu.Unlock()
	settings := config.DefaultAISettings()
	settings.Mode, settings.Endpoint, settings.Model, settings.AllowedMounts = "auto", "https://example.invalid/responses", "controlled", []model.MountID{mount}
	if _, err := config.SaveAISettings(ctx, config.AISettingsPath(m.options.ConfigFile), 0, settings); err != nil {
		t.Fatal(err)
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo, err := ai.OpenRepository(root)
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	for i := 0; i < 2; i++ {
		if err := m.pollAIFailures(ctx, repo); err != nil {
			t.Fatal(err)
		}
	}
	tasks, err := repo.Tasks(ctx)
	if err != nil || len(tasks) != 1 {
		t.Fatalf("history failure missing or duplicated: %d, %v", len(tasks), err)
	}
	task := tasks[0]
	if task.Target.Type != "profile_history" || task.Target.ProfileID != spec.Profile.ID || task.Target.EntryID != "" || task.Target.MountID != "" || task.State != "waiting_maintenance" {
		t.Fatalf("history failure routed as a file: %+v", task)
	}
	health, err := repo.FailureHealth(ctx)
	if err != nil || health.Domains["history"] != 1 || health.State != "issues" {
		t.Fatalf("history failure hidden by file sync: %+v, %v", health, err)
	}
	w.mu.Lock()
	w.historyState = model.HistoryStatus{State: "synced", Bytes: 4 << 30, BudgetBytes: 5 << 30, UsageAt: time.Now()}
	w.mu.Unlock()
	if err := m.pollAIFailures(ctx, repo); err != nil {
		t.Fatal(err)
	}
	after, err := repo.Task(ctx, task.ID)
	if err != nil || after.State != "waiting_recheck" || after.Completed != nil || after.CycleID != task.CycleID {
		t.Fatalf("healthy measurement fabricated a maintenance completion: %+v, %v", after, err)
	}
}

func TestAIFailurePollTimeoutPersistsIncompleteCoverage(t *testing.T) {
	for _, route := range []string{"/ai/failures", "/history/status"} {
		t.Run(route, func(t *testing.T) { checkAIFailureTimeout(t, route) })
	}
}

// Arm the same deadline only after the selected authenticated read is entered.
// Earlier valid RPCs/fsync cannot consume this fault's 200ms timeout budget.
type failureReadDeadlineContext struct {
	context.Context
	deadline atomic.Pointer[time.Time]
}

func (c *failureReadDeadlineContext) Deadline() (time.Time, bool) {
	if d := c.deadline.Load(); d != nil {
		return *d, true
	}
	return c.Context.Deadline()
}
func (c *failureReadDeadlineContext) Err() error {
	if c.Context.Err() != nil && errors.Is(context.Cause(c.Context), context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	return c.Context.Err()
}

func checkAIFailureTimeout(t *testing.T, route string) {
	m, mount, _, stop := fixture(t, nil)
	defer stop()
	ctx := context.Background()
	if _, err := m.Start(ctx, mount, true); err != nil {
		t.Fatal(err)
	}
	settings := config.DefaultAISettings()
	settings.Mode, settings.Endpoint, settings.Model, settings.AllowedMounts = "auto", "https://example.invalid/responses", "controlled", []model.MountID{mount}
	if _, err := config.SaveAISettings(ctx, config.AISettingsPath(m.options.ConfigFile), 0, settings); err != nil {
		t.Fatal(err)
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo, err := ai.OpenRepository(root)
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	w := m.localWorker(mount)
	w.mu.Lock()
	w.historyState = model.HistoryStatus{State: "synced", Bytes: 1 << 30, BudgetBytes: 5 << 30, UsageAt: time.Now()}
	w.mu.Unlock()
	if err := m.pollAIFailures(ctx, repo); err != nil {
		t.Fatal(err)
	}
	spec, err := m.spec(ctx, mount)
	if err != nil {
		t.Fatal(err)
	}
	scope := ai.FailureScope{ConfigID: hashConfig(m.options.ConfigFile), MountID: mount, ProfileID: spec.Profile.ID, IdentityHash: spec.Profile.IdentityHash}
	if route == "/history/status" {
		scope.MountID = ""
		scope.RepositoryID = "account-history"
	}
	before, err := repo.FailureCursor(ctx, scope)
	if err != nil || !before.Complete {
		t.Fatal("test needs a previously ready scan", err)
	}
	ep, _, err := m.readEndpoint(mount)
	if err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	var blockedReads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == route {
			blockedReads.Add(1)
			select {
			case entered <- struct{}{}:
			default:
			}
			select {
			case <-r.Context().Done():
			case <-release:
			}
			return
		}
		if route == "/history/status" && r.URL.Path == "/ai/failures" {
			time.Sleep(250 * time.Millisecond)
		}
		out := envelope{InstanceID: ep.InstanceID, PID: ep.PID, MountID: mount, ConfigFile: ep.ConfigFile, Ready: true, Data: json.RawMessage(`[]`)}
		if r.URL.Path == "/ai/failures" {
			var req model.AIFailurePageRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			out.Data, _ = json.Marshal(model.AIFailurePage{SchemaVersion: 1, MountID: mount, ProfileID: spec.Profile.ID, IdentityHash: spec.Profile.IdentityHash, After: req.After, Through: req.After, Next: req.After, Done: true})
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	defer server.Close()
	defer close(release)
	defer func() { _ = m.writeEndpoint(mount, ep) }()
	hung := ep
	hung.Address = server.URL
	if err := m.writeEndpoint(mount, hung); err != nil {
		t.Fatal(err)
	}
	base, cancel := context.WithCancelCause(ctx)
	defer cancel(context.Canceled)
	call := &failureReadDeadlineContext{Context: base}
	done := make(chan error, 1)
	go func() { done <- m.pollAIFailures(call, repo) }()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("poll ended before selected timeout boundary: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("poll never entered selected timeout boundary")
	}
	deadline := time.Now().Add(200 * time.Millisecond)
	call.deadline.Store(&deadline)
	timer := time.AfterFunc(200*time.Millisecond, func() { cancel(context.DeadlineExceeded) })
	defer timer.Stop()
	var pollErr error
	select {
	case pollErr = <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("poll ignored selected read deadline")
	}
	if !errors.Is(call.Err(), context.DeadlineExceeded) {
		t.Fatalf("selected read did not exhaust original 200ms deadline: %v", call.Err())
	}
	if blockedReads.Load() != 1 {
		t.Fatalf("test did not reach its injected timeout boundary: blocked=%d poll=%v", blockedReads.Load(), pollErr)
	}
	after, err := repo.FailureCursor(ctx, scope)
	if err != nil || after.Complete || after.State != "waiting_worker" || !after.UpdatedAt.After(before.UpdatedAt) {
		t.Fatalf("timed-out scan retained healthy coverage: %+v, %v", after, err)
	}
}
