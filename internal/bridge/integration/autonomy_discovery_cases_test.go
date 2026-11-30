package integration

import (
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
)

type autonomyDiscoveryFixture struct {
	ID        string        `json:"case_id"`
	Scenarios []string      `json:"scenario_ids"`
	Mode      string        `json:"mode"`
	Source    string        `json:"source"`
	Count     int           `json:"source_count"`
	PageSize  int           `json:"page_size"`
	Active    int           `json:"active_limit"`
	Condition string        `json:"condition,omitempty"`
	Reason    ai.WaitReason `json:"reason,omitempty"`
	Change    string        `json:"change,omitempty"`
	Expected  string        `json:"expected_disposition"`
}

func runAutonomyDiscoveryWakeCases(t *testing.T, plan []ai.AutonomyCase) {
	runFrozenAutonomyFixtures(t, "discovery-wake", 20, plan, func(t *testing.T, id string, c autonomyDiscoveryFixture) {
		if c.ID != id || len(c.Scenarios) == 0 || c.Count < 1 || c.PageSize < 1 || c.Active < 0 || c.Expected == "" {
			t.Fatal("invalid discovery fixture", id)
		}
		verifyAutonomyDiscoveryCase(t, c)
	})
}

type autonomyDiscoveryTrial struct {
	h           *harness
	repo        *ai.Repository
	root        string
	scope       ai.FailureScope
	directories []model.Entry
	fileJobs    map[model.EntryID]model.JobID
	namespaces  map[model.EntryID]string
}

func newAutonomyDiscoveryTrial(t *testing.T, c autonomyDiscoveryFixture) *autonomyDiscoveryTrial {
	t.Helper()
	h, _ := newAutonomyAIHarness(t)
	root := filepath.Join(h.root, "ai-discovery")
	repo, err := ai.OpenRepository(root)
	if err != nil {
		t.Fatal(err)
	}
	f := &autonomyDiscoveryTrial{h: h, repo: repo, root: root, scope: ai.FailureScope{
		ConfigID: "controlled-account", MountID: h.scope.MountID, ProfileID: h.scope.ProfileID, IdentityHash: h.scope.IdentityHash,
	}, fileJobs: map[model.EntryID]model.JobID{}, namespaces: map[model.EntryID]string{}}
	t.Cleanup(func() { _ = f.repo.Close() })
	for i := 0; i < c.Count; i++ {
		switch c.Source {
		case "directory":
			entry, err := h.store.ObserveEntry(h.ctx, store.Observation{Remote: fmt.Sprintf("directory-%d", i), Kind: model.KindFolder, Token: uuid.NewString()})
			if err != nil {
				t.Fatal(err)
			}
			cause := "protocol_error"
			if c.Reason == ai.WaitCredentials {
				cause = "auth_required"
			}
			failure := model.OnlineFailure{SchemaVersion: 1, ID: uuid.NewString(), Cause: cause, Outcome: "not_dispatched", At: time.Now().Add(-time.Hour)}
			if err := h.store.RecordDirectoryOnline(h.ctx, entry, &failure); err != nil {
				t.Fatal(err)
			}
			f.directories = append(f.directories, entry)
		case "file":
			_ = h.read("data.bin")
			entry := h.save("data.bin", "accepted original binary revision")
			jobs, err := h.store.Pending(h.ctx)
			if err != nil || len(jobs) != 1 || jobs[0].EntryID != entry.ID {
				t.Fatal("provider fault fixture missing its original durable job", err)
			}
			f.fileJobs[entry.ID] = jobs[0].ID
			h.cloud.mu.Lock()
			h.cloud.uploadLoseAndOffline = true
			h.cloud.mu.Unlock()
			if err := h.engine.SyncEntry(h.ctx, entry.ID); !errors.Is(err, model.ErrUnknownResult) {
				t.Fatal("expected lost upload response", err)
			}
			h.cloud.mu.Lock()
			h.cloud.offline = false
			h.cloud.mu.Unlock()
		case "namespace":
			root, err := h.vfs.Root()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := root.Mkdir("retained-original-folder"); err != nil {
				t.Fatal(err)
			}
			actions, err := h.store.NamespaceActions(h.ctx)
			if err != nil || len(actions) != 1 || actions[0].ResultID == "" {
				t.Fatal("original namespace operation was not persisted", err)
			}
			f.namespaces[actions[0].ResultID] = actions[0].ID
			h.cloud.mu.Lock()
			h.cloud.folderRenameFault = "false_success"
			h.cloud.mu.Unlock()
			if err := h.engine.SyncNow(h.ctx); !errors.Is(err, model.ErrUnknownResult) {
				t.Fatal("expected unknown namespace step", err)
			}
		default:
			t.Fatal("unsupported discovery source", c.Source)
		}
	}
	return f
}

