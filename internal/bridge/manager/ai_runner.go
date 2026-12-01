package manager

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gofrs/flock"
	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
)

func hashConfig(path string) string {
	path = filepath.Clean(path)
	if runtime.GOOS == "windows" {
		path = strings.ToLower(path)
	}
	sum := sha256.Sum256([]byte(path))
	return hex.EncodeToString(sum[:])
}

func sameAIPath(a, b string) bool {
	return a == b || runtime.GOOS == "windows" && strings.ToLower(a) == strings.ToLower(b)
}

func (m *Manager) aiRoot(ctx context.Context) (string, error) {
	c, err := m.LoadConfig(ctx)
	if err != nil {
		return "", err
	}
	paths, err := config.DefaultPaths()
	if err != nil {
		return "", err
	}
	if c.StateDir != "" {
		paths.StateDir = c.StateDir
	}
	return filepath.Join(paths.StateDir, "ai", hashConfig(m.options.ConfigFile)), nil
}
func (m *Manager) readAIEndpoint(ctx context.Context) (endpoint, string, error) {
	root, err := m.aiRoot(ctx)
	if err != nil {
		return endpoint{}, "", err
	}
	return readAIEndpointAt(root, m.options.ConfigFile)
}

// Resolve the recorded original path even when current configuration moved.
func readAIEndpointAt(root, configFile string) (endpoint, string, error) {
	if !filepath.IsAbs(root) || filepath.Clean(root) != root || !filepath.IsAbs(configFile) || filepath.Clean(configFile) != configFile {
		return endpoint{}, "", ErrInstanceChanged
	}
	for _, name := range []string{"endpoint.json", "control.key"} {
		if err := platform.CheckNoSymlinks(filepath.Join(root, name)); err != nil {
			return endpoint{}, "", err
		}
	}
	raw, err := os.ReadFile(filepath.Join(root, "endpoint.json"))
	if err != nil {
		return endpoint{}, "", err
	}
	var ep endpoint
	if len(raw) > 64<<10 || json.Unmarshal(raw, &ep) != nil || ep.SchemaVersion != 1 || !sameAIPath(ep.ConfigFile, configFile) || ep.MountID != "" || !validID(ep.InstanceID) || ep.PID <= 0 || ep.KeyRef != "control.key" {
		return ep, "", ErrInstanceChanged
	}
	u, err := url.Parse(ep.Address)
	if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return ep, "", ErrInstanceChanged
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil || port < 1 || port > 65535 {
		return ep, "", ErrInstanceChanged
	}
	key, err := os.ReadFile(filepath.Join(root, "control.key"))
	if err != nil || len(key) != 64 {
		return ep, "", ErrInstanceChanged
	}
	if _, err = hex.DecodeString(string(key)); err != nil {
		return ep, "", ErrInstanceChanged
	}
	return ep, string(key), nil
}
func (m *Manager) callAI(ctx context.Context, route string, input, output any) error {
	ep, key, err := m.readAIEndpoint(ctx)
	if err != nil {
		return err
	}
	return callEndpoint(ctx, ep, key, route, input, output)
}
func (m *Manager) EnsureAIRunner(ctx context.Context) error {
	release, err := m.startLease(ctx)
	if err != nil {
		return err
	}
	defer release()
	root, err := m.aiRoot(ctx)
	if err != nil {
		return err
	}
	readyCtx, cancel := context.WithTimeout(ctx, m.options.ReadyTimeout)
	defer cancel()
	original, err := m.retainedAIRoot(readyCtx, root)
	if err != nil {
		return err
	}
	configFile := m.ConfigFile()
	if original != nil {
		if _, err = m.observeRetainedAIRoot(readyCtx, *original); err != nil {
			return err
		}
		root, configFile = original.Root, original.ConfigFile
	}
	if err = platform.EnsurePrivateDir(root); err != nil {
		return err
	}
	lockPath := filepath.Join(root, "start.lock")
	if err = platform.CheckNoSymlinks(lockPath); err != nil {
		return err
	}
	lock := flock.New(lockPath)
	ok, err := lock.TryLockContext(readyCtx, 20*time.Millisecond)
	if err != nil {
		return err
	}
	if !ok {
		return ErrReadyTimeout
	}
	defer lock.Unlock()
	_ = platform.SecurePrivate(lockPath, false)
	lockedOriginal, err := m.retainedAIRoot(readyCtx, root)
	if err != nil {
		return err
	}
	if original != nil && (lockedOriginal == nil || lockedOriginal.FileIdentity != original.FileIdentity) {
		return ErrAIRootRosterIntegrity
	}
	original = lockedOriginal
	if original != nil {
		root, configFile = original.Root, original.ConfigFile
	}
	probeCtx, probeCancel := context.WithTimeout(readyCtx, time.Second)
	defer probeCancel()
	if original != nil {
		snapshot, err := m.observeRetainedAIRoot(probeCtx, *original)
		if err != nil {
			return err
		}
		if !snapshot.Offline {
			if err := m.checkLiveChargeProtocol(probeCtx, snapshot); err != nil {
				return err
			}
			return retainedAIRunnerStatus(probeCtx, *original, snapshot)
		}
	} else if err = m.callAI(probeCtx, "/status", nil, nil); err == nil {
		return ai.ErrRepositoryProtectionRequired
	}
	probeCancel()
	args := []string{"feishu", "--bridge-config", configFile}
	if m.options.CLIExecutable != "" {
		args = append(args, "--lark-cli", m.options.CLIExecutable)
	}
	args = append(args, "_ai_runner")
	if _, err = m.spawn(readyCtx, args, filepath.Join(root, "runner.log")); err != nil {
		return err
	}
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		retained, observeErr := m.retainedAIRoot(readyCtx, root)
		if observeErr == nil && retained != nil {
			snapshot, snapshotErr := m.observeRetainedAIRoot(readyCtx, *retained)
			if snapshotErr == nil && !snapshot.Offline && m.checkLiveChargeProtocol(readyCtx, snapshot) == nil &&
				retainedAIRunnerStatus(readyCtx, *retained, snapshot) == nil {
				return nil
			}
		}
		select {
		case <-readyCtx.Done():
			return ErrReadyTimeout
		case <-tick.C:
		}
	}
}

