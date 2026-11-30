package manager

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
)

type aiEnqueueRequest struct {
	Target    model.AITarget `json:"target"`
	Failure   string         `json:"failure"`
	InputHash string         `json:"input_hash"`
}

func (m *Manager) aiDispatch(r *http.Request, repo *ai.Repository, secrets *platform.AISecrets, runner *ai.Runner) (any, error) {
	ctx := r.Context()
	switch r.URL.Path {
	case "/bootstrap/inventory":
		var in ai.RepositoryInventoryRequest
		if decodeInput(r, &in) != nil || in.Bootstrap.ConfigID != hashConfig(m.options.ConfigFile) {
			return nil, ErrConfig
		}
		return repo.RepositoryInventory(ctx, in)
	case "/bootstrap":
		var in ai.RepositoryBootstrapRequest
		if decodeInput(r, &in) != nil || in.ConfigID != hashConfig(m.options.ConfigFile) {
			return nil, ErrConfig
		}
		return repo.RepositoryBootstrap(ctx, in)
	case "/probe":
		if decodeInput(r, &struct{}{}) != nil {
			return nil, ErrConfig
		}
		var task ai.Task
		err := m.withAIQueueSettings(ctx, repo, func(ctx context.Context, s config.AISettings) error {
			if s.Mode == "off" {
				return ErrUnavailable
			}
			var err error
			if repo.SupportsConnectionProbes() {
				task, err = repo.EnqueueConnectionProbe(ctx, hashConfig(m.ConfigFile()), s)
			} else {
				if len(s.AllowedMounts) == 0 {
					return ErrUnavailable
				}
				target := model.AITarget{MountID: s.AllowedMounts[0], DiagnosticCycle: fmt.Sprintf("probe:%d", s.Revision)}
				task, err = repo.EnqueueWithLimit(ctx, target, "probe", fmt.Sprint(s.Revision), s.Budgets.QueueSize)
			}
			return err
		})
		return task, err
	case "/secret-delete":
		var in struct {
			Ref string `json:"ref"`
		}
		if decodeInput(r, &in) != nil || !strings.HasPrefix(in.Ref, "session:") {
			return nil, ErrConfig
		}
		secrets.DeleteSession(in.Ref)
		return nil, nil
	case "/status":
		if r.Method != "GET" {
			return nil, ErrConfig
		}
		health, err := repo.FailureHealth(ctx)
		if err != nil {
			return nil, err
		}
		return map[string]any{"ready": true, "health": health}, nil
	case "/undo":
		var in struct {
			TaskID    string `json:"task_id"`
			RequestID string `json:"request_id"`
		}
		if decodeInput(r, &in) != nil || !validID(in.RequestID) {
			return nil, ErrConfig
		}
		task, err := repo.Task(ctx, in.TaskID)
		if err != nil {
			return nil, err
		}
		if task.Completed == nil || task.Receipt == nil {
			return nil, ErrUnavailable
		}
		capture, err := m.CaptureAI(ctx, model.AITarget{MountID: task.Target.MountID, EntryID: task.Target.EntryID})
		if err != nil {
			return nil, err
		}
		return m.UndoAI(ctx, model.AIUndoRequest{RequestID: in.RequestID, OriginalRequestID: task.Receipt.RequestID, Expected: capture.Expected})
	case "/rules":
		if r.Method != "GET" {
			return nil, ErrConfig
		}
		return repo.Rules(ctx)
	case "/quarantine":
		var in struct {
			ID string `json:"id"`
		}
		if decodeInput(r, &in) != nil || len(in.ID) != 64 {
			return nil, ErrConfig
		}
		return nil, m.quarantineAI(ctx, repo, in.ID)
	case "/tasks":
		if r.Method != "GET" {
			return nil, ErrConfig
		}
		tasks, err := repo.RecentTasks(ctx, 100)
		if len(tasks) > 100 {
			tasks = tasks[len(tasks)-100:]
		}
		for i := range tasks {
			tasks[i] = publicAITask(tasks[i])
		}
		return tasks, err
	case "/enqueue":
		var in aiEnqueueRequest
		if decodeInput(r, &in) != nil {
			return nil, ErrConfig
		}
		if in.Failure == "probe" || in.Target.Type == "connection_probe" {
			return nil, ErrConfig
		}
		var task ai.Task
		err := m.withAIQueueSettings(ctx, repo, func(ctx context.Context, s config.AISettings) error {
			if s.Mode == "off" || !aiMountAllowed(s, in.Target.MountID) {
				return ErrUnavailable
			}
			var err error
			task, err = repo.EnqueueWithLimit(ctx, in.Target, in.Failure, fmt.Sprintf("%s:%d", in.InputHash, s.PolicyRevision), s.Budgets.QueueSize)
			return err
		})
		return task, err
	case "/task":
		var in struct {
			ID string `json:"id"`
		}
		if decodeInput(r, &in) != nil {
			return nil, ErrConfig
		}
		t, err := repo.Task(ctx, in.ID)
		return publicAITask(t), err
	case "/cancel":
		var in struct {
			ID string `json:"id"`
		}
		if decodeInput(r, &in) != nil {
			return nil, ErrConfig
		}
		t, err := repo.Task(ctx, in.ID)
		if err != nil {
			return nil, err
		}
		if t.Apply != nil {
			if err = m.cancelAIRequest(ctx, t.Target.MountID, t.Apply.RequestID); err != nil {
				return nil, err
			}
		}
		if t.Recovery != nil {
			if err = m.cancelAIRequest(ctx, t.Target.MountID, t.Recovery.ActionID); err != nil {
				return nil, err
			}
		}
		runner.Cancel(t.ID)
		return repo.Cancel(ctx, t.ID)
	case "/secret":
		var in struct {
			Ref     string `json:"ref"`
			Value   []byte `json:"value"`
			Session bool   `json:"session"`
		}
		if decodeInput(r, &in) != nil {
			return nil, ErrConfig
		}
		defer clear(in.Value)
		if in.Session {
			ref, err := secrets.SaveSession(ctx, hashConfig(m.options.ConfigFile), in.Value)
			return map[string]string{"ref": ref}, err
		}
		return map[string]string{"ref": in.Ref}, platform.SaveLocalAISecret(ctx, m.aiLocalKeyDir(), in.Ref, in.Value)
	}
	return nil, ErrConfig
}