func (f *autonomyDiscoveryTrial) page(t *testing.T, after, through uint64, limit int) model.AIFailurePage {
	t.Helper()
	for range 20 {
		page, err := f.h.store.AIFailuresPage(f.h.ctx, model.AIFailurePageRequest{MountID: f.scope.MountID, After: after, Through: through, Limit: limit})
		if err != nil {
			t.Fatal(err)
		}
		if !page.Indexing {
			return page
		}
	}
	t.Fatal("authoritative Store failure index never finished")
	return model.AIFailurePage{}
}

func verifyAutonomyDiscoveryCase(t *testing.T, c autonomyDiscoveryFixture) {
	t.Helper()
	f := newAutonomyDiscoveryTrial(t, c)
	ctx := f.h.ctx
	writes := discoveryProviderWrites(f.h)
	first := f.page(t, 0, 0, c.PageSize)
	if c.Mode == "foreign_page" {
		first.IdentityHash = "foreign-account"
		if _, err := f.repo.AcceptFailurePage(ctx, f.scope, first, c.Active); !errors.Is(err, ai.ErrFailurePage) {
			t.Fatal("foreign source page entered account inventory", err)
		}
		tasks, err := f.repo.Tasks(ctx)
		if err != nil || len(tasks) != 0 || discoveryProviderWrites(f.h) != writes {
			t.Fatal("rejected source left work or produced a mutation", err)
		}
		return
	}
	page := first
	pages := 0
	for {
		pages++
		if pages > c.Count+1 {
			t.Fatal("failure pagination repeated or lost its cursor")
		}
		accepted, err := f.repo.AcceptFailurePage(ctx, f.scope, page, c.Active)
		if err != nil || accepted.Cursor.After != page.Next || accepted.Cursor.Complete != page.Done || accepted.Cursor.Scope != f.scope {
			t.Fatal("runner did not persist the exact producer cursor", accepted.Cursor, err)
		}
		if page.Done {
			break
		}
		page = f.page(t, page.Next, page.Through, c.PageSize)
	}
	if c.Mode == "paginate" && pages < 2 {
		t.Fatal("fixture did not exercise a cursor across multiple pages")
	}
	tasks, err := f.repo.Tasks(ctx)
	if err != nil || len(tasks) != c.Count {
		t.Fatal("failure inventory dropped sources", len(tasks), err)
	}
	for _, task := range tasks {
		verifyDiscoverySource(t, f, c.Source, task)
	}
	switch c.Mode {
	case "paginate", "installed_unknown":
		for _, task := range tasks {
			if task.State != c.Expected {
				t.Fatal("read-only discovery produced an unexpected task disposition", task.State)
			}
		}
	case "overflow":
		queued := map[string]bool{}
		for _, task := range tasks {
			if task.State == "queued" {
				queued[task.ID] = true
			} else if task.State != "waiting_slot" {
				t.Fatal("overflow source was lost or falsely active", task.State)
			}
		}
		if len(queued) != c.Active || len(tasks) <= c.Active {
			t.Fatal("queue and inventory did not remain independently bounded")
		}
		for id := range queued {
			if _, err := f.repo.Cancel(ctx, id); err != nil {
				t.Fatal(err)
			}
			break
		}
		if err := f.repo.PromoteFailureWaiting(ctx, c.Active, []ai.FailureScope{f.scope}); err != nil {
			t.Fatal(err)
		}
		current, err := f.repo.Tasks(ctx)
		newlyActive := 0
		for _, task := range current {
			if task.State == "queued" && !queued[task.ID] {
				newlyActive++
			}
		}
		if err != nil || len(current) != c.Count || newlyActive != 1 {
			t.Fatal("freed slot did not admit exactly one original waiting source", newlyActive, err)
		}
	case "replay", "removed":
		verifyDiscoveryDurability(t, f, c, first, tasks[0])
	case "wake":
		verifyDiscoveryWake(t, f, c, tasks[0])
	default:
		t.Fatal("unknown discovery mode", c.Mode)
	}
	if discoveryProviderWrites(f.h) != writes {
		t.Fatal("discovery, inventory replay or wake performed a provider mutation")
	}
}