var errAIChargeMembershipChanged = errors.New("verified AI repository membership changed")

func (m *Manager) RunAIRunner(ctx context.Context) error {
	secrets := platform.NewAISecretsWithLocalDir(m.aiLocalKeyDir())
	defer secrets.Close()
	for {
		err := m.runAIRunner(ctx, secrets)
		if !errors.Is(err, errAIChargeMembershipChanged) {
			return err
		}
		if ctx.Err() != nil {
			return nil
		}
	}
}

func (m *Manager) runAIRunner(ctx context.Context, secrets *platform.AISecrets) error {
	serviceCtx := platform.WithoutHistoryProtection(ctx)
	release, err := m.startLease(ctx)
	if err != nil {
		return err
	}
	defer func() {
		if release != nil {
			release()
		}
	}()
	root, err := m.aiRoot(ctx)
	if err != nil {
		return err
	}
	original, err := m.retainedAIRoot(ctx, root)
	if err != nil {
		return err
	}
	if original == nil {
		if err = m.enrollCurrentAIChargeRoot(ctx, root); err != nil {
			return err
		}
	} else {
		root = original.Root
	}
	if err = m.enrollHistoricalAIChargeRoots(ctx); err != nil {
		return err
	}
	if err = m.activateNativeChargeRoots(ctx); err != nil {
		return err
	}
	charging, err := m.retainedAIRoot(ctx, root)
	if err != nil {
		return err
	}
	if charging == nil {
		return ErrAIRootRosterIntegrity
	}
	chargingRoot := *charging
	current, err := m.observeRetainedAIRoot(ctx, chargingRoot)
	if err != nil {
		return err
	}
	if !current.Offline || current.Header.ChargeInstallation == "" || current.Header.Scope == nil {
		return ai.ErrRepositoryProtectionRequired
	}
	scope, err := m.verifiedAIChargeScope(ctx, chargeScopeForOriginal(AIRootCandidate{ConfigFile: chargingRoot.ConfigFile}, current.Header))
	if err != nil {
		return err
	}
	repo, err := ai.OpenProtectedRepository(ctx, root, scope, m.domain,
		ai.RepositoryOptions{ExpectedBootstrap: &current.Header, ChargeInstallation: current.Header.ChargeInstallation})
	if err != nil {
		return err
	}
	defer repo.Close()
	chargingRoot, err = m.registerAIChargingRoot(ctx, root, repo)
	if err != nil {
		return err
	}
	originalRepo := repo
	repo = repo.WithBudgetAdmission(func(ctx context.Context, request ai.CoordinatedBudgetRequest) (ai.CoordinatedBudgetUsage, func(context.Context, string) error, func(), error) {
		return m.admitOriginalBudgets(ctx, chargingRoot, originalRepo, request)
	})
	var refreshMembership atomic.Bool
	var retainedWork sync.Mutex
	runner := &ai.Runner{Repository: repo, WithQueueAdmission: m.aiRunnerQueueAdmission(repo), BindQueueObservation: m.bindAIWorkerObservation,
		VerifyCaptureReferences: m.verifyAICaptureReferences, StopBeforeNextTick: refreshMembership.Load,
		AfterCommit: func(ctx context.Context, task ai.Task) { m.notifyAITask(ctx, repo, task) }}
	// Task execution is composed in the manager; the repository has no mount DB.
	runner.Process = m.aiProcessor(repo, secrets)
	runner.AlternateTick = m.retainedAITicker(root, repo, secrets, &retainedWork)
	closeServer, err := m.serveAI(serviceCtx, root, repo, secrets, runner)
	if err != nil {
		return err
	}
	defer closeServer()
	// Only startup/readiness owns this lease. Long service/model/cloud work
	// must neither retain it nor inherit an ancestor's history admission.
	release()
	release = nil
	scanCtx, stopScan := context.WithCancel(serviceCtx)
	var scanWG sync.WaitGroup
	scanWG.Add(1)
	go func() {
		defer scanWG.Done()
		tick := time.NewTicker(10 * time.Second)
		defer tick.Stop()
		var afterHistoricalRoot string
		var legacyProbeHandled bool
		for {
			callCtx, cancel := context.WithTimeout(scanCtx, 5*time.Second)
			updated, scopeErr := m.verifiedAIChargeScope(callCtx, scope)
			if scopeErr == nil && len(updated.Accounts) > len(scope.Accounts) {
				// Let the current durable task settle before the repository
				// writer drains and reopens on its expanded membership.
				refreshMembership.Store(true)
				cancel()
				return
			}
			if !legacyProbeHandled {
				legacyProbeHandled, _ = m.adoptCurrentLegacyConnectionProbe(callCtx, root, repo)
			}
			_ = m.pollAIFailures(callCtx, repo, runner)
			_ = m.reconcileAIHistoricalTargets(callCtx, repo, root)
			_ = repo.Prune(callCtx, time.Now())
			cancel()
			if retainedWork.TryLock() {
				retainedCtx, cancelRetained := context.WithTimeout(scanCtx, 5*time.Second)
				_ = m.reconcileRetainedHistoricalAI(retainedCtx, root, &afterHistoricalRoot)
				cancelRetained()
				retainedWork.Unlock()
			}
			select {
			case <-scanCtx.Done():
				return
			case <-tick.C:
			}
		}
	}()
	defer func() { stopScan(); scanWG.Wait() }()
	err = runner.Run(serviceCtx)
	if err == nil && refreshMembership.Load() && ctx.Err() == nil {
		return errAIChargeMembershipChanged
	}
	return err
}

