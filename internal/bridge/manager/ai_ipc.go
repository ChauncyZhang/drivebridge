package manager

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/buildinfo"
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
	case "/evaluation-build":
		if r.Method != http.MethodGet {
			return nil, ErrConfig
		}
		return buildinfo.CleanSourceRevision(), nil
	case "/evaluation-original", "/evaluation-model-evidence":
		var in evaluationOriginalIPCRequest
		if r.Method != http.MethodPost || decodeInput(r, &in) != nil || in.Scope.ConfigID != hashConfig(m.ConfigFile()) {
			return nil, ErrConfig
		}
		account, err := m.spec(ctx, in.Scope.MountID)
		if err != nil {
			return nil, err
		}
		if !account.Remote.AccountRoot || in.Scope.ProfileID != account.Profile.ID || in.Scope.IdentityHash != account.Profile.IdentityHash {
			return nil, model.ErrIdentityChanged
		}
		if r.URL.Path == "/evaluation-model-evidence" {
			if in.SourceCommit == "" || in.SourceCommit != buildinfo.CleanSourceRevision() {
				return nil, ErrInstanceChanged
			}
			return repo.OriginalEvaluationModelEvidence(ctx, in.Scope, in.Failure)
		}
		task, err := repo.OriginalEvaluationTask(ctx, in.Scope, in.Failure)
		if err != nil || task == nil {
			return nil, err
		}
		return publicAITask(*task), nil
	case "/bootstrap/inventory":
		var in ai.RepositoryInventoryRequest
		if decodeInput(r, &in) != nil || in.Bootstrap.ConfigID != hashConfig(m.options.ConfigFile) {
			return nil, ErrConfig
		}
		return repo.RepositoryInventory(ctx, in)
	case "/bootstrap/history-references":
		var in ai.RepositoryHistoryRequest
		if r.Method != http.MethodPost || decodeInput(r, &in) != nil || in.Bootstrap.ConfigID != hashConfig(m.ConfigFile()) {
			return nil, ErrConfig
		}
		return repo.HistorySnapshotReferences(ctx, in)
	case "/bootstrap/history-revision":
		var in ai.RepositoryRevisionRequest
		if r.Method != http.MethodPost || decodeInput(r, &in) != nil || in.Bootstrap.ConfigID != hashConfig(m.ConfigFile()) {
			return nil, ErrConfig
		}
		return nil, repo.CheckRepositoryRevision(ctx, in)
	case "/bootstrap/task":
		var in ai.RepositoryTaskRequest
		if decodeInput(r, &in) != nil || in.Bootstrap.ConfigID != hashConfig(m.ConfigFile()) {
			return nil, ErrConfig
		}
		task, err := repo.RepositorySnapshotTask(ctx, in)
		if err != nil || task == nil {
			return nil, err
		}
		return publicAITask(*task), nil
	case "/bootstrap/cancel-before-dispatch", "/bootstrap/cancel-retained":
		var in ai.RepositoryTaskRequest
		if r.Method != http.MethodPost || decodeInput(r, &in) != nil || in.ConfigProbe || in.Bootstrap.ConfigID != hashConfig(m.ConfigFile()) {
			return nil, ErrConfig
		}
		task, err := repo.RepositorySnapshotTask(ctx, in)
		if err != nil {
			return nil, err
		}
		if task == nil {
			return nil, ai.ErrNotFound
		}
		var canceled ai.Task
		if r.URL.Path == "/bootstrap/cancel-retained" {
			canceled, err = m.cancelOriginalRetainedTask(ctx, repo, *task)
		} else {
			canceled, err = repo.CancelOriginalBeforeDispatch(ctx, task.ID, task.Revision)
		}
		if err != nil {
			return nil, err
		}
		runner.Cancel(task.ID)
		return publicAITask(canceled), nil
	case "/bootstrap":
		var in ai.RepositoryBootstrapRequest
		if decodeInput(r, &in) != nil || in.ConfigID != hashConfig(m.options.ConfigFile) {
			return nil, ErrConfig
		}
		return repo.RepositoryBootstrap(ctx, in)
	case "/daily-charge":
		var in ai.RepositoryDailyChargeRequest
		if decodeInput(r, &in) != nil || in.Bootstrap.ConfigID != hashConfig(m.ConfigFile()) {
			return nil, ErrConfig
		}
		return repo.RepositoryDailyCharge(ctx, in)
	case "/probe":
		if decodeInput(r, &struct{}{}) != nil {
			return nil, ErrConfig
		}
		configID := hashConfig(m.ConfigFile())
		var original *ai.Task
		if repo.SupportsRetainedConnectionProbes() {
			current, err := repo.ConnectionProbeOwner(ctx, configID)
			if err != nil {
				return nil, err
			}
			if current == nil {
				original, err = m.pendingRetainedConnectionProbe(ctx, repo, "")
				if err != nil {
					return nil, err
				}
			}
		}
		var task ai.Task
		err := m.withAIQueueSettings(ctx, repo, func(ctx context.Context, s config.AISettings) error {
			if s.Mode == "off" {
				return ErrUnavailable
			}
			var err error
			if repo.SupportsConnectionProbes() {
				if original != nil {
					current, err := repo.ConnectionProbeOwner(ctx, configID)
					if err != nil {
						return err
					}
					if current == nil {
						task = publicAITask(*original)
						return nil
					}
				}
				task, err = repo.EnqueueConnectionProbe(ctx, configID, s)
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
	case "/budget-usage":
		if r.Method != http.MethodGet {
			return nil, ErrConfig
		}
		s, err := config.LoadAISettings(config.AISettingsPath(m.ConfigFile()))
		if err != nil {
			return nil, err
		}
		return repo.BudgetUsage(ctx, s.Budgets.DailyCalls, time.Now())
	case "/status":
		if r.Method != "GET" {
			return nil, ErrConfig
		}
		health, err := repo.FailureHealth(ctx)
		if err != nil {
			return nil, err
		}
		return map[string]any{"ready": true, "health": health}, nil
	case "/overview":
		if r.Method != http.MethodGet {
			return nil, ErrConfig
		}
		return m.aiFailureOverview(ctx, repo)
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
		if errors.Is(err, ai.ErrNotFound) {
			t, err = m.retainedHistoricalAITask(ctx, repo, in.ID)
		}
		return publicAITask(t), err
	case "/cancel":
		var in struct {
			ID string `json:"id"`
		}
		if decodeInput(r, &in) != nil {
			return nil, ErrConfig
		}
		t, err := repo.Task(ctx, in.ID)
		if errors.Is(err, ai.ErrNotFound) {
			canceled, err := m.cancelRetainedHistoricalAITask(ctx, repo, in.ID)
			return publicAITask(canceled), err
		}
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
		settings, err := m.loadAISettings(ctx)
		if err != nil {
			return t, err
		}
		passive := ai.PassiveReceipt(t)
		if (settings.Mode == "off" || !probe && !aiMountAllowed(settings, t.Target.MountID)) && !passive {
			t.State = "canceled"
			return t, nil
		}
		var client *ai.Client
		var technicalScope ai.FailureScope
		var verifyTechnicalScope func(context.Context) bool
		var cooldown func(context.Context, ai.Task, config.AISettings, time.Time) (time.Time, error)
		credentialEpoch := ai.CredentialEpochUnobserved
		retainedWorker, retained := ctx.Value(retainedAIWorkerKey{}).(retainedAIWorker)
		var retainedProgress *model.AIRecoveryProgress
		if retained && len(t.RecoveryHistory) > 0 && !passive && t.CompletedRecovery == nil {
			previous := t.RecoveryHistory[len(t.RecoveryHistory)-1]
			progress, err := m.AIRecoveryProgress(ctx, previous.Expected)
			if err != nil {
				return t, err
			}
			if err := repo.VerifyRetainedRecoveryNext(ctx, t, progress, time.Now()); err != nil {
				if errors.Is(err, model.ErrVersionChanged) {
					t.LastError, t.NextAt = "retained_progress_unverified", time.Now().Add(10*time.Second)
					return t, nil
				}
				return t, err
			}
			if progress.Done {
				t.Recovery, t.Apply, t.CompletedRecovery = nil, nil, &previous
				t.State, t.LastError, t.NextAt = "completed", "", time.Time{}
				return t, nil
			}
			retainedProgress = &progress
		}
		if !passive {
			if !probe && t.Target.MountID != "" {
				spec, er := m.aiObservationSpec(ctx, t.Target.MountID)
				if er != nil {
					return t, er
				}
				if t.OriginalFailure != nil && t.OwnerKey != "" {
					cooldown = func(ctx context.Context, task ai.Task, current config.AISettings, now time.Time) (time.Time, error) {
						return m.taskSharedCooldown(ctx, repo, task, current, now, spec)
					}
				}
				credentialEpoch, er = m.aiCredentialEpoch(ctx, spec.Profile)
				if er != nil {
					return t, er
				}
				if t.State == "diagnosing" && credentialEpoch != ai.CredentialEpochUnobserved && !spec.Mount.Archived {
					ep, _, er := readEndpointAt(spec.Paths.Root, t.Target.MountID, m.ConfigFile())
					if er == nil {
						technicalScope = ai.FailureScope{ConfigID: hashConfig(m.ConfigFile()), MountID: spec.Mount.ID,
							ProfileID: spec.Profile.ID, IdentityHash: spec.Profile.IdentityHash}
						verifyTechnicalScope = func(ctx context.Context) bool {
							if !m.currentAIWorker(ctx, technicalScope, ep) {
								return false
							}
							current, er := m.aiCredentialEpoch(ctx, spec.Profile)
							return er == nil && current == credentialEpoch
						}
					}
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
				current, er := m.loadAISettings(ctx)
				if er != nil {
					return er
				}
				if current.Revision != settings.Revision || current.PolicyRevision != settings.PolicyRevision || current.Mode == "off" || !probe && !aiMountAllowed(current, t.Target.MountID) {
					return config.ErrAISettingsChanged
				}
				if retained && !m.currentAIWorker(ctx, retainedAIWorkerScope(retainedWorker), retainedWorker.endpoint) {
					return config.ErrAISettingsChanged
				}
				if probe || retained {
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
		pipeline := ai.Pipeline{CredentialEpoch: credentialEpoch, TechnicalScope: technicalScope, VerifyTechnicalScope: verifyTechnicalScope, Repository: repo, Worker: m, Model: client, SharedCooldown: cooldown, Settings: func(ctx context.Context) (config.AISettings, error) {
			current, err := m.loadAISettings(ctx)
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
		if retained {
			pipeline.RetireAbsentRecovery = func(ctx context.Context, recovery model.AIRecoveryRequest) error {
				var proof model.AIUnacceptedRecovery
				if err := m.callAIWorker(ctx, recovery.Expected.Target.MountID, "/ai/retire-unaccepted-recovery", recovery, &proof); err != nil {
					return err
				}
				if proof.Recovery != recovery || proof.StoreSource != retainedWorker.storeSource {
					return ErrInstanceChanged
				}
				return nil
			}
			pipeline.RetireAbsentApply = func(ctx context.Context, apply model.AIApplyRequest) error {
				var proof model.AIUnacceptedApply
				if err := m.callAIWorker(ctx, apply.Expected.Target.MountID, "/ai/retire-unaccepted-apply", apply, &proof); err != nil {
					return err
				}
				if proof.Apply != apply || proof.StoreSource != retainedWorker.storeSource {
					return ErrInstanceChanged
				}
				return nil
			}
			pipeline.BeforeDispatch = func(ctx context.Context, task ai.Task) (out ai.Task, err error) {
				err = m.withAIWorkerQueueSettings(ctx, repo, func(ctx context.Context, s config.AISettings) error {
					if s.Mode != "auto" || !aiMountAllowed(s, task.Target.MountID) ||
						!m.currentAIWorker(ctx, retainedAIWorkerScope(retainedWorker), retainedWorker.endpoint) {
						return model.ErrVersionChanged
					}
					out, err = repo.IssueRetainedDispatch(ctx, task, s.PolicyRevision, time.Now(), retainedProgress)
					return err
				})
				return
			}
		}
		return pipeline.Process(ctx, t)
	}
}

func (m *Manager) ValidateAI(ctx context.Context, in model.AIPlanRequest) (out model.AIValidation, err error) {
	err = m.callAIWorker(ctx, in.Expected.Target.MountID, "/ai/validate", in, &out)
	return
}
func (m *Manager) ApplyAI(ctx context.Context, in model.AIApplyRequest) (out model.AIApplyReceipt, err error) {
	err = m.callAIWorker(ctx, in.Expected.Target.MountID, "/ai/apply", in, &out)
	return
}
func (m *Manager) CompletedAI(ctx context.Context, mount model.MountID, id string) (out model.AICompletedRepair, err error) {
	err = m.callAIWorker(ctx, mount, "/ai/completed", struct {
		ID string `json:"id"`
	}{id}, &out)
	return
}

func (m *Manager) ReceiptAI(ctx context.Context, mount model.MountID, id string) (out model.AIApplyReceipt, err error) {
	spec, err := m.aiObservationSpec(ctx, mount)
	if err != nil {
		return out, err
	}
	if err = m.validateOwnership(ctx, spec); err != nil {
		return out, err
	}
	err = m.callAIWorker(ctx, mount, "/ai/receipt", struct {
		ID string `json:"id"`
	}{id}, &out)
	return
}

type aiFailureMountScan struct {
	scope   ai.FailureScope
	worker  endpoint
	enabled bool
}

// pollAIFailures uses durable source pagination, independently of UI status.
// Ready work is published before optional status and receipt observations.
func (m *Manager) pollAIFailures(ctx context.Context, repo *ai.Repository, runners ...*ai.Runner) error {
	settings, err := config.LoadAISettings(config.AISettingsPath(m.ConfigFile()))
	if err != nil {
		return err
	}
	core, err := m.LoadConfig(ctx)
	if err != nil {
		return err
	}
	settings, _ = effectiveAISettings(settings, core)
	if repo.SupportsConnectionProbes() {
		if err := m.withAIQueueSettings(ctx, repo, func(ctx context.Context, s config.AISettings) error {
			_, err := repo.WakeConnectionProbe(ctx, hashConfig(m.ConfigFile()), s, time.Now().UTC())
			return err
		}); err != nil {
			return err
		}
	}
	// Leave time for a short local commit even if the last worker RPC reaches
	// its deadline. Explicit cancellation still applies to both phases.
	scanCtx := ctx
	if deadline, ok := ctx.Deadline(); ok {
		var cancel context.CancelFunc
		reserve := min(time.Second, time.Until(deadline)/3)
		scanCtx, cancel = context.WithDeadline(ctx, deadline.Add(-reserve))
		defer cancel()
	}
	scans := make([]aiFailureMountScan, 0, len(core.Mounts))
	for _, mount := range core.Mounts {
		if scanCtx.Err() != nil {
			break
		}
		spec, err := m.spec(scanCtx, mount.ID)
		if err != nil {
			continue
		}
		scan := aiFailureMountScan{
			scope:   ai.FailureScope{ConfigID: hashConfig(m.ConfigFile()), MountID: mount.ID, ProfileID: spec.Profile.ID, IdentityHash: spec.Profile.IdentityHash},
			enabled: settings.Mode != "off" && aiMountAllowed(settings, mount.ID),
		}
		if scan.enabled {
			scan.worker, err = m.discoverAIMountFailures(scanCtx, repo, spec, scan.scope, runners)
			if err != nil {
				if scanCtx.Err() != nil && ctx.Err() == nil {
					break
				}
				if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
					// An individual page commit can exhaust its own
					// deadline. Keep prior successful scans eligible.
					continue
				}
				return err
			}
		}
		scans = append(scans, scan)
	}
	if err := m.promoteScannedAIFailures(ctx, repo, scans); err != nil {
		return err
	}

	historyObservations := map[model.ProfileID]*aiHistoryObservation{}
	for _, scan := range scans {
		scope := scan.scope
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Confirmed rule receipts remain observable with model work switched off.
		if ids, err := m.reconcileConfirmedRuleReadback(ctx, repo, scope); err == nil {
			cancelAIPlanning(runners, ids)
		}
		if !scan.enabled || scan.worker.InstanceID != "" {
			if err := m.observeAIMountFailures(ctx, repo, scope, scan.worker, runners); err != nil {
				return err
			}
		}
		if scan.enabled {
			if err := m.collectAIHistoryObservation(ctx, repo, scope, historyObservations); err != nil {
				return err
			}
		} else if err := repo.NoteFailureScan(ctx, scope, "disabled", ""); err != nil {
			return err
		}
	}
	idleErr := m.discoverAIHistoryFailures(ctx, repo, historyObservations, runners)
	ids, retiredErr := m.reconcileRetiredRuleReadback(ctx, repo)
	cancelAIPlanning(runners, ids)
	return errors.Join(idleErr, retiredErr)
}

// The original Worker owns the confirmed journal and its bodies. Keep that
// account live through publication so removal cannot miss the new references.
func (m *Manager) reconcileConfirmedRuleReadback(ctx context.Context, repo *ai.Repository, scope ai.FailureScope) ([]string, error) {
	spec, err := m.aiObservationSpec(ctx, scope.MountID)
	if err != nil {
		return nil, err
	}
	ep, key, err := readEndpointAt(spec.Paths.Root, scope.MountID, m.ConfigFile())
	if err != nil {
		return nil, err
	}
	ctx, releaseRepo, err := repo.AdmitHistoryReferences(ctx)
	if err != nil {
		return nil, err
	}
	defer releaseRepo()
	ctx, releaseAccount, err := platform.AdmitHistoryProtection(ctx, m.domain, scope.IdentityHash, true)
	if err != nil {
		return nil, err
	}
	defer releaseAccount()
	if !m.currentAIWorker(ctx, scope, ep) {
		return nil, ErrInstanceChanged
	}
	var resolutions []model.AIRuleResolution
	if err := callEndpoint(ctx, ep, key, "/ai/rule-resolutions", nil, &resolutions); err != nil {
		return nil, err
	}
	after, afterKey, err := readEndpointAt(spec.Paths.Root, scope.MountID, m.ConfigFile())
	if err != nil || after != ep || afterKey != key || !m.currentAIWorker(ctx, scope, ep) {
		return nil, errors.Join(ErrInstanceChanged, err)
	}
	scoped := resolutions[:0]
	for _, p := range resolutions {
		if p.Candidate.MountID == scope.MountID && p.Candidate.IdentityDigest == scope.IdentityHash {
			scoped = append(scoped, p)
		}
	}
	return repo.ResolveByConfirmedRules(ctx, scoped, scope)
}

func (m *Manager) promoteScannedAIFailures(ctx context.Context, repo *ai.Repository, scans []aiFailureMountScan) error {
	workers := make([]aiFailureMountScan, 0, len(scans))
	scanned := make([]ai.FailureScope, 0, len(scans))
	for _, scan := range scans {
		if scan.worker.InstanceID != "" {
			workers = append(workers, scan)
			scanned = append(scanned, scan.scope)
		}
	}
	if len(workers) == 0 {
		return ctx.Err()
	}
	prepared, err := repo.PrepareOriginalSavedPlans(ctx, scanned)
	if err != nil {
		return err
	}
	return m.withAIWorkerQueueSettings(ctx, repo, func(ctx context.Context, s config.AISettings) error {
		if s.Mode == "off" {
			return nil
		}
		desktop, err := m.readDesktopState()
		if err != nil {
			return err
		}
		scopes := make([]ai.FailureScope, 0, len(workers))
		for _, scan := range workers {
			if desktop != nil {
				if desired, known := desktop.Desired[scan.scope.MountID]; known && !desired {
					continue
				}
			}
			if aiMountAllowed(s, scan.scope.MountID) && m.currentAIWorker(ctx, scan.scope, scan.worker) {
				scopes = append(scopes, scan.scope)
			}
		}
		if len(scopes) == 0 {
			return ctx.Err()
		}
		if err := repo.RequeueOriginalSavedPlans(ctx, prepared, scopes); err != nil {
			return err
		}
		return repo.PromoteFailureWaiting(ctx, s.Budgets.QueueSize, scopes)
	})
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
	err = m.callAIWorker(ctx, target.MountID, "/ai/capture", target, &out)
	return
}

func (m *Manager) AIRecoveryActions(ctx context.Context, mount model.MountID) (out []ai.ActionDescriptor, err error) {
	err = m.callAIWorker(ctx, mount, "/ai/descriptors", nil, &out)
	return
}
func (m *Manager) RecoverAI(ctx context.Context, in model.AIRecoveryRequest) (out model.AIActionResult, err error) {
	err = m.callAIWorker(ctx, in.Expected.Target.MountID, "/ai/recover", in, &out)
	return
}
func (m *Manager) CompletedRecoveryAI(ctx context.Context, mount model.MountID, id string) (out model.AICompletedRecovery, err error) {
	err = m.callAIWorker(ctx, mount, "/ai/recovery-receipt", struct {
		ID string `json:"id"`
	}{id}, &out)
	return
}

func (m *Manager) LearnAIResult(ctx context.Context, mount model.MountID, in model.AILearningEvidence) (out []model.AIRuleRecord, err error) {
	err = m.callAIWorker(ctx, mount, "/ai/learn", in, &out)
	return
}
func (m *Manager) AIRules(ctx context.Context, mount model.MountID) (out []model.AIRuleRecord, err error) {
	err = m.callAIWorker(ctx, mount, "/ai/rules", nil, &out)
	return
}
func (m *Manager) QuarantineAIRule(ctx context.Context, mount model.MountID, id string) error {
	return m.callAIWorker(ctx, mount, "/ai/quarantine", struct {
		ID     string `json:"id"`
		Reason string `json:"reason"`
	}{id, "user_disabled"}, nil)
}

func (m *Manager) UndoAI(ctx context.Context, in model.AIUndoRequest) (out model.AIApplyReceipt, err error) {
	err = m.callAIWorker(ctx, in.Expected.Target.MountID, "/ai/undo", in, &out)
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
	err = m.callAIWorker(ctx, in.Target.MountID, "/ai/recovery-progress", in, &out)
	return
}

func (m *Manager) RecheckAIReadRecovery(ctx context.Context, in model.AIRecoveryRequest) (out model.AIReadRecoveryObservation, err error) {
	err = m.callAIWorker(ctx, in.Expected.Target.MountID, "/ai/read-recovery-recheck", in, &out)
	return
}
