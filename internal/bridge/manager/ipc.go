package manager

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/rclone/rclone/internal/bridge/buildinfo"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
)

const maxIPCBody = 128 << 20

type endpoint struct {
	SchemaVersion int           `json:"schema_version"`
	MountID       model.MountID `json:"mount_id"`
	ConfigFile    string        `json:"config_file"`
	InstanceID    string        `json:"instance_id"`
	PID           int           `json:"pid"`
	Address       string        `json:"address"`
	KeyRef        string        `json:"key_ref"`
}
type envelope struct {
	InstanceID string          `json:"instance_id"`
	PID        int             `json:"pid"`
	MountID    model.MountID   `json:"mount_id"`
	ConfigFile string          `json:"config_file"`
	Ready      bool            `json:"ready"`
	Data       json.RawMessage `json:"data,omitempty"`
	Error      *Error          `json:"error,omitempty"`
}
type Error struct {
	Validation *model.AIValidationFeedback `json:"validation,omitempty"`
	Online     *model.OnlineFailure        `json:"online,omitempty"`
	Code       string                      `json:"code"`
	Retryable  bool                        `json:"retryable"`
	Message    string                      `json:"message"`
}

func (e *Error) AIValidationFeedback() *model.AIValidationFeedback { return e.Validation }

func (e *Error) Error() string     { return e.Code }
func (e *Error) Is(err error) bool { return errors.Is(errorFromCode(e.Code), err) }
func (m *Manager) writeEndpoint(id model.MountID, e endpoint) error {
	s, err := m.spec(context.Background(), id)
	if err != nil {
		return err
	}
	return atomicJSON(filepath.Join(s.Paths.Root, "ipc.json"), e)
}
func (m *Manager) readEndpoint(id model.MountID) (endpoint, string, error) {
	spec, err := m.spec(context.Background(), id)
	if err != nil {
		return endpoint{}, "", err
	}
	return readEndpointAt(spec.Paths.Root, id, m.options.ConfigFile)
}