func (m *Manager) aiRunnerQueueAdmission(repo *ai.Repository) func(context.Context, ai.Task, bool, func(context.Context, int) error) error {
	return func(ctx context.Context, task ai.Task, exclusive bool, publish func(context.Context, int) error) error {
		admit := repo.AdmitHistoryReferences
		if exclusive {
			admit = repo.AdmitCaptureReferences
		}
		return m.withAIWorkerQueueAdmission(ctx, admit, func(ctx context.Context, s config.AISettings) error {
			if s.Mode == "off" || !aiMountAllowed(s, task.Target.MountID) ||
				task.Capture != nil && task.Capture.Expected.PolicyRevision != s.PolicyRevision ||
				task.Apply != nil && (s.Mode != "auto" || task.Apply.Expected.PolicyRevision != s.PolicyRevision) ||
				task.Recovery != nil && (s.Mode != "auto" || task.Recovery.Expected.PolicyRevision != s.PolicyRevision) {
				return publish(ctx, 0)
			}
			observed, ok := ctx.Value(aiWorkerObservationKey{}).(aiWorkerObservation)
			if !ok || observed.scope.MountID != task.Target.MountID || !m.currentAIWorker(ctx, observed.scope, observed.endpoint) {
				return publish(ctx, 0)
			}
			return publish(ctx, s.Budgets.QueueSize)
		})
	}
}