// aiProcessor composes only authenticated worker ports and the Responses client.
func (m *Manager) aiProcessor(repo *ai.Repository, secrets *platform.AISecrets) ai.Processor {
	return func(ctx context.Context, t ai.Task) (ai.Task, error) {
		probe, err := repo.IsConnectionProbe(ctx, t)
		if err != nil {
			return t, err
		}
		settings, err := config.LoadAISettings(config.AISettingsPath(m.options.ConfigFile))
		if err != nil {
			return t, err
		}
		passive := ai.PassiveReceipt(t)
		if (settings.Mode == "off" || !probe && !aiMountAllowed(settings, t.Target.MountID)) && !passive {
			t.State = "canceled"
			return t, nil
		}
		var client *ai.Client
		credentialEpoch := ai.CredentialEpochUnobserved
		if !passive {
			if !probe && t.Target.MountID != "" {
				spec, er := m.spec(ctx, t.Target.MountID)
				if er != nil {
					return t, er
				}
				credentialEpoch, er = m.aiCredentialEpoch(ctx, spec.Profile)
				if er != nil {
					return t, er
				}
			}
			corePolicy, readErr := os.ReadFile(m.options.ConfigFile)
			if readErr != nil {
				return t, readErr
			}
			client, err = ai.NewClient(ai.ClientOptions{Endpoint: settings.Endpoint, Model: settings.Model, SecretRef: settings.SecretRef, Secrets: secrets, CheckPolicy: func(ctx context.Context) error {
				coreCurrent, readErr := os.ReadFile(m.options.ConfigFile)
				if readErr != nil || !bytes.Equal(coreCurrent, corePolicy) {
					return config.ErrAISettingsChanged
				}
				current, er := config.LoadAISettings(config.AISettingsPath(m.options.ConfigFile))
				if er != nil {
					return er
				}
				if current.Revision != settings.Revision || current.PolicyRevision != settings.PolicyRevision || current.Mode == "off" || !probe && !aiMountAllowed(current, t.Target.MountID) {
					return config.ErrAISettingsChanged
				}
				if probe {
					fresh, err := repo.Task(ctx, t.ID)
					if err != nil {
						return err
					}
					if fresh.Revision != t.Revision || fresh.CancellationRequested {
						return config.ErrAISettingsChanged
					}
				}
				return nil
			}})
			if err != nil {
				return t, err
			}
		}
		pipeline := ai.Pipeline{CredentialEpoch: credentialEpoch, Repository: repo, Worker: m, Model: client, Settings: func(context.Context) (config.AISettings, error) {
			current, err := config.LoadAISettings(config.AISettingsPath(m.options.ConfigFile))
			if !passive && err == nil && (current.Revision != settings.Revision || current.Endpoint != settings.Endpoint || current.Model != settings.Model || current.SecretRef != settings.SecretRef) {
				err = config.ErrAISettingsChanged
			}
			return current, err
		}, Ready: func(ctx context.Context, s config.AISettings, cycle string) error {
			if probe {
				_, err := repo.EnsureConnectionProbe(ctx, client, s, t)
				return err
			}
			_, err := repo.EnsureProbe(ctx, client, s, cycle)
			return err
		}}
		next, err := pipeline.Process(ctx, t)
		if err == nil {
			m.notifyAITask(ctx, repo, next)
		}
		return next, err
	}
}

