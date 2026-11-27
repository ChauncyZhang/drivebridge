package manager

import (
	"context"
	"errors"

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