type aiWorkerObservationKey struct{}

type aiWorkerObservation struct {
	scope    ai.FailureScope
	endpoint endpoint
}

func (m *Manager) bindAIWorkerObservation(ctx context.Context, task ai.Task) context.Context {
	spec, err := m.aiObservationSpec(ctx, task.Target.MountID)
	if err != nil || spec.Mount.Archived {
		return ctx
	}
	ep, _, err := readEndpointAt(spec.Paths.Root, task.Target.MountID, m.ConfigFile())
	if err != nil {
		return ctx
	}
	scope := ai.FailureScope{
		ConfigID: hashConfig(m.ConfigFile()), MountID: spec.Mount.ID,
		ProfileID: spec.Profile.ID, IdentityHash: spec.Profile.IdentityHash,
	}
	return context.WithValue(ctx, aiWorkerObservationKey{}, aiWorkerObservation{scope: scope, endpoint: ep})
}

func (m *Manager) verifyAICaptureReferences(ctx context.Context, request model.AICaptureReferences) error {
	observed, ok := ctx.Value(aiWorkerObservationKey{}).(aiWorkerObservation)
	if !ok || request.Expected.Target.MountID != observed.scope.MountID || request.Expected.Target.ProfileID != observed.scope.ProfileID ||
		!m.currentAIWorker(ctx, observed.scope, observed.endpoint) {
		return ErrInstanceChanged
	}
	check, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := m.callAIWorker(check, observed.scope.MountID, "/ai/capture-references", request, nil); err != nil {
		return err
	}
	if !m.currentAIWorker(ctx, observed.scope, observed.endpoint) {
		return ErrInstanceChanged
	}
	return nil
}

func (m *Manager) serveAI(ctx context.Context, root string, repo *ai.Repository, secrets *platform.AISecrets, runner *ai.Runner) (func(), error) {
	return m.serveAIControl(root, func(r *http.Request) (any, error) {
		return m.aiDispatch(r, repo, secrets, runner)
	})
}

