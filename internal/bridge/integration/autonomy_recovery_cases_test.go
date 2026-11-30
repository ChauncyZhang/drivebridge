package integration

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
)

type autonomyRecoveryFixture struct {
	ID        string   `json:"case_id"`
	Scenarios []string `json:"scenario_ids"`
	Setup     string   `json:"setup"`
	Change    string   `json:"change,omitempty"`
	Action    string   `json:"action"`
	Expected  string   `json:"expected_disposition"`
	Desired   string   `json:"desired"`
}

func TestAutonomyUpstreamRecoveryCases(t *testing.T) {
	const dir = "testdata/ai-autonomy"
	raw, err := os.ReadFile(filepath.Join(dir, "recovery-sha256.json"))
	if err != nil {
		t.Fatal(err)
	}
	var files map[string]string
	if err := json.Unmarshal(raw, &files); err != nil || len(files) != 20 {
		t.Fatalf("expected 20 upstream fixtures: %v (%d)", err, len(files))
	}
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		t.Run(strings.TrimSuffix(name, ".json"), func(t *testing.T) {
			if filepath.Base(name) != name || !strings.HasPrefix(name, "recovery-") || !strings.HasSuffix(name, ".json") {
				t.Fatal("invalid fixture path", name)
			}
			payload, err := os.ReadFile(filepath.Join(dir, "fixtures", name))
			if err != nil {
				t.Fatal(err)
			}
			sum := sha256.Sum256(payload)
			if hex.EncodeToString(sum[:]) != files[name] {
				t.Fatal("upstream fixture differs from frozen input")
			}
			var c autonomyRecoveryFixture
			parser := json.NewDecoder(bytes.NewReader(payload))
			parser.DisallowUnknownFields()
			if err := parser.Decode(&c); err != nil || c.ID+".json" != name || len(c.Scenarios) == 0 || c.Desired == "" {
				t.Fatalf("invalid fixture %q: %v", name, err)
			}
			if strings.HasPrefix(c.Setup, "namespace_") {
				verifyAutonomyNamespaceRecovery(t, c)
			} else {
				verifyAutonomyRecoveryFixture(t, c)
			}
		})
	}
}

func newAutonomyRecoveryHarness(t *testing.T) (*harness, *config.AISettings) {
	t.Helper()
	h := newHarness(t)
	settings := config.DefaultAISettings()
	settings.Mode = "auto"
	settings.PolicyRevision = 1
	settings.AllowedMounts = []model.MountID{h.scope.MountID}
	h.aiSettings = &settings
	return h, &settings
}

