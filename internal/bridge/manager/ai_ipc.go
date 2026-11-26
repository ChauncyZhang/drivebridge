package manager

import (
	"context"
	"fmt"
	"net/http"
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
	case "/probe":
		s, err := config.LoadAISettings(config.AISettingsPath(m.options.ConfigFile))
		if err != nil {
			return nil, err
		}
		if s.Mode == "off" || len(s.AllowedMounts) == 0 {
			return nil, ErrUnavailable
		}
		return repo.Enqueue(ctx, model.AITarget{MountID: s.AllowedMounts[0], DiagnosticCycle: fmt.Sprintf("probe:%d", s.Revision)}, "probe", fmt.Sprint(s.Revision))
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
		return map[string]bool{"ready": true}, nil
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
		tasks, err := repo.Tasks(ctx)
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
		s, err := config.LoadAISettings(config.AISettingsPath(m.options.ConfigFile))
		if err != nil {
			return nil, err
		}
		if s.Mode == "off" || !aiMountAllowed(s, in.Target.MountID) {
			return nil, ErrUnavailable
		}
		return repo.Enqueue(ctx, in.Target, in.Failure, in.InputHash)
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
		return map[string]string{"ref": in.Ref}, platform.SaveAISecret(ctx, in.Ref, in.Value)
	}
	return nil, ErrConfig
}

// aiProcessor composes only authenticated worker ports and the Responses client.
func (m *Manager) aiProcessor(repo *ai.Repository, secrets *platform.AISecrets) ai.Processor {
	return func(ctx context.Context, t ai.Task) (ai.Task, error) {
		settings, err := config.LoadAISettings(config.AISettingsPath(m.options.ConfigFile))
		if err != nil {
			return t, err
		}
		if settings.Mode == "off" || !aiMountAllowed(settings, t.Target.MountID) {
			t.State = "canceled"
			return t, nil
		}
		client, err := ai.NewClient(ai.ClientOptions{Endpoint: settings.Endpoint, Model: settings.Model, SecretRef: settings.SecretRef, Secrets: secrets})
		if err != nil {
			return t, err
		}
		pipeline := ai.Pipeline{Repository: repo, Worker: m, Model: client, Settings: func(context.Context) (config.AISettings, error) {
			return config.LoadAISettings(config.AISettingsPath(m.options.ConfigFile))
		}, Ready: func(ctx context.Context, s config.AISettings, cycle string) error {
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

// pollAIFailures performs authenticated status reads; it never opens a live
// worker's Store. Actual body capture is a separate, versioned worker request.
func (m *Manager) pollAIFailures(ctx context.Context, repo *ai.Repository) error {
	s, err := config.LoadAISettings(config.AISettingsPath(m.options.ConfigFile))
	if err != nil || s.Mode == "off" {
		return err
	}
	for _, id := range s.AllowedMounts {
		status, err := m.Status(ctx, id)
		if err != nil || !status.Running {
			continue
		}
		for _, issue := range status.Issues {
			if issue.EntryID == "" || !eligibleAIIssue(issue, time.Now()) {
				continue
			}
			failure := issue.Code
			if failure == "" {
				failure = string(issue.State)
			}
			cycle := string(issue.JobID)
			if issue.Online != nil && issue.Online.CycleID != "" {
				cycle = issue.Online.CycleID
			}
			target := model.AITarget{MountID: id, EntryID: issue.EntryID, JobID: issue.JobID, DiagnosticCycle: cycle}
			_, _ = repo.Enqueue(ctx, target, failure, strings.Join([]string{string(issue.JobID), failure}, ":"))
		}
		conflicts, err := m.Conflicts(ctx, id)
		if err == nil {
			for _, view := range conflicts {
				c := view.Conflict
				target := model.AITarget{MountID: id, EntryID: c.EntryID, ConflictID: c.ID, DiagnosticCycle: string(c.ID)}
				_, _ = repo.Enqueue(ctx, target, "conflict", strings.Join([]string{string(c.Local), string(c.Remote), string(c.Draft)}, ":"))
			}
		}

	}
	return nil
}

func eligibleAIIssue(issue model.SyncIssue, now time.Time) bool {
	switch issue.Code {
	case "unsupported_content", "unknown_result", "protocol_error", "api_error_unknown", "unclassified_error":
		return true
	}
	return issue.Online != nil && issue.Online.First != nil && issue.Online.RequestFailures >= 3 && now.Sub(issue.Online.First.At) >= 5*time.Minute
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
