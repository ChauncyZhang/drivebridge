package manager

import (
	"context"
	"errors"
	"time"

	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
)

var ErrAIFailureProtocol = errors.New("AI failure discovery protocol unavailable")

// AIFailuresPage never opens a worker database or infers facts from UI status.
// The IPC envelope binds the instance; this check also binds the account and
// pagination contract before a page can enter the persistent runner queue.
func (m *Manager) AIFailuresPage(ctx context.Context, mount model.MountID, req model.AIFailurePageRequest) (page model.AIFailurePage, err error) {
	if req.MountID == "" {
		req.MountID = mount
	}
	if req.MountID != mount {
		return page, ErrConfig
	}
	spec, err := m.spec(ctx, mount)
	if err != nil {
		return page, err
	}
	if err = m.call(ctx, mount, "/ai/failures", req, &page); err != nil {
		return page, err
	}
	if page.SchemaVersion != 1 {
		return page, ErrAIFailureProtocol
	}
	if page.MountID != mount || page.ProfileID != spec.Profile.ID || page.IdentityHash != spec.Profile.IdentityHash {
		return page, ErrInstanceChanged
	}
	if page.After != req.After || page.Indexing && (page.Done || len(page.Items)+len(page.Removed) != 0) {
		return page, ErrAIFailureProtocol
	}
	if page.Indexing {
		return page, nil
	}
	if page.Through < req.After || page.Next < req.After || page.Next > page.Through || req.Through != 0 && page.Through != req.Through || page.Done && page.Next != page.Through || !page.Done && page.Next <= req.After {
		return page, ErrAIFailureProtocol
	}
	seen := map[uint64]bool{}
	for _, group := range [][]model.AIFailure{page.Items, page.Removed} {
		last := req.After
		for _, f := range group {
			if f.SchemaVersion != 1 || f.Seq <= last || f.Seq > page.Next || seen[f.Seq] || f.EpisodeID == "" || f.EvidenceHash == "" {
				return page, ErrAIFailureProtocol
			}
			if f.Target.MountID != mount || f.Target.ProfileID != spec.Profile.ID {
				return page, ErrInstanceChanged
			}
			seen[f.Seq], last = true, f.Seq
		}
	}
	return page, nil
}

func (m *Manager) discoverAIMountFailures(ctx context.Context, repo *ai.Repository, scope ai.FailureScope, runners []*ai.Runner) error {
	cursor, err := repo.FailureCursor(ctx, scope)
	if err != nil {
		return err
	}
	// Bound one mount's work, while draining rebuild batches inside the scan
	// rather than spending a ten-second interval per500 healthy directories.
	until := time.Now().Add(2 * time.Second)
	for batches := 0; batches < 500 && time.Now().Before(until); batches++ {
		if err := ctx.Err(); err != nil {
			return noteAIFailureScan(ctx, repo, scope, "waiting_worker", "scan_interrupted")
		}
		req := model.AIFailurePageRequest{MountID: scope.MountID, After: cursor.After, Limit: 100}
		if !cursor.Complete {
			req.Through = cursor.Through
		}
		page, err := m.AIFailuresPage(ctx, scope.MountID, req)
		if err != nil {
			state, code := "waiting_worker", errorCode(err)
			if errors.Is(err, ErrAIFailureProtocol) || errors.Is(err, ErrConfig) {
				state, code = "waiting_upgrade", "unsupported_protocol"
			}
			if errors.Is(err, ErrInstanceChanged) || errors.Is(err, model.ErrIdentityChanged) {
				state = "waiting_identity"
			}
			return noteAIFailureScan(ctx, repo, scope, state, code)
		}
		var result ai.IntakeResult
		err = m.withAIQueueSettings(ctx, repo, func(ctx context.Context, s config.AISettings) error {
			limit := 0
			if s.Mode != "off" && aiMountAllowed(s, scope.MountID) {
				limit = s.Budgets.QueueSize
			}
			var err error
			result, err = repo.AcceptFailurePage(ctx, scope, page, limit)
			return err
		})
		if err != nil {
			if errors.Is(err, ai.ErrFailurePage) {
				return noteAIFailureScan(ctx, repo, scope, "waiting_upgrade", "invalid_failure_page")
			}
			return err
		}
		cancelAIPlanning(runners, result.ChangedTaskIDs)
		cursor = result.Cursor
		if page.Done {
			if err := m.wakeAIObservedTasks(ctx, repo, scope, time.Now().UTC()); err != nil {
				return err
			}
			if err := m.wakeAIBudgetTasks(ctx, repo, scope); err != nil {
				return err
			}
			return m.reconcileAIFailureProofs(ctx, repo, scope, time.Now().UTC(), runners)
		}
	}
	return nil
}

// A scan's deadline must not prevent recording that coverage is now stale.
// This bounded cleanup writes diagnostics only; it admits no model/cloud work.
func noteAIFailureScan(ctx context.Context, repo *ai.Repository, scope ai.FailureScope, state, code string) error {
	noteCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	return repo.NoteFailureScan(noteCtx, scope, state, code)
}