func verifyDiscoverySource(t *testing.T, f *autonomyDiscoveryTrial, source string, task ai.Task) {
	t.Helper()
	if task.OriginalFailure == nil || task.OwnerKey == "" || task.EpisodeID == "" || task.CycleID == "" ||
		task.Target.MountID != f.scope.MountID || task.Target.ProfileID != f.scope.ProfileID || task.OriginalFailure.Domain != source {
		t.Fatal("task lost producer or account provenance", task.State, task.Target, task.OriginalFailure)
	}
	switch source {
	case "file":
		if task.Target.JobID != f.fileJobs[task.Target.EntryID] || task.OriginalFailure.Failure.Outcome != "dispatched_unconfirmed" {
			t.Fatal("file discovery lost its original unknown dispatch")
		}
	case "namespace":
		if task.Target.NamespaceID != f.namespaces[task.Target.EntryID] || task.OriginalFailure.Failure.Outcome != "dispatched_unconfirmed" {
			t.Fatal("namespace discovery lost the original ResultID or dispatched rename")
		}
	case "directory":
		for _, entry := range f.directories {
			if task.Target.EntryID == entry.ID {
				return
			}
		}
		t.Fatal("discovered task does not correspond to its original directory")
	}
}

func verifyDiscoveryDurability(t *testing.T, f *autonomyDiscoveryTrial, c autonomyDiscoveryFixture, first model.AIFailurePage, task ai.Task) {
	t.Helper()
	ctx := f.h.ctx
	limits := config.DefaultAISettings().Budgets
	limits.CycleCalls = 1
	now := time.Now().UTC()
	id, err := f.repo.ReserveCall(ctx, task.CycleID, "diagnose", limits, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.repo.FinishCall(ctx, id, ai.Usage{InputTokens: 7, OutputTokens: 3}, now); err != nil {
		t.Fatal(err)
	}
	if c.Mode == "removed" {
		if err := f.h.store.RecordDirectoryOnline(ctx, f.directories[0], nil); err != nil {
			t.Fatal(err)
		}
		first = f.page(t, first.Next, 0, c.PageSize)
		if len(first.Removed) != 1 || first.Removed[0].EvidenceHash == "" {
			t.Fatal("successful source probe did not publish exact removal evidence")
		}
	}
	if err := f.repo.Close(); err != nil {
		t.Fatal(err)
	}
	f.repo, err = ai.OpenRepository(f.root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.repo.AcceptFailurePage(ctx, f.scope, first, c.Active); err != nil {
		t.Fatal("producer acknowledgment was not replay-safe", err)
	}
	current, err := f.repo.Task(ctx, task.ID)
	rows, readErr := f.repo.FailureInventory(ctx, f.scope)
	if err != nil || readErr != nil || current.State != c.Expected || current.CycleID != task.CycleID || current.OwnerKey != task.OwnerKey ||
		current.EpisodeID != task.EpisodeID || len(rows) != 1 || rows[0].Current == (c.Mode == "removed") {
		t.Fatal("reopen lost original scope, episode or disposition", current.State, err, readErr)
	}
	if _, err := f.repo.ReserveCall(ctx, current.CycleID, "diagnose", limits, now); !errors.Is(err, ai.ErrBudget) {
		t.Fatal("replay or removal regained spent model allowance", err)
	}
}

func verifyDiscoveryWake(t *testing.T, f *autonomyDiscoveryTrial, c autonomyDiscoveryFixture, task ai.Task) {
	t.Helper()
	ctx := f.h.ctx
	settings := config.DefaultAISettings()
	settings.Endpoint, settings.Model = "https://old.example.invalid/responses", "controlled"
	now := time.Now().UTC()
	condition := ai.ResumeCondition{Event: c.Condition}
	capture := model.AICapture{Kind: model.KindFolder, Expected: model.AIExpected{Target: task.Target, IdentityDigest: f.scope.IdentityHash},
		Failure: task.OriginalFailure.Failure}
	event := ai.WakeEvent{Kind: c.Condition, Scope: f.scope, OwnerKey: task.OwnerKey, TaskID: task.ID,
		Mode: "auto", MountRunning: true, ModelConfigured: true, Budgets: settings.Budgets}
	switch c.Condition {
	case "capture_changed":
		condition.Epoch = ai.CaptureEpoch(capture)
		changed := capture
		changed.Failure.APICode = "different-verified-cause"
		event.Epoch = ai.CaptureEpoch(changed)
	case "credentials_changed":
		condition.Event = "capture_changed"
		condition.CredentialEpoch, event.CredentialEpoch = "original-credential", "verified-new-credential"
	case "model_configuration_changed":
		condition.Epoch = ai.ModelConfigurationEpoch(settings)
		settings.Endpoint = "https://new.example.invalid/responses"
		event.Epoch = ai.ModelConfigurationEpoch(settings)
	case "cooldown_elapsed":
		condition.NotBefore = now.Add(-time.Minute)
	default:
		t.Fatal("unknown wait condition", c.Condition)
	}
	switch c.Change {
	case "":
	case "untouched":
		event.Epoch = condition.Epoch
	case "foreign_scope":
		event.Scope.IdentityHash = "foreign-account"
	case "stopped":
		event.MountRunning = false
	case "disabled":
		event.Mode = "off"
	case "canceled":
		task.CancellationRequested = true
	case "same_credential":
		event.CredentialEpoch = condition.CredentialEpoch
	case "not_configured":
		event.ModelConfigured = false
	case "future":
		condition.NotBefore = now.Add(time.Hour)
	case "stale_revision":
	default:
		t.Fatal("unknown wake variant", c.Change)
	}
	task.State, task.Capture = "waiting_condition", &capture
	task.Wait = &ai.WaitState{Reason: c.Reason, Condition: condition, TaskID: task.ID, CycleID: task.CycleID,
		OwnerKey: task.OwnerKey, EpisodeID: task.EpisodeID, Target: task.Target, Expected: capture.Expected,
		ResumeState: "diagnosing", Since: now}
	task, err := f.repo.SaveTask(ctx, task)
	if err != nil {
		t.Fatal(err)
	}
	event.TaskRevision = task.Revision
	if c.Change == "stale_revision" {
		event.TaskRevision--
	}
	woken, err := f.repo.WakeEligible(ctx, event, now)
	current, readErr := f.repo.Task(ctx, task.ID)
	if err != nil || readErr != nil || current.ID != task.ID || current.OwnerKey != task.OwnerKey ||
		current.CycleID != task.CycleID || current.EpisodeID != task.EpisodeID || current.State != c.Expected {
		t.Fatal("wake discarded original task or applied wrong disposition", current.State, err, readErr)
	}
	if c.Expected == "queued" {
		if len(woken) != 1 || woken[0] != task.ID || current.Wait != nil || current.Capture != nil ||
			len(current.WaitHistory) != 1 || current.WaitHistory[0].TaskID != task.ID {
			t.Fatal("corrected condition did not resume the same task for recapture")
		}
	} else if len(woken) != 0 || current.Wait == nil || current.Revision != task.Revision || current.Wait.Condition != condition {
		t.Fatal("unproven condition modified or reactivated the original task")
	}
}

func discoveryProviderWrites(h *harness) int {
	h.cloud.mu.Lock()
	defer h.cloud.mu.Unlock()
	return h.cloud.creates + h.cloud.deletes + h.cloud.applies + h.cloud.uploads + h.cloud.folderRenames
}
