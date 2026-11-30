package history

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
)

func (r *Repository) maintenanceAlreadyPublished(ctx context.Context, record maintenanceRecord) (published bool, err error) {
	err = r.locked(ctx, func(ctx context.Context) error {
		catalogue, err := r.loadCatalogue()
		if err != nil || catalogue.Active != record.Job.CandidateEpoch {
			return err
		}
		if catalogue.Schema != 2 || record.Job.Phase != "ready_to_verify" {
			return ErrIntegrity
		}
		head, err := r.head(ctx)
		if err != nil {
			return err
		}
		if head != record.Job.CandidateHead {
			if _, err = r.git(ctx, nil, "merge-base", "--is-ancestor", record.Job.CandidateHead, head); err != nil {
				return errors.Join(ErrIntegrity, err)
			}
		}
		published = true
		return nil
	})
	return
}

func maintenanceVersionEqual(a, b Version) bool {
	a.Commit, b.Commit = "", ""
	a.Pinned, b.Pinned = false, false
	x, errX := json.Marshal(a)
	y, errY := json.Marshal(b)
	return errX == nil && errY == nil && bytes.Equal(x, y)
}

func verifyMaintenanceCandidate(ctx context.Context, build *Repository, job MaintenanceJob, plan maintenancePlan, sourceVersions []Version) (map[string]bool, error) {
	head, err := build.head(ctx)
	if err != nil || head != job.CandidateHead {
		return nil, errors.Join(ErrIntegrity, err)
	}
	cmd := build.gitCommand(ctx, nil, "fsck", "--no-reflogs", "--full", "--no-dangling")
	stderr := &boundedOutput{limit: 32 << 10}
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.Join(ErrIntegrity, fmt.Errorf("history candidate Git verification: %w", err))
	}
	if err := build.syncIndex(ctx); err != nil {
		return nil, errors.Join(ErrIntegrity, err)
	}
	candidate, err := build.allVersions(ctx)
	if err != nil {
		return nil, err
	}
	if len(candidate)-len(plan.Versions) != job.TailVersions || len(sourceVersions)-len(candidate) != job.ExpiredVersions {
		return nil, ErrIntegrity
	}
	byID := make(map[string]Version, len(sourceVersions))
	var tail []Version
	for _, v := range sourceVersions {
		byID[v.ID] = v
		if v.Order > plan.Ledger.Order {
			tail = append(tail, v)
		}
	}
	if len(tail) != job.TailVersions {
		return nil, ErrIntegrity
	}
	known := make(map[string]bool, len(candidate))
	gitRefs := map[string]bool{}
	sharedAssets := Version{Media: map[string]Ref{}}
	for i, want := range candidate {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		original, ok := byID[want.ID]
		if !ok || known[want.ID] || !maintenanceVersionEqual(want, original) {
			return nil, ErrIntegrity
		}
		if i < len(plan.Versions) {
			if !maintenanceVersionEqual(want, plan.Versions[i]) {
				return nil, ErrIntegrity
			}
		} else if want.ID != tail[i-len(plan.Versions)].ID {
			return nil, ErrIntegrity
		}
		known[want.ID] = true
		for _, ref := range maintenanceVersionRefs(want) {
			if ref.OID != "" {
				gitRefs[ref.OID] = true
			}
			if ref.Asset != "" {
				sharedAssets.Media[ref.Asset] = Ref{Asset: ref.Asset, SHA256: ref.SHA256, Size: ref.Size}
			}
		}
	}
	objects, err := build.git(ctx, nil, "rev-list", "--objects", head)
	if err != nil {
		return nil, err
	}
	for line := range bytes.Lines(objects) {
		oid, _, _ := bytes.Cut(bytes.TrimSpace(line), []byte{' '})
		delete(gitRefs, string(oid))
	}
	if len(gitRefs) != 0 {
		return nil, ErrIntegrity
	}
	if err := build.importVersion(ctx, build, sharedAssets); err != nil {
		return nil, err
	}
	return known, nil
}

