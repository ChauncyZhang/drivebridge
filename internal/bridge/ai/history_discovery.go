package ai

import (
	"context"
	"errors"
	"strings"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

type historyFailureSource struct {
	Schema int             `json:"schema"`
	Seq    uint64          `json:"seq"`
	Active bool            `json:"active"`
	Fact   model.AIFailure `json:"fact"`
}

func HistoryFailureCause(status model.HistoryStatus) string {
	cause := status.MaintenanceError
	if cause == "" {
		cause = status.LastError
	}
	if cause == "" && status.OverBudget {
		cause = "history_over_budget"
	}
	if cause == "" && status.State == "error" {
		cause = "history_error_unknown"
	}
	if len(cause) > 80 || strings.Trim(cause, "abcdefghijklmnopqrstuvwxyz0123456789_") != "" {
		cause = "history_error_unknown"
	}
	return cause
}

// The manager supplies authenticated account-level observations. Producer
// progress is durable before intake, so a restart can deliver the same fact.
// Observations cannot execute compaction or certify its completion.
func (r *Repository) ObserveHistoryFailure(ctx context.Context, scope FailureScope, status model.HistoryStatus) (page model.AIFailurePage, err error) {
	if err = ctx.Err(); err != nil {
		return
	}
	if err = r.checkFailureScope(scope); err != nil {
		return
	}
	if scope.ConfigID == "" || scope.ProfileID == "" || scope.IdentityHash == "" || scope.MountID != "" || scope.RepositoryID == "" {
		return page, ErrFailurePage
	}
	err = r.update(ctx, func(tx *bolt.Tx) error {
		var source historyFailureSource
		e := aiGet(tx, "failure_history_sources", scope.key(), &source)
		if e != nil && !errors.Is(e, ErrNotFound) {
			return e
		}
		if e == nil && source.Schema != 1 {
			return ErrFailurePage
		}
		source.Schema = 1
		cause := HistoryFailureCause(status)
		if cause != "" {
			fact := model.AIFailure{SchemaVersion: 1, Domain: "history", Target: model.AITarget{Type: "profile_history", ProfileID: scope.ProfileID, RepositoryID: scope.RepositoryID}, Failure: model.OnlineFailure{SchemaVersion: 1, Operation: "history_maintenance", Phase: "history", Cause: cause, Outcome: "not_dispatched"}}
			fact.EvidenceHash = hashJSON([]any{scope, cause, status.Bytes, status.BudgetBytes, status.OverBudget, status.Pending, status.Archived})
			if !source.Active || source.Fact.EvidenceHash != fact.EvidenceHash {
				source.Seq++
				fact.Seq, fact.EpisodeID = source.Seq, source.Fact.EpisodeID
				if !source.Active {
					fact.EpisodeID = uuid.NewString()
				}
				source.Active, source.Fact = true, fact
			}
		} else if source.Active {
			source.Seq++
			source.Active = false
			source.Fact.Seq = source.Seq
		}
		var cursor FailureCursor
		if err := aiGet(tx, "failure_cursors", scope.key(), &cursor); err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		if cursor.After > source.Seq {
			return ErrFailurePage
		}
		page = model.AIFailurePage{SchemaVersion: 1, ProfileID: scope.ProfileID, IdentityHash: scope.IdentityHash, After: cursor.After, Through: source.Seq, Next: source.Seq, Done: true}
		if source.Seq > cursor.After {
			if source.Active {
				page.Items = []model.AIFailure{source.Fact}
			} else {
				page.Removed = []model.AIFailure{source.Fact}
			}
		}
		if err := aiPut(tx, "failure_history_sources", scope.key(), source); err != nil {
			return err
		}
		return ctx.Err()
	})
	return
}