// readEndpointAt is bound to a validated historical ownership record, allowing
// installation recovery without trusting the current config's mutable paths.
func readEndpointAt(root string, id model.MountID, configFile string) (endpoint, string, error) {
	var e endpoint
	if !filepath.IsAbs(root) || !filepath.IsAbs(configFile) || !validID(string(id)) {
		return e, "", ErrInstanceChanged
	}
	path := filepath.Join(root, "ipc.json")
	if err := platform.CheckNoSymlinks(path); err != nil {
		return e, "", err
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return e, "", err
	}
	if len(b) > 64<<10 || json.Unmarshal(b, &e) != nil || e.SchemaVersion != 1 || e.MountID != id || e.ConfigFile != configFile || !validID(e.InstanceID) || e.PID <= 0 || e.KeyRef != "ipc.key" {
		return e, "", ErrInstanceChanged
	}
	u, err := url.Parse(e.Address)
	if err != nil || u.Scheme != "http" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.Hostname() != "127.0.0.1" {
		return e, "", ErrInstanceChanged
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil || port < 1 || port > 65535 {
		return e, "", ErrInstanceChanged
	}
	keyPath := filepath.Join(root, e.KeyRef)
	if err = platform.CheckNoSymlinks(keyPath); err != nil {
		return e, "", err
	}
	raw, err := os.ReadFile(keyPath)
	if err != nil {
		return e, "", err
	}
	if len(raw) != 64 {
		return e, "", ErrInstanceChanged
	}
	if _, err = hex.DecodeString(string(raw)); err != nil {
		return e, "", ErrInstanceChanged
	}
	return e, string(raw), nil
}
func (m *Manager) call(ctx context.Context, id model.MountID, route string, input, output any) error {
	ep, key, err := m.readEndpoint(id)
	if err != nil {
		return err
	}
	if observed, ok := ctx.Value(aiWorkerObservationKey{}).(aiWorkerObservation); ok && observed.scope.MountID == id && ep != observed.endpoint {
		return ErrInstanceChanged
	}
	return callEndpoint(ctx, ep, key, route, input, output)
}
func callEndpoint(ctx context.Context, ep endpoint, key, route string, input, output any) error {
	var body io.Reader
	method := "GET"
	if input != nil {
		data, err := json.Marshal(input)
		if err != nil {
			return ErrConfig
		}
		if len(data) > maxIPCBody {
			return ErrConfig
		}
		body = bytes.NewReader(data)
		method = "POST"
	}
	req, err := http.NewRequestWithContext(ctx, method, ep.Address+route, body)
	if err != nil {
		return ErrUnavailable
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("X-DriveBridge-Instance", ep.InstanceID)
	req.Header.Set("Content-Type", "application/json")
	client := http.Client{Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}, Timeout: 0}
	res, err := client.Do(req)
	if err != nil {
		return ErrUnavailable
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxIPCBody+1))
	if err != nil || len(raw) > maxIPCBody {
		return ErrUnavailable
	}
	var out envelope
	if json.Unmarshal(raw, &out) != nil {
		return ErrInstanceChanged
	}
	if out.InstanceID != ep.InstanceID || out.PID != ep.PID || out.MountID != ep.MountID || out.ConfigFile != ep.ConfigFile {
		return ErrInstanceChanged
	}
	if out.Error != nil {
		return out.Error
	}
	if res.StatusCode != http.StatusOK {
		return ErrUnavailable
	}
	if output != nil && len(out.Data) > 0 {
		if err = json.Unmarshal(out.Data, output); err != nil {
			return ErrUnavailable
		}
	}
	return nil
}
func (m *Manager) serveWorker(w *worker) (func(), error) {
	if err := platform.EnsurePrivateDir(w.spec.Paths.Root); err != nil {
		return nil, err
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	keyBytes := make([]byte, 32)
	if _, err = rand.Read(keyBytes); err != nil {
		listener.Close()
		return nil, err
	}
	key := hex.EncodeToString(keyBytes)
	keyPath := filepath.Join(w.spec.Paths.Root, "ipc.key")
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
	releaseOwner, err := lockWorkerInstance(w.spec.Paths.Root, w.instance)
	if err != nil {
		listener.Close()
		return nil, err
	}
	ep := endpoint{SchemaVersion: 1, MountID: w.spec.Mount.ID, ConfigFile: m.options.ConfigFile, InstanceID: w.instance, PID: os.Getpid(), Address: "http://" + listener.Addr().String(), KeyRef: "ipc.key"}
	if err = m.writeEndpoint(w.spec.Mount.ID, ep); err != nil {
		releaseOwner()
		listener.Close()
		return nil, err
	}
	handler := http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Content-Type", "application/json")
		rw.Header().Set("Cache-Control", "no-store")
		provided := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if len(provided) != len(key) || subtle.ConstantTimeCompare([]byte(provided), []byte(key)) != 1 {
			rw.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Host != listener.Addr().String() || r.Header.Get("Origin") != "" || r.Header.Get("X-DriveBridge-Instance") != w.instance {
			rw.WriteHeader(http.StatusForbidden)
			return
		}
		w.mu.Lock()
		ready := w.ready
		w.mu.Unlock()
		out := envelope{InstanceID: w.instance, PID: os.Getpid(), MountID: w.spec.Mount.ID, ConfigFile: m.options.ConfigFile, Ready: ready}
		var value any
		var err error
		if r.URL.RawQuery != "" || r.URL.RawPath != "" {
			err = ErrConfig
		} else {
			value, err = w.dispatch(r)
		}
		if err != nil {
			out.Error = ErrorInfo(err)
			if strings.HasPrefix(r.URL.Path, "/ai/") {
				out.Error = aiWorkerErrorInfo(err)
			}
		} else {
			out.Data, _ = json.Marshal(value)
		}
		_ = json.NewEncoder(rw).Encode(out)
	})
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 << 10}
	go func() { _ = server.Serve(listener) }()
	return func() {
		defer releaseOwner()
		_ = server.Close()
		current, _, err := m.readEndpoint(w.spec.Mount.ID)
		if err == nil && current.InstanceID == w.instance {
			_ = os.Remove(filepath.Join(w.spec.Paths.Root, "ipc.json"))
			_ = os.Remove(keyPath)
		}
	}, nil
}
func decodeInput(r *http.Request, v any) error {
	if r.Method != "POST" {
		return ErrConfig
	}
	d := json.NewDecoder(io.LimitReader(r.Body, maxIPCBody+1))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return ErrConfig
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return ErrConfig
	}
	return nil
}
func (w *worker) dispatch(r *http.Request) (any, error) {
	ctx := r.Context()
	if r.URL.Path == "/status" && r.Method == "GET" {
		return w.status(ctx)
	}
	w.mu.Lock()
	s := w.services
	ready := w.ready
	w.mu.Unlock()
	if s == nil || !ready {
		return nil, ErrReadyTimeout
	}
	switch r.URL.Path {
	case "/ai/evaluation-mount", "/ai/evaluation-remote", "/ai/evaluation-provision", "/ai/evaluation-baseline", "/ai/evaluation-file", "/ai/evaluation-failure", "/ai/target-owner", "/ai/read-recovery-recheck", "/ai/failure-resolution", "/ai/failures", "/ai/rule-resolutions", "/ai/recovery-progress", "/ai/namespace-target", "/ai/directory-target", "/ai/cancel", "/ai/undo", "/ai/learn", "/ai/rules", "/ai/quarantine", "/ai/recover", "/ai/recovery-receipt", "/ai/retire-unaccepted-recovery", "/ai/original-namespace-receipt", "/ai/descriptors", "/ai/validate", "/ai/apply", "/ai/retire-unaccepted-apply", "/ai/receipt", "/ai/completed", "/ai/capture", "/ai/capture-snapshot", "/ai/capture-references", "/link/target", "/link/cache", "/local-metadata/reconcile", "/history/protection-snapshot", "/history/pending", "/history/version-local", "/history/body-local", "/history/pending-bytes", "/history/protection", "/history/sync", "/history/current", "/history/restore", "/upload-copy", "/upload-recover", "/retry", "/draft", "/resolve", "/cache/clean", "/conflict/claim", "/conflict/export", "/conflict", "/refresh-directories", "/refresh-directory":
		controlCtx, release, err := w.beginControl(ctx)
		if err != nil {
			return nil, err
		}
		defer release()
		ctx = controlCtx
	}
	switch r.URL.Path {
	case "/ai/evaluation-provision":
		var in evaluationProvisionIPCRequest
		if decodeInput(r, &in) != nil || !validID(in.Run.ExecutionID) || !evaluationHash(in.ManifestSHA256, 32) || !w.spec.Remote.AccountRoot {
			return nil, ErrConfig
		}
		if err := w.checkEvaluationRuntime(in.SourceCommit, in.AccountSHA256); err != nil {
			return nil, err
		}
		if s.provisionEvaluationBase == nil {
			return nil, ErrUnavailable
		}
		path := filepath.Join(w.spec.Paths.Root, "evaluation-fixtures", in.Run.ExecutionID+".json")
		return s.provisionEvaluationBase(ctx, path, in, w.evaluationUploadIdle)
	case "/ai/evaluation-remote":
		var in evaluationRemoteEditIPCRequest
		if decodeInput(r, &in) != nil || !validID(in.Provision.Run.ExecutionID) || !evaluationHash(in.Provision.ManifestSHA256, 32) ||
			!validAIEvaluationBaseline(in.Mounted) || !w.spec.Remote.AccountRoot {
			return nil, ErrConfig
		}
		if err := w.checkEvaluationRuntime(in.Provision.SourceCommit, in.Provision.AccountSHA256); err != nil {
			return nil, err
		}
		if s.stageEvaluationRemote == nil {
			return nil, ErrUnavailable
		}
		path := filepath.Join(w.spec.Paths.Root, "evaluation-fixtures", in.Provision.Run.ExecutionID+".json")
		return s.stageEvaluationRemote(ctx, path, in, w.evaluationUploadIdle)
	case "/ai/evaluation-baseline":
		var in evaluationBaselineIPCRequest
		if r.Method != http.MethodPost || decodeInput(r, &in) != nil || !validID(in.Baseline.ExecutionID) ||
			!evaluationHash(in.Baseline.BaseSHA256, 32) || !evaluationHash(in.Baseline.RemoteSHA256, 32) || !w.spec.Remote.AccountRoot {
			return nil, ErrConfig
		}
		if err := w.checkEvaluationRuntime(in.SourceCommit, in.AccountSHA256); err != nil {
			return nil, err
		}
		if s.observeEvaluationBaseline == nil {
			return nil, ErrUnavailable
		}
		return s.observeEvaluationBaseline(ctx, in.Baseline)
	case "/ai/evaluation-failure":
		var in evaluationFailureIPCRequest
		if r.Method != http.MethodPost || decodeInput(r, &in) != nil || !validID(string(in.Source.Target.EntryID)) ||
			in.Source.LocalSHA256 != "" && !evaluationHash(in.Source.LocalSHA256, 32) ||
			!w.spec.Remote.AccountRoot || s.store == nil {
			return nil, ErrConfig
		}
		if err := w.checkEvaluationRuntime(in.SourceCommit, in.AccountSHA256); err != nil {
			return nil, err
		}
		return s.store.EvaluationFailure(ctx, in.Source)
	case "/ai/evaluation-mount":
		var in evaluationNativeIPCRequest
		if decodeInput(r, &in) != nil || !w.spec.Remote.AccountRoot {
			return nil, ErrConfig
		}
		return w.evaluationNativeMount(s, in)
	case "/ai/evaluation-file":
		var in evaluationFileIPCRequest
		if r.Method != http.MethodPost || decodeInput(r, &in) != nil || !validID(in.File.ExecutionID) ||
			!validID(string(in.File.EntryID)) || !validID(in.File.RequestID) || !w.spec.Remote.AccountRoot {
			return nil, ErrConfig
		}
		if err := w.checkEvaluationRuntime(in.SourceCommit, in.AccountSHA256); err != nil {
			return nil, err
		}
		if s.observeEvaluationFile == nil {
			return nil, ErrUnavailable
		}
		if !in.RequireNative {
			return s.observeEvaluationFile(ctx, in.File)
		}
		native := evaluationNativeIPCRequest{SourceCommit: in.SourceCommit, AccountSHA256: in.AccountSHA256}
		before, err := w.evaluationNativeMount(s, native)
		if err != nil {
			return nil, err
		}
		file, err := s.observeEvaluationFile(ctx, in.File)
		if err != nil {
			return nil, err
		}
		after, err := w.evaluationNativeMount(s, native)
		if err != nil || after != before {
			return nil, ErrInstanceChanged
		}
		file.NativeMount = &after
		return file, nil
	case "/ai/target-owner":
		var in model.AITargetOwnershipRequest
		if r.Method != "POST" || decodeInput(r, &in) != nil || in.Owner.MountID != w.spec.Mount.ID || in.Owner.ProfileID != w.spec.Profile.ID || in.Owner.IdentityHash != w.spec.Profile.IdentityHash || in.Owner.Root != w.spec.Paths.Root || !validID(in.Owner.Fence) || !validID(in.Owner.ExpectedSource) {
			return nil, ErrConfig
		}
		if s.store == nil {
			return nil, ErrUnavailable
		}
		return s.store.AITargetOwnership(ctx, in)
	case "/history/protection-snapshot":
		var in model.HistoryProtectionRequest
		if decodeInput(r, &in) != nil || in.MountID != w.spec.Mount.ID || in.ProfileID != w.spec.Profile.ID || in.IdentityHash != w.spec.Profile.IdentityHash || in.Root != w.spec.Paths.Root || !validID(in.Fence) || !validID(in.ExpectedSource) {
			return nil, ErrConfig
		}
		if s.store == nil {
			return nil, ErrUnavailable
		}
		// Read the original committed transaction without reference admission:
		// the authenticated coordinator is holding account exclusion already.
		return s.store.HistoryProtectionSnapshot(ctx, in)
	case "/ai/read-recovery-recheck":
		var in model.AIRecoveryRequest
		if r.Method != "POST" || decodeInput(r, &in) != nil || in.Expected.Target.MountID != w.spec.Mount.ID || in.Expected.Target.ProfileID != w.spec.Profile.ID || !validID(in.ActionID) {
			return nil, ErrConfig
		}
		if s.readRecoveryRecheckAI == nil {
			return nil, ErrUnavailable
		}
		return s.readRecoveryRecheckAI(ctx, in)
	case "/ai/failure-resolution":
		var in model.AIFailure
		if r.Method != "POST" || decodeInput(r, &in) != nil || in.Target.MountID != w.spec.Mount.ID || in.Target.ProfileID != w.spec.Profile.ID {
			return nil, ErrConfig
		}
		if s.store == nil {
			return nil, ErrUnavailable
		}
		return s.store.AIFailureResolution(ctx, in)
	case "/ai/failures":
		var in model.AIFailurePageRequest
		if decodeInput(r, &in) != nil || in.MountID != w.spec.Mount.ID {
			return nil, ErrConfig
		}
		if s.store == nil {
			return nil, ErrUnavailable
		}
		page, err := s.store.AIFailuresPage(ctx, in)
		if err == nil && w.spec.Remote.AccountRoot {
			w.annotateEvaluationFailures(ctx, s.store, page.Items)
		}
		return page, err
	case "/ai/rule-resolutions":
		if r.Method != "GET" {
			return nil, ErrConfig
		}
		if s.ruleResolutionsAI == nil {
			return []model.AIRuleResolution{}, nil
		}
		return s.ruleResolutionsAI(ctx)
	case "/ai/recovery-progress":
		var in model.AIExpected
		if decodeInput(r, &in) != nil || in.Target.MountID != w.spec.Mount.ID {
			return nil, ErrConfig
		}
		if s.recoveryProgressAI == nil {
			return nil, ErrUnavailable
		}
		return s.recoveryProgressAI(ctx, in)
	case "/ai/namespace-target":
		var in struct {
			ID string `json:"id"`
		}
		if decodeInput(r, &in) != nil || !validID(in.ID) {
			return nil, ErrConfig
		}
		_, entry, err := s.store.AINamespaceContext(ctx, model.AITarget{MountID: w.spec.Mount.ID, NamespaceID: in.ID})
		if err != nil {
			return nil, err
		}
		return model.AITarget{MountID: w.spec.Mount.ID, EntryID: entry.ID, NamespaceID: in.ID}, nil
	case "/ai/directory-target":
		var in struct {
			Remote string `json:"remote"`
		}
		if decodeInput(r, &in) != nil {
			return nil, ErrConfig
		}
		en, err := s.store.EntryByRemote(ctx, in.Remote)
		if err != nil {
			return nil, err
		}
		if en.Kind != model.KindFolder {
			return nil, ErrConfig
		}
		return model.AITarget{MountID: w.spec.Mount.ID, EntryID: en.ID}, nil
	case "/ai/cancel":
		var in struct {
			ID string `json:"id"`
		}
		if decodeInput(r, &in) != nil || !validID(in.ID) {
			return nil, ErrConfig
		}
		return nil, w.manager.withAIConfigAdmission(ctx, func() error { return s.store.CancelAIRequest(ctx, in.ID) })
	case "/ai/undo":
		var in model.AIUndoRequest
		if decodeInput(r, &in) != nil || in.Expected.Target.MountID != w.spec.Mount.ID {
			return nil, ErrConfig
		}
		if s.undoAI == nil {
			return nil, ErrUnavailable
		}
		return s.undoAI(ctx, in)
	case "/ai/learn":
		var in model.AILearningEvidence
		if decodeInput(r, &in) != nil {
			return nil, ErrConfig
		}
		if s.learnAI == nil {
			return nil, ErrUnavailable
		}
		return s.learnAI(ctx, in)
	case "/ai/rules":
		return s.store.AIRules(ctx)
	case "/ai/quarantine":
		var in struct {
			ID     string `json:"id"`
			Reason string `json:"reason"`
		}
		if decodeInput(r, &in) != nil || len(in.ID) != 64 || len(in.Reason) > 200 {
			return nil, ErrConfig
		}
		if s.quarantineAI == nil {
			return nil, ErrUnavailable
		}
		return nil, s.quarantineAI(ctx, in.ID, in.Reason)
	case "/ai/descriptors":
		if s.recoveryDescriptorsAI == nil {
			return nil, ErrUnavailable
		}
		return s.recoveryDescriptorsAI(), nil
	case "/ai/recover":
		var in model.AIRecoveryRequest
		if decodeInput(r, &in) != nil || in.Expected.Target.MountID != w.spec.Mount.ID {
			return nil, ErrConfig
		}
		if s.recoveryAI == nil {
			return nil, ErrUnavailable
		}
		return s.recoveryAI(ctx, in)
	case "/ai/original-namespace-receipt":
		var in originalNamespaceReceiptRequest
		if r.Method != "POST" || decodeInput(r, &in) != nil {
			return nil, ErrConfig
		}
		req := in.Request
		if !validID(req.ActionID) || req.Expected.Target.MountID != w.spec.Mount.ID ||
			req.Expected.Target.NamespaceID == "" || req.Action.DescriptorID != "observe_pending_operation" ||
			req.ActionHash != req.Digest() {
			return nil, ErrConfig
		}
		if s.store == nil {
			return nil, ErrUnavailable
		}
		proof, err := s.store.ConfirmedAINamespaceReceipt(ctx, req)
		if in.ObservePending && errors.Is(err, model.ErrUnknownResult) && s.resumeOriginalNamespaceAI != nil {
			return s.resumeOriginalNamespaceAI(ctx, req)
		}
		return proof, err
	case "/ai/recovery-receipt":
		var in struct {
			ID string `json:"id"`
		}
		if decodeInput(r, &in) != nil || !validID(in.ID) {
			return nil, ErrConfig
		}
		if s.recoveryReceiptAI == nil {
			return nil, ErrUnavailable
		}
		return s.recoveryReceiptAI(ctx, in.ID)
	case "/ai/validate":
		var in model.AIPlanRequest
		if decodeInput(r, &in) != nil || in.Expected.Target.MountID != w.spec.Mount.ID {
			return nil, ErrConfig
		}
		if s.validateAI == nil {
			return nil, ErrUnavailable
		}
		return s.validateAI(ctx, in)
	case "/ai/retire-unaccepted-recovery":
		var in model.AIRecoveryRequest
		if decodeInput(r, &in) != nil || in.Expected.Target.MountID != w.spec.Mount.ID || s.store == nil {
			return nil, ErrConfig
		}
		return s.store.RetireUnacceptedAIRecovery(ctx, in)
	case "/ai/retire-unaccepted-apply":
		var in model.AIApplyRequest
		if decodeInput(r, &in) != nil || in.Expected.Target.MountID != w.spec.Mount.ID || s.store == nil {
			return nil, ErrConfig
		}
		return s.store.RetireUnacceptedAIApply(ctx, in)
	case "/ai/apply":
		var in model.AIApplyRequest
		if decodeInput(r, &in) != nil || in.Expected.Target.MountID != w.spec.Mount.ID {
			return nil, ErrConfig
		}
		if s.applyAI == nil {
			return nil, ErrUnavailable
		}
		return s.applyAI(ctx, in)
	case "/ai/receipt", "/ai/completed":
		var in struct {
			ID string `json:"id"`
		}
		if decodeInput(r, &in) != nil || !validID(in.ID) {
			return nil, ErrConfig
		}
		if r.URL.Path == "/ai/receipt" {
			return s.store.AIReceipt(ctx, in.ID)
		}
		if s.completeAI == nil {
			return nil, ErrUnavailable
		}
		return s.completeAI(ctx, in.ID)
	case "/ai/capture":
		var in model.AITarget
		if decodeInput(r, &in) != nil || in.MountID != w.spec.Mount.ID || !validID(string(in.EntryID)) {
			return nil, ErrConfig
		}
		if s.captureAI == nil {
			return nil, ErrUnavailable
		}
		return s.captureAI(ctx, in)
	case "/ai/capture-snapshot", "/ai/capture-references":
		var in model.AICaptureReferences
		if decodeInput(r, &in) != nil || in.Expected.Target.MountID != w.spec.Mount.ID || in.Expected.Target.ProfileID != w.spec.Profile.ID ||
			r.URL.Path == "/ai/capture-snapshot" && (in.SnapshotID == "" || in.HasArtifacts()) {
			return nil, ErrConfig
		}
		if s.store == nil {
			return nil, ErrUnavailable
		}
		return nil, s.store.CheckAICaptureReferences(ctx, in)
	case "/link/target":
		var in linkTargetRequest
		if err := decodeInput(r, &in); err != nil {
			return nil, err
		}
		return readLinkTarget(ctx, s.store, in.Remote)
	case "/link/cache":
		var in linkCacheRequest
		if err := decodeInput(r, &in); err != nil {
			return nil, err
		}
		return nil, cacheLinkTarget(ctx, s.store, in)
	case "/local-metadata/reconcile":
		return s.store.ReconcileSystemMetadata(ctx)
	case "/history/pending":
		var in historyLocalRequest
		if err := decodeInput(r, &in); err != nil {
			return nil, err
		}
		return localPendingHistory(ctx, s.store, in)
	case "/history/version-local":
		var in historyLocalRequest
		if err := decodeInput(r, &in); err != nil {
			return nil, err
		}
		return localHistoryVersion(ctx, s.store, in.ID)
	case "/history/body-local":
		var in historyLocalRequest
		if err := decodeInput(r, &in); err != nil {
			return nil, err
		}
		return localHistoryBody(ctx, s.store, in.ID, in.Role)
	case "/history/current":
		var in struct {
			ID model.EntryID `json:"id"`
		}
		if err := decodeInput(r, &in); err != nil || !validID(string(in.ID)) {
			return nil, ErrConfig
		}
		return historyCurrent(ctx, s.store, in.ID)
	case "/history/restore":
		var in model.HistoryRestoreRequest
		if err := decodeInput(r, &in); err != nil {
			return nil, err
		}
		return w.restoreHistory(ctx, in)
	case "/history/protection":
		if r.Method != "GET" {
			return nil, ErrConfig
		}
		return s.store.HistoryProtection(ctx)
	case "/history/pending-bytes":
		if r.Method != "GET" {
			return nil, ErrConfig
		}
		return s.store.PendingHistoryBytes(ctx)
	case "/history/status":
		if r.Method != "GET" {
			return nil, ErrConfig
		}
		return w.historyStatus(ctx)
	case "/history/sync":
		var in struct{}
		if err := decodeInput(r, &in); err != nil {
			return nil, err
		}
		repo, err := w.manager.historyRepository(ctx, w.spec.Profile.ID)
		if err != nil {
			return nil, err
		}
		return repo.Ingest(ctx, s.store)
	case "/refresh-directory":
		var in struct {
			Remote *string `json:"remote"`
		}
		if r.URL.RawQuery != "" {
			return nil, ErrConfig
		}
		if err := decodeInput(r, &in); err != nil {
			return nil, err
		}
		if in.Remote == nil || !model.ValidDirectoryRemote(*in.Remote) {
			return nil, ErrConfig
		}
		if s.refreshDirectory == nil {
			return nil, ErrDriver
		}
		return struct{}{}, s.refreshDirectory(ctx, *in.Remote)
	case "/refresh-directories":
		var in struct{}
		if err := decodeInput(r, &in); err != nil {
			return nil, err
		}
		if s.refreshDirectories == nil {
			return nil, ErrDriver
		}
		return struct{}{}, s.refreshDirectories(ctx)
	case "/stop", "/recovery/stop":
		var input struct {
			Wait         int64  `json:"wait_ns"`
			CancelOrigin string `json:"cancel_origin,omitempty"`
		}
		if err := decodeInput(r, &input); err != nil {
			return nil, err
		}
		if input.Wait < 0 || time.Duration(input.Wait) > 24*time.Hour {
			return nil, ErrConfig
		}
		if input.CancelOrigin != "" {
			return struct{}{}, w.stopPolicyOrigin(ctx, time.Duration(input.Wait), r.URL.Path == "/recovery/stop", input.CancelOrigin)
		}
		return struct{}{}, w.stopPolicy(ctx, time.Duration(input.Wait), r.URL.Path == "/recovery/stop")
	case "/upload-recover":
		var in model.CreateRecoveryRequest
		if r.URL.RawQuery != "" {
			return nil, ErrConfig
		}
		if err := decodeInput(r, &in); err != nil {
			return nil, err
		}
		if err := ValidateCreateRecoveryRequest(in); err != nil {
			return nil, err
		}
		if s.recoverCreation == nil {
			return nil, ErrUnavailable
		}
		return s.recoverCreation(ctx, in)
	case "/upload-copy":
		var in struct {
			ID model.JobID `json:"id"`
		}
		if err := decodeInput(r, &in); err != nil || !validID(string(in.ID)) {
			return nil, ErrConfig
		}
		return pendingUploadCopy(ctx, s.store, in.ID)
	case "/uploads":
		if r.Method != "GET" {
			return nil, ErrConfig
		}
		return s.store.Pending(ctx)
	case "/retry":
		var in struct{}
		if err := decodeInput(r, &in); err != nil {
			return nil, err
		}
		if s.retry == nil {
			return nil, ErrDriver
		}
		return struct{}{}, s.retry(ctx)
	case "/conflicts":
		if r.Method != "GET" {
			return nil, ErrConfig
		}
		return w.conflicts(ctx)
	case "/conflict":
		var in struct {
			ID        model.ConflictID `json:"id"`
			NoRefresh bool             `json:"no_refresh"`
		}
		if err := decodeInput(r, &in); err != nil {
			return nil, err
		}
		return w.conflictDetail(ctx, in.ID, !in.NoRefresh)
	case "/conflict/export":
		var in struct {
			ID model.ConflictID `json:"id"`
		}
		if err := decodeInput(r, &in); err != nil {
			return nil, err
		}
		return s.store.ExportConflictCopies(ctx, in.ID)
	case "/conflict/claim":
		var in struct {
			ID model.ConflictID `json:"id"`
		}
		if err := decodeInput(r, &in); err != nil {
			return nil, err
		}
		return s.store.ClaimConflictNotification(ctx, in.ID)
	case "/draft":
		var in struct {
			ID      model.ConflictID `json:"id"`
			Content []byte           `json:"content"`
		}
		if err := decodeInput(r, &in); err != nil {
			return nil, err
		}
		return struct{}{}, s.store.SaveDraft(ctx, in.ID, bytes.NewReader(in.Content))
	case "/resolve":
		var in model.ResolveRequest
		if err := decodeInput(r, &in); err != nil {
			return nil, err
		}
		if s.resolve == nil {
			return nil, ErrDriver
		}
		return struct{}{}, s.resolve(ctx, in)
	case "/cache":
		if r.Method != "GET" {
			return nil, ErrConfig
		}
		return cacheStatus(w.spec.Paths.Root)
	case "/cache/clean":
		var in struct{}
		if err := decodeInput(r, &in); err != nil {
			return nil, err
		}
		owned, release, err := w.manager.admitCleanCache(ctx, w.spec)
		if err != nil {
			return nil, err
		}
		defer release()
		return s.store.GC(owned, storeGCOptions(w.spec.Mount.CacheMaxBytes))
	case "/logs":
		if r.Method != "GET" {
			return nil, ErrConfig
		}
		return readLogs(filepath.Join(w.spec.Paths.Logs, "events.jsonl"))
	default:
		return nil, ErrConfig
	}
}

func (w *worker) evaluationUploadIdle(ctx context.Context) (bool, error) {
	status, err := w.status(ctx)
	return evaluationCanBeginSave(status), err
}

func (w *worker) checkEvaluationRuntime(sourceCommit, accountHash string) error {
	if sourceCommit == "" || sourceCommit != buildinfo.CleanSourceRevision() {
		return ErrInstanceChanged
	}
	if accountHash != evaluationAccountSHA256(w.spec) {
		return model.ErrIdentityChanged
	}
	return nil
}
