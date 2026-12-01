package ai

import (
	"context"
	"errors"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

type RepositoryTaskRequest struct {
	Bootstrap        RepositoryBootstrapRequest `json:"bootstrap"`
	Snapshot         RepositoryBootstrap        `json:"snapshot"`
	ID               string                     `json:"id"`
	ConfigProbe      bool                       `json:"config_probe,omitempty"`
	AllowLegacyProbe bool                       `json:"allow_legacy_probe,omitempty"`
}

// RepositorySnapshotTask fetches one original row under the exact observed
// repository identity. A nil result is a verified absence in that snapshot.
func (r *Repository) RepositorySnapshotTask(ctx context.Context, req RepositoryTaskRequest) (*Task, error) {
	if req.ConfigProbe && req.ID != "" || !req.ConfigProbe && (!repositoryUUID(req.ID) || req.AllowLegacyProbe) ||
		!ValidRepositoryBootstrap(req.Bootstrap, req.Snapshot) || req.Snapshot.ChargeInstallation == "" {
		return nil, model.ErrIdentityChanged
	}
	before, err := r.RepositoryBootstrap(ctx, req.Bootstrap)
	if err != nil {
		return nil, err
	}
	if hashJSON(before) != hashJSON(req.Snapshot) {
		return nil, model.ErrVersionChanged
	}
	var task *Task
	if req.ConfigProbe {
		task, err = r.ConnectionProbeOwner(ctx, req.Bootstrap.ConfigID)
		if err == nil && task == nil && req.AllowLegacyProbe {
			task, err = r.ExistingConnectionProbe(ctx, req.Bootstrap.ConfigID)
		}
	} else {
		read, taskErr := r.Task(ctx, req.ID)
		task, err = &read, taskErr
	}
	if err != nil && (req.ConfigProbe || !errors.Is(err, ErrNotFound)) {
		return nil, err
	}
	after, errAfter := r.RepositoryBootstrap(ctx, req.Bootstrap)
	if errAfter != nil {
		return nil, errAfter
	}
	if hashJSON(after) != hashJSON(before) {
		return nil, model.ErrVersionChanged
	}
	if errors.Is(err, ErrNotFound) || task == nil {
		return nil, nil
	}
	if !req.ConfigProbe && task.ID != req.ID || task.Revision == 0 {
		return nil, ErrEvidenceIntegrity
	}
	return task, nil
}

func ReadRepositorySnapshotTask(ctx context.Context, req RepositoryTaskRequest) (out *Task, err error) {
	err = readOriginalRepository(ctx, req.Bootstrap, func(r *Repository) error {
		if err := r.bindReadOnlyTaskProtection(ctx, req.Bootstrap, req.Snapshot); err != nil {
			return err
		}
		var readErr error
		out, readErr = r.RepositorySnapshotTask(ctx, req)
		return readErr
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// The read-only file handle can verify task archives using the same committed
// protection identity as a running repository. It cannot update that identity.
func (r *Repository) bindReadOnlyTaskProtection(ctx context.Context, request RepositoryBootstrapRequest, snapshot RepositoryBootstrap) error {
	if !ValidRepositoryBootstrap(request, snapshot) || snapshot.Scope == nil || snapshot.ChargeInstallation == "" {
		return model.ErrIdentityChanged
	}
	return r.db.View(func(tx *bolt.Tx) error {
		current, upgrade, err := bootstrapHeaderTx(ctx, tx, request)
		if err != nil {
			return err
		}
		current.FileIdentity = r.fileIdentity
		if hashJSON(current) != hashJSON(snapshot) {
			return model.ErrVersionChanged
		}
		fence, err := readRepositoryChargeFence(tx)
		if err != nil {
			return err
		}
		members := *snapshot.Scope
		if snapshot.Membership != nil {
			members = *snapshot.Membership
		}
		head, chain, err := readRepositoryMembershipTx(ctx, tx, *snapshot.Scope, snapshot.Source, snapshot.ChargeBaseFloor, upgrade)
		if err != nil {
			return err
		}
		r.protection = &repositoryProtection{scope: *snapshot.Scope, members: members, currentMembers: members, floor: snapshot.ChargeBaseFloor,
			source: snapshot.Source, instance: snapshot.Instance, upgrade: upgrade, memberHead: head, memberChain: chain, chargeFence: fence}
		return nil
	})
}