// PublishMaintenance verifies the disconnected candidate under its maintenance
// lock, then acquires exclusive account ownership for final policy and root
// snapshots, coverage checks and the atomic switch. The callback must obtain
// authenticated current protection under the supplied ownership context.
func (r *Repository) PublishMaintenance(ctx context.Context, job MaintenanceJob, snapshot func(context.Context) (RetentionPolicy, error)) (CompactResult, error) {
	unlock, err := r.maintenanceLock(ctx)
	if err != nil {
		return CompactResult{}, err
	}
	defer unlock()
	record, plan, err := r.readMaintenance()
	if err != nil {
		return CompactResult{}, err
	}
	latest := record.Job
	if !sameMaintenanceInput(latest, job) || latest.Phase != "ready_to_verify" {
		return CompactResult{}, ErrMaintenanceChanged
	}
	result := CompactResult{Retained: latest.CompletedVersions + latest.TailVersions, Expired: latest.ExpiredVersions, Epoch: latest.CandidateEpoch}
	if done, err := r.maintenanceAlreadyPublished(ctx, record); err != nil || done {
		if err != nil {
			return CompactResult{}, err
		}
		return result, nil
	}
	if snapshot == nil {
		return CompactResult{}, ErrMaintenanceChanged
	}
	source, err := r.maintenanceSource(ctx, latest)
	if err != nil {
		return CompactResult{}, err
	}
	tip := latest.SourceHead
	if latest.TailSourceHead != "" {
		tip = latest.TailSourceHead
	}
	if current, err := source.head(ctx); err != nil || current != tip {
		return CompactResult{}, errors.Join(ErrMaintenanceChanged, err)
	}
	sourceVersions, err := source.allVersions(ctx)
	if err != nil {
		return CompactResult{}, err
	}
	if current, err := source.head(ctx); err != nil || current != tip {
		return CompactResult{}, errors.Join(ErrMaintenanceChanged, err)
	}
	build := cloneRepository(source)
	build.gitDir = filepath.Join(r.dir, filepath.FromSlash(latest.CandidateEpoch))
	if err := platform.CheckNoSymlinks(build.gitDir); err != nil {
		return CompactResult{}, err
	}
	known, err := verifyMaintenanceCandidate(ctx, build, latest, plan, sourceVersions)
	if err != nil {
		return CompactResult{}, err
	}
	sourceLedger, err := source.loadLedger(ctx, tip)
	if err != nil {
		return CompactResult{}, err
	}
	candidateLedger, err := build.loadLedger(ctx, latest.CandidateHead)
	if err != nil {
		return CompactResult{}, err
	}
	watermarks, err := json.Marshal(sourceLedger)
	if err != nil {
		return CompactResult{}, err
	}
	copiedWatermarks, err := json.Marshal(candidateLedger)
	if err != nil || !bytes.Equal(watermarks, copiedWatermarks) {
		return CompactResult{}, errors.Join(ErrIntegrity, err)
	}

	ctx, release, err := platform.AdmitHistoryProtection(ctx, r.protectionDomain, r.identity, false)
	if err != nil {
		return CompactResult{}, err
	}
	defer release()
	current := func(ctx context.Context) error {
		catalogue, err := r.loadCatalogue()
		if err != nil {
			return err
		}
		if catalogue.Active != latest.SourceEpoch {
			return ErrMaintenanceChanged
		}
		head, err := r.head(ctx)
		if err != nil || head != tip {
			return errors.Join(ErrMaintenanceChanged, err)
		}
		return nil
	}
	if err := r.locked(ctx, current); err != nil {
		return CompactResult{}, err
	}
	policy, err := snapshot(ctx)
	if err != nil {
		return CompactResult{}, err
	}
	policy, policyHash, err := normalizeMaintenancePolicy(policy)
	if err != nil {
		return CompactResult{}, errors.Join(ErrMaintenanceChanged, err)
	}
	if policyHash != latest.PolicyHash {
		return CompactResult{}, ErrMaintenancePolicyChanged
	}
	err = r.locked(ctx, func(ctx context.Context) error {
		if err := current(ctx); err != nil {
			return err
		}
		missing, storage, err := r.missingMaintenanceProtection(ctx, sourceVersions, known, policy, latest.Storage)
		if err != nil {
			return err
		}
		if len(missing) != 0 {
			return &maintenanceExpansionProof{root: r.dir, record: record.Job, planHash: record.PlanHash,
				tip: tip, watermarks: sourceLedger, originals: sourceVersions, verified: known, required: missing, storage: storage}
		}
		head, err := build.head(ctx)
		if err != nil || head != latest.CandidateHead {
			return errors.Join(ErrIntegrity, err)
		}
		catalogue, err := r.loadCatalogue()
		if err != nil {
			return err
		}
		if catalogue.Schema != 2 {
			return ErrIntegrity
		}
		catalogue.Previous = append(catalogue.Previous, retiredEpoch{latest.SourceEpoch, time.Now().UTC().Add(7 * 24 * time.Hour)})
		catalogue.Active = latest.CandidateEpoch
		raw, err := json.Marshal(catalogue)
		if err != nil {
			return err
		}
		if err := r.checkMaintenanceWriteSpace(ctx, storage, uint64(len(raw))*2+(64<<10)); err != nil {
			return err
		}
		if err := writePrivate(filepath.Join(r.dir, "active.json"), raw); err != nil {
			return err
		}
		r.gitDir = build.gitDir
		return nil
	})
	if err != nil {
		return CompactResult{}, err
	}
	return result, nil
}

func (r *Repository) missingMaintenanceProtection(ctx context.Context, all []Version, known map[string]bool, policy RetentionPolicy, report model.HistoryMaintenanceStorage) ([]string, model.HistoryMaintenanceStorage, error) {
	pins, err := r.readPins()
	if err != nil {
		return nil, report, err
	}
	var omitted []Version
	for _, v := range all {
		if !known[v.ID] {
			omitted = append(omitted, v)
		}
	}
	leases, err := r.activeLeases(omitted)
	if err != nil {
		return nil, report, err
	}
	protected := retainVersions(all, policy, pins, leases)
	report.ProtectedBytes, err = logicalMaintenanceBytes(ctx, protected)
	report.BudgetBytes = uint64(policy.MaxBytes)
	if err != nil {
		return nil, report, err
	}
	if report.ProtectedBytes > report.BudgetBytes {
		return nil, report, &MaintenanceSpaceError{Cause: ErrMaintenanceProtectedBudget, Storage: report}
	}
	var missing []string
	for _, v := range protected {
		if err := ctx.Err(); err != nil {
			return nil, report, err
		}
		if !known[v.ID] {
			missing = append(missing, v.ID)
		}
	}
	return missing, report, nil
}