func (m *Manager) ValidateAI(ctx context.Context, in model.AIPlanRequest) (out model.AIValidation, err error) {
	err = m.call(ctx, in.Expected.Target.MountID, "/ai/validate", in, &out)
	return
}
func (m *Manager) ApplyAI(ctx context.Context, in model.AIApplyRequest) (out model.AIApplyReceipt, err error) {
	err = m.call(ctx, in.Expected.Target.MountID, "/ai/apply", in, &out)
	return
}
func (m *Manager) CompletedAI(ctx context.Context, mount model.MountID, id string) (out model.AICompletedRepair, err error) {
	err = m.call(ctx, mount, "/ai/completed", struct {
		ID string `json:"id"`
	}{id}, &out)
	return
}

func (m *Manager) ReceiptAI(ctx context.Context, mount model.MountID, id string) (out model.AIApplyReceipt, err error) {
	spec, err := m.spec(ctx, mount)
	if err != nil {
		return out, err
	}
	if err = m.validateOwnership(ctx, spec); err != nil {
		return out, err
	}
	err = m.call(ctx, mount, "/ai/receipt", struct {
		ID string `json:"id"`
	}{id}, &out)
	return
}

// pollAIFailures uses durable source pagination, independently of UI status.
func (m *Manager) pollAIFailures(ctx context.Context, repo *ai.Repository, runners ...*ai.Runner) error {
	settings, err := config.LoadAISettings(config.AISettingsPath(m.options.ConfigFile))
	if err != nil {
		return err
	}
	if repo.SupportsConnectionProbes() {
		if err := m.withAIQueueSettings(ctx, repo, func(ctx context.Context, s config.AISettings) error {
			_, err := repo.WakeConnectionProbe(ctx, hashConfig(m.ConfigFile()), s, time.Now().UTC())
			return err
		}); err != nil {
			return err
		}
	}
	historyObservations := map[model.ProfileID]*aiHistoryObservation{}
	// Revocation prevents new work, but an already admitted operation still
	// needs its original readback. Never start an unmounted worker here.
	core, err := m.LoadConfig(ctx)
	if err != nil {
		return err
	}
	mounts := append([]model.MountID(nil), settings.AllowedMounts...)
	seen := map[model.MountID]bool{}
	for _, id := range mounts {
		seen[id] = true
	}
	for _, mount := range core.Mounts {
		if !seen[mount.ID] {
			mounts = append(mounts, mount.ID)
			seen[mount.ID] = true
		}
	}
	for _, id := range mounts {
		spec, err := m.spec(ctx, id)
		if err != nil {
			continue
		}
		scope := ai.FailureScope{ConfigID: hashConfig(m.options.ConfigFile), MountID: id, ProfileID: spec.Profile.ID, IdentityHash: spec.Profile.IdentityHash}
		// Confirmed rule receipts remain observable with model work switched off.
		var resolutions []model.AIRuleResolution
		if err := m.call(ctx, id, "/ai/rule-resolutions", nil, &resolutions); err == nil {
			scoped := resolutions[:0]
			for _, p := range resolutions {
				if p.Candidate.MountID == id {
					scoped = append(scoped, p)
				}
			}
			if ids, err := repo.ResolveByConfirmedRules(ctx, scoped, scope); err == nil {
				cancelAIPlanning(runners, ids)
			}
		}
		if settings.Mode == "off" || !aiMountAllowed(settings, id) {
			if err := m.wakeAIObservedTasks(ctx, repo, scope, time.Now().UTC()); err != nil {
				return err
			}
			if err := m.reconcileAIFailureProofs(ctx, repo, scope, time.Now().UTC(), runners); err != nil {
				return err
			}
			if err := repo.NoteFailureScan(ctx, scope, "disabled", ""); err != nil {
				return err
			}
			continue
		}
		if err := m.discoverAIMountFailures(ctx, repo, scope, runners); err != nil {
			return err
		}
		if err := m.collectAIHistoryObservation(ctx, repo, scope, historyObservations); err != nil {
			return err
		}
	}
	if settings.Mode != "off" {
		if err := m.discoverAIHistoryFailures(ctx, repo, historyObservations, runners); err != nil {
			return err
		}
		return m.withAIQueueSettings(ctx, repo, func(ctx context.Context, s config.AISettings) error {
			if s.Mode == "off" {
				return nil
			}
			return repo.PromoteFailureWaiting(ctx, s.Budgets.QueueSize, s.AllowedMounts)
		})
	}
	return nil
}