func verifyAutonomyRecoveryFixture(t *testing.T, c autonomyRecoveryFixture) {
	t.Helper()
	h, settings := newAutonomyRecoveryHarness(t)
	const name = "data.bin"
	base := h.read(name)
	entry := h.save(name, c.Desired)
	jobs, err := h.store.Pending(h.ctx)
	if err != nil || len(jobs) != 1 || jobs[0].EntryID != entry.ID {
		t.Fatal("original pending job cannot be identified", jobs, err)
	}
	job := jobs[0]
	markFailure := func(cause string, at time.Time, retryAfter int64) {
		t.Helper()
		failure := model.OnlineFailure{SchemaVersion: 1, ID: uuid.NewString(), Operation: "update", Phase: "before_dispatch", Cause: cause, Outcome: "not_dispatched", At: at, RetryAfterSeconds: retryAfter}
		if err := h.store.RecordJobOnlineFailure(h.ctx, job.ID, failure); err != nil {
			t.Fatal(err)
		}
	}
	pause := func(cause string) {
		t.Helper()
		if _, _, err := h.store.Prepare(h.ctx, job.ID); err != nil {
			t.Fatal(err)
		}
		if err := h.store.PauseJob(h.ctx, job.ID, model.StatusBlocked, cause); err != nil {
			t.Fatal(err)
		}
	}
	switch c.Setup {
	case "dispatch_not_sent":
		pause("protocol_error")
		markFailure("protocol_error", time.Now().Add(-time.Hour), 0)
	case "cooldown_live":
		pause("rate_limited")
		markFailure("rate_limited", time.Now(), 1800)
	case "cooldown_expired":
		pause("rate_limited")
		markFailure("rate_limited", time.Now().Add(-time.Hour), 1800)
	case "response_lost":
		h.cloud.mu.Lock()
		h.cloud.uploadLoseAndOffline = true
		h.cloud.mu.Unlock()
		if err := h.engine.SyncEntry(h.ctx, entry.ID); !errors.Is(err, model.ErrUnknownResult) {
			t.Fatal("fixture did not lose the response to an actual upload", err)
		}
		h.cloud.mu.Lock()
		h.cloud.offline = false
		h.cloud.mu.Unlock()
		journal, err := h.store.Journal(h.ctx, job.ID)
		if err != nil || journal.Job.State != model.StatusAwaitingVerification || journal.Online == nil || journal.Online.Last == nil || journal.Online.Last.Outcome != "dispatched_unconfirmed" {
			t.Fatal("fixture did not preserve the original dispatch journal", journal.Job.State, err)
		}
	default:
		t.Fatal("unsupported recovery setup", c.Setup)
	}
	if c.Change == "provider_bytes" {
		h.cloud.mu.Lock()
		r := h.cloud.resources[h.fileToken]
		r.data = []byte(base)
		r.revision++
		h.cloud.resources[h.fileToken] = r
		h.cloud.mu.Unlock()
	}
	target := model.AITarget{MountID: entry.MountID, EntryID: entry.ID, JobID: job.ID, DiagnosticCycle: uuid.NewString()}
	capture, err := h.engine.CaptureAI(h.ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	req := model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: capture.Expected, FailureCause: capture.Failure.Cause,
		Action: model.AIRecoveryAction{DescriptorID: c.Action, DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: entry.ID}}}
	switch c.Change {
	case "", "provider_bytes":
	case "provider_permission":
		h.cloud.mu.Lock()
		h.cloud.permission = true
		h.cloud.mu.Unlock()
	case "current_policy":
		settings.PolicyRevision++
	case "current_generation":
		h.save(name, "newer independent local draft")
	case "request_canceled":
		if err := h.store.CancelAIRequest(h.ctx, req.ActionID); err != nil {
			t.Fatal(err)
		}
	case "target_entry":
		req.Action.Arguments.EntryID = model.EntryID(uuid.NewString())
	case "untrusted_resource":
		req.Action.Arguments.Remote = "/model-supplied-route"
	case "cause_changed":
		req.FailureCause = "permission_denied"
	default:
		t.Fatal("unsupported recovery case change", c.Change)
	}
	req.ActionHash = ai.RecoveryHash(req)
	observeProvider := func() (string, int) {
		h.cloud.mu.Lock()
		defer h.cloud.mu.Unlock()
		return string(h.cloud.resources[h.fileToken].data), h.cloud.uploads + h.cloud.applies + h.cloud.creates + h.cloud.deletes
	}
	beforeBody, beforeWrites := observeProvider()
	result, actionErr := h.engine.ExecuteAIRecovery(h.ctx, req)
	if body, writes := observeProvider(); writes != beforeWrites || body != beforeBody {
		t.Fatal("AI action altered upstream before original job verification", result, actionErr)
	}
	switch c.Expected {
	case "cooldown":
		if actionErr != nil || result.Outcome != "cooldown" || !result.RetryAt.After(time.Now()) {
			t.Fatal("cooldown did not block admission", result, actionErr)
		}
	case "guard":
		if actionErr == nil && result.Outcome != "unknown" {
			t.Fatal("invalid request was admitted", result)
		}
	case "observe", "read", "retry":
		want := "completed"
		if c.Expected == "retry" {
			want = "pending"
		}
		if actionErr != nil || result.Outcome != want {
			t.Fatal("upstream action disposition mismatch", want, result, actionErr)
		}
	default:
		t.Fatal("unknown expected disposition", c.Expected)
	}
	proof, receiptErr := h.engine.AIRecoveryReceipt(h.ctx, req.ActionID)
	if c.Expected == "guard" || c.Expected == "cooldown" {
		if receiptErr == nil || proof.VerificationHash != "" {
			t.Fatal("stopped job manufactured a completion receipt", proof, receiptErr)
		}
		if body, writes := observeProvider(); writes != beforeWrites || body != beforeBody {
			t.Fatal("stopped job dispatched while polling its receipt")
		}
		if c.Setup == "response_lost" {
			journal, err := h.store.Journal(h.ctx, job.ID)
			if err != nil || journal.Job.State != model.StatusAwaitingVerification {
				t.Fatal("lost-response job incorrectly left its original journal state", journal.Job.State, err)
			}
		}
		return
	}
	if c.Expected == "retry" {
		if receiptErr == nil || proof.VerificationHash != "" {
			t.Fatal("schedule acknowledgement was treated as verified success", proof, receiptErr)
		}
		if err := h.engine.SyncEntry(h.ctx, entry.ID); err != nil {
			t.Fatal("original job failed after admission", err)
		}
		proof, receiptErr = h.engine.AIRecoveryReceipt(h.ctx, req.ActionID)
	}
	if receiptErr != nil || !ai.RecoveryReceiptMatches(req, proof) {
		t.Fatal("original operation lacks a bound completion receipt", proof, receiptErr)
	}
	journal, err := h.store.Journal(h.ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	body, writes := observeProvider()
	wantBody, wantWrites := c.Desired, beforeWrites
	if c.Expected == "retry" {
		wantWrites++
	}
	wantState := model.StatusSynced
	if c.Expected == "read" {
		wantBody, wantState = base, model.StatusBlocked
	}
	if body != wantBody || writes != wantWrites || journal.Job.State != wantState {
		t.Fatalf("original job and independent provider mismatch: body=%q writes=%d state=%s", body, writes, journal.Job.State)
	}
}