func (m *Manager) serveAIControl(root string, dispatch func(*http.Request) (any, error)) (func(), error) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	var nonce [32]byte
	if _, err = rand.Read(nonce[:]); err != nil {
		listener.Close()
		return nil, err
	}
	key := hex.EncodeToString(nonce[:])
	ep := endpoint{SchemaVersion: 1, ConfigFile: m.options.ConfigFile, InstanceID: uuid.NewString(), PID: os.Getpid(), Address: "http://" + listener.Addr().String(), KeyRef: "control.key"}
	keyPath := filepath.Join(root, "control.key")
	if err = platform.CheckNoSymlinks(keyPath); err != nil {
		listener.Close()
		return nil, err
	}
	if err = os.WriteFile(keyPath, []byte(key), 0600); err != nil {
		listener.Close()
		return nil, err
	}
	if err = platform.SecurePrivate(keyPath, false); err != nil {
		listener.Close()
		return nil, err
	}
	if err = atomicJSON(filepath.Join(root, "endpoint.json"), ep); err != nil {
		listener.Close()
		return nil, err
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		out := envelope{InstanceID: ep.InstanceID, PID: ep.PID, ConfigFile: ep.ConfigFile, Ready: true}
		if r.Header.Get("Origin") != "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+key)) != 1 || r.Header.Get("X-DriveBridge-Instance") != ep.InstanceID {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		value, err := dispatch(r)
		if err != nil {
			out.Error = aiErrorInfo(err)
		} else {
			out.Data, _ = json.Marshal(value)
		}
		_ = json.NewEncoder(w).Encode(out)
	})
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 << 10}
	go func() { _ = server.Serve(listener) }()
	return func() {
		shutdown, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdown)
		_ = server.Close()
		_ = os.Remove(filepath.Join(root, "endpoint.json"))
		_ = os.Remove(keyPath)
	}, nil
}
func aiErrorInfo(err error) *Error {
	var upstream *ai.Error
	if errors.As(err, &upstream) {
		return &Error{Code: upstream.Code, Retryable: upstream.Code == "rate_limited" || upstream.Code == "transport_error" || upstream.Code == "request_timeout", Message: "AI 服务暂不可用"}
	}
	if errors.Is(err, ai.ErrBudget) {
		return &Error{Code: "ai_budget", Message: "自动处理预算已用尽"}
	}
	if errors.Is(err, ai.ErrNotFound) {
		return &Error{Code: "ai_not_found", Message: "未找到 AI 任务"}
	}
	return ErrorInfo(err)
}
func (m *Manager) AIEnqueue(ctx context.Context, target model.AITarget, failure, inputHash string) (task ai.Task, err error) {
	s, err := m.loadAISettings(ctx)
	if err != nil {
		return task, err
	}
	if s.Mode == "off" || !aiMountAllowed(s, target.MountID) {
		return task, ErrUnavailable
	}
	if err = m.EnsureAIRunner(ctx); err != nil {
		return task, err
	}
	err = m.callAI(ctx, "/enqueue", aiEnqueueRequest{target, failure, inputHash}, &task)
	return
}
func aiMountAllowed(s config.AISettings, id model.MountID) bool {
	for _, allowed := range s.AllowedMounts {
		if id == allowed {
			return true
		}
	}
	return false
}

func aiWorkerErrorInfo(err error) *Error {
	var detailed interface {
		AIValidationFeedback() *model.AIValidationFeedback
	}
	if errors.As(err, &detailed) && detailed.AIValidationFeedback() != nil {
		code := "ai_validation_rejected"
		if errors.Is(err, model.ErrUnsupportedContent) {
			code = "unsupported_content"
		}
		return &Error{Code: code, Message: "候选校验未通过，请按字段反馈修正", Validation: detailed.AIValidationFeedback()}
	}

	if errors.Is(err, model.ErrAIFormatNeedsMerge) {
		return &Error{Code: "ai_format_needs_merge", Message: "格式已校验，需要先协调并发内容变化"}
	}
	if errors.Is(err, model.ErrAIReceiptAbsent) {
		return &Error{Code: "ai_receipt_absent", Message: "该请求没有已接受的执行记录"}
	}
	if errors.Is(err, model.ErrAIJobBlocked) {
		return &Error{Code: "ai_job_blocked", Message: "已提交任务当前无法继续同步，保留原始记录"}
	}
	if errors.Is(err, model.ErrAIRepeatedAction) {
		return &Error{Code: "ai_no_new_evidence", Message: "相同输入上的相同恢复动作已执行，等待新证据"}
	}
	if errors.Is(err, model.ErrUnsupportedContent) {
		return &Error{Code: "unsupported_content", Message: "候选内容、映射或已验证云端能力不支持此操作"}
	}
	if errors.Is(err, ai.ErrInvalidProposal) {
		return &Error{Code: "ai_validation_rejected", Message: "候选未通过来源和内容保留校验"}
	}
	return ErrorInfo(err)
}

// With confirmed rules enabled, the process also reconciles executor receipts
// while model requests remain disabled by Mode=off.
func shouldSuperviseAIRunner(s config.AISettings, id model.MountID) bool {
	return aiMountAllowed(s, id) && (s.Mode != "off" || s.UseLearnedRules)
}