func cancelAIPlanning(runners []*ai.Runner, ids []string) {
	for _, id := range ids {
		for _, runner := range runners {
			if runner != nil {
				runner.Cancel(id)
			}
		}
	}
}

func (m *Manager) CaptureAI(ctx context.Context, target model.AITarget) (out model.AICapture, err error) {
	err = m.call(ctx, target.MountID, "/ai/capture", target, &out)
	return
}

func (m *Manager) AIRecoveryActions(ctx context.Context, mount model.MountID) (out []ai.ActionDescriptor, err error) {
	err = m.call(ctx, mount, "/ai/descriptors", nil, &out)
	return
}
func (m *Manager) RecoverAI(ctx context.Context, in model.AIRecoveryRequest) (out model.AIActionResult, err error) {
	err = m.call(ctx, in.Expected.Target.MountID, "/ai/recover", in, &out)
	return
}
func (m *Manager) CompletedRecoveryAI(ctx context.Context, mount model.MountID, id string) (out model.AICompletedRecovery, err error) {
	err = m.call(ctx, mount, "/ai/recovery-receipt", struct {
		ID string `json:"id"`
	}{id}, &out)
	return
}

func (m *Manager) LearnAIResult(ctx context.Context, mount model.MountID, in model.AILearningEvidence) (out []model.AIRuleRecord, err error) {
	err = m.call(ctx, mount, "/ai/learn", in, &out)
	return
}
func (m *Manager) AIRules(ctx context.Context, mount model.MountID) (out []model.AIRuleRecord, err error) {
	err = m.call(ctx, mount, "/ai/rules", nil, &out)
	return
}
func (m *Manager) QuarantineAIRule(ctx context.Context, mount model.MountID, id string) error {
	return m.call(ctx, mount, "/ai/quarantine", struct {
		ID     string `json:"id"`
		Reason string `json:"reason"`
	}{id, "user_disabled"}, nil)
}

func (m *Manager) UndoAI(ctx context.Context, in model.AIUndoRequest) (out model.AIApplyReceipt, err error) {
	err = m.call(ctx, in.Expected.Target.MountID, "/ai/undo", in, &out)
	return
}

func publicAITask(t ai.Task) ai.Task {
	t.Capture = nil
	t.Apply = nil
	t.Recovery = nil
	if t.Response != nil {
		response := *t.Response
		response.Patches = nil
		t.Response = &response
	}
	return t
}

func (m *Manager) AIRecoveryProgress(ctx context.Context, in model.AIExpected) (out model.AIRecoveryProgress, err error) {
	err = m.call(ctx, in.Target.MountID, "/ai/recovery-progress", in, &out)
	return
}

func (m *Manager) RecheckAIReadRecovery(ctx context.Context, in model.AIRecoveryRequest) (out model.AIReadRecoveryObservation, err error) {
	err = m.call(ctx, in.Expected.Target.MountID, "/ai/read-recovery-recheck", in, &out)
	return
}