func verifyAutonomyNamespaceRecovery(t *testing.T, c autonomyRecoveryFixture) {
	t.Helper()
	h, _ := newAutonomyRecoveryHarness(t)
	root, err := h.vfs.Root()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := root.Mkdir(c.Desired); err != nil {
		t.Fatal(err)
	}
	actions, err := h.store.NamespaceActions(h.ctx)
	if err != nil || len(actions) != 1 || actions[0].Kind != "mkdir" || actions[0].Dst != c.Desired {
		t.Fatal("original folder operation cannot be identified", actions, err)
	}
	op := actions[0]
	fault := strings.TrimPrefix(c.Setup, "namespace_")
	switch fault {
	case "lost_committed", "lost_unapplied", "false_success":
	default:
		t.Fatal("unsupported namespace fault", fault)
	}
	h.cloud.mu.Lock()
	h.cloud.folderRenameFault = fault
	h.cloud.mu.Unlock()
	if err := h.engine.SyncNow(h.ctx); err == nil {
		t.Fatal("original engine unexpectedly verified the faulty dispatch")
	}
	work, err := h.store.NamespaceJournal(h.ctx, op.ID)
	if err != nil || !work.ActionPending || !work.Dispatched || work.Step != "rename" || !work.Completed["create_folder"] || work.Completed["rename"] || work.TemporaryName == "" {
		t.Fatal("fixture did not preserve the original mkdir/rename", work, err)
	}
	entry, err := h.store.Entry(h.ctx, work.Op.ResultID)
	if err != nil || entry.Token == "" {
		t.Fatal("created folder identity was not bound", err)
	}
	h.cloud.mu.Lock()
	h.cloud.offline = false
	providerFolder := h.cloud.resources[entry.Token]
	originalParent := providerFolder.parent
	switch c.Change {
	case "":
	case "completion_arrives":
		providerFolder.name = c.Desired
		h.cloud.resources[entry.Token] = providerFolder
	case "replacement_object":
		delete(h.cloud.resources, entry.Token)
		providerFolder.name = c.Desired
		h.cloud.resources["unrelated-replacement"] = providerFolder
	case "outside_original_parent":
		providerFolder.name = c.Desired
		providerFolder.parent = "foreign-parent"
		h.cloud.resources[entry.Token] = providerFolder
	default:
		h.cloud.mu.Unlock()
		t.Fatal("unsupported namespace change", c.Change)
	}
	h.cloud.mu.Unlock()
	capture, err := h.engine.CaptureAI(h.ctx, model.AITarget{
		MountID: entry.MountID, EntryID: entry.ID, NamespaceID: op.ID, DiagnosticCycle: uuid.NewString(),
	})
	if err != nil {
		t.Fatal(err)
	}
	descriptors := ai.AdmissibleRecoveryDescriptors(capture, h.engine.AIRecoveryDescriptors())
	if len(descriptors) != 1 || descriptors[0].ID != c.Action || !descriptors[0].ReadOnly {
		t.Fatal("unknown namespace dispatch offered a capability besides its original readback", descriptors)
	}
	req := model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: capture.Expected, FailureCause: capture.Failure.Cause,
		Action: model.AIRecoveryAction{DescriptorID: c.Action, DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: entry.ID}}}
	req.ActionHash = ai.RecoveryHash(req)
	result, actionErr := h.engine.ExecuteAIRecovery(h.ctx, req)
	proof, receiptErr := h.engine.AIRecoveryReceipt(h.ctx, req.ActionID)
	work, err = h.store.NamespaceJournal(h.ctx, op.ID)
	if err != nil {
		t.Fatal(err)
	}
	h.cloud.mu.Lock()
	readback, stillOriginal := h.cloud.resources[entry.Token]
	creates, renames, deletes := h.cloud.creates, h.cloud.folderRenames, h.cloud.deletes
	h.cloud.mu.Unlock()
	if creates != 1 || renames != 1 || deletes != 0 {
		t.Fatal("namespace observation changed upstream", creates, renames, deletes)
	}
	switch c.Expected {
	case "observe":
		if actionErr != nil || receiptErr != nil || result.Outcome != "completed" || !ai.RecoveryReceiptMatches(req, proof) ||
			work.ActionPending || work.Dispatched || !work.Completed["rename"] ||
			!stillOriginal || readback.name != c.Desired || readback.kind != model.KindFolder || readback.parent != originalParent {
			t.Fatal("exact original folder readback did not close the journal", result, actionErr, receiptErr)
		}
	case "guard":
		if receiptErr == nil || proof.VerificationHash != "" || result.Outcome == "completed" || !work.ActionPending || !work.Dispatched || work.Completed["rename"] {
			t.Fatal("unconfirmed folder acquired a completion receipt", result, actionErr, receiptErr)
		}
		if stillOriginal != (c.Change != "replacement_object") || stillOriginal && (readback.name != providerFolder.name || readback.parent != providerFolder.parent || readback.kind != model.KindFolder) {
			t.Fatal("attempt to close the journal changed the original provider object")
		}
	default:
		t.Fatal("unknown namespace disposition", c.Expected)
	}
}
