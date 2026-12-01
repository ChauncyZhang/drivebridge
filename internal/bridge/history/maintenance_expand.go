package history

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"

	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
)

// This proof is issued only by final publication with the current account
// snapshot held. Expanding an existing job can only add protected content.
type maintenanceExpansionProof struct {
	root       string
	record     MaintenanceJob
	planHash   string
	tip        string
	watermarks ledger
	originals  []Version
	verified   map[string]bool
	required   []string
	storage    model.HistoryMaintenanceStorage
}

func (*maintenanceExpansionProof) Error() string { return "history maintenance protection expanded" }
func (*maintenanceExpansionProof) Unwrap() error { return ErrMaintenanceChanged }

func maintenancePlanPath(root string, rec maintenanceRecord) string {
	initial := maintenancePlanName(root, rec.Job.ID)
	if !rec.Revised {
		return initial
	}
	return filepath.Join(filepath.Dir(initial), "maintenance-plan-"+rec.PlanHash+".json")
}

// ExpandMaintenance accepts only protection proof from this repository's
// rejected publication. It writes a replacement plan outside the account
// exclusion and keeps the same job, candidate and verified Git objects.
func (r *Repository) ExpandMaintenance(ctx context.Context, cause error) (MaintenanceJob, bool, error) {
	var proof *maintenanceExpansionProof
	if !errors.As(cause, &proof) || proof == nil {
		return MaintenanceJob{}, false, nil
	}
	unlock, err := r.maintenanceLock(ctx)
	if err != nil {
		return MaintenanceJob{}, true, err
	}
	defer unlock()
	rec, previous, err := r.readMaintenance()
	if err != nil {
		return MaintenanceJob{}, true, err
	}
	if r.dir != proof.root || rec.Job != proof.record || rec.PlanHash != proof.planHash ||
		rec.Job.Phase != "ready_to_verify" || len(proof.required) == 0 {
		return MaintenanceJob{}, true, ErrMaintenanceChanged
	}
	job := rec.Job
	job.SourceHead = proof.tip
	source, err := r.maintenanceSource(ctx, job)
	if err != nil {
		return MaintenanceJob{}, true, err
	}
	next, err := makeExpandedMaintenancePlan(ctx, source, previous, job, proof)
	if err != nil {
		return MaintenanceJob{}, true, err
	}
	next.Job.Storage = proof.storage
	if next.Job.ExpiredVersions == 0 {
		// Conservatively retain the active original if the expanded policy
		// cannot expire anything. Clear only the completed planning cursor.
		if err := os.Remove(filepath.Join(r.dir, maintenanceRecordName)); err != nil {
			return MaintenanceJob{}, true, err
		}
		return MaintenanceJob{Phase: "unchanged", PlannedVersions: next.Job.PlannedVersions}, true, platform.SyncDir(r.dir)
	}
	estimated, spool, err := estimateMaintenanceCandidate(ctx, next.Versions, next.VerifiedBlobs)
	if err != nil {
		return MaintenanceJob{}, true, err
	}
	extra, err := addMaintenanceBytes(estimated, spool)
	if err != nil {
		return MaintenanceJob{}, true, err
	}
	next.Job.Storage.CandidateEstimate, next.Job.Storage.SpoolEstimate = estimated, spool
	if err := r.checkMaintenanceWriteSpace(ctx, next.Job.Storage, extra); err != nil {
		return MaintenanceJob{}, true, err
	}
	raw, err := json.Marshal(next)
	if err != nil || len(raw) > 128<<20 {
		return MaintenanceJob{}, true, errors.Join(ErrLimit, err)
	}
	revised := maintenanceRecord{Schema: 1, Job: next.Job, PlanHash: maintenanceJSONHash(raw),
		Revised: true, RewindFrom: rec.Job.CandidateHead}
	if err = writePrivate(maintenancePlanPath(r.dir, revised), raw); err != nil {
		return MaintenanceJob{}, true, err
	}
	if err = r.writeMaintenance(revised); err != nil {
		return MaintenanceJob{}, true, err
	}
	return revised.Job, true, nil
}

func makeExpandedMaintenancePlan(ctx context.Context, source *Repository, previous maintenancePlan, job MaintenanceJob, proof *maintenanceExpansionProof) (maintenancePlan, error) {
	keep := maps.Clone(proof.verified)
	for _, id := range proof.required {
		if keep[id] {
			return maintenancePlan{}, ErrIntegrity
		}
		keep[id] = true
	}
	next := maintenancePlan{Profile: source.profile, Identity: source.identity, Ledger: proof.watermarks,
		VerifiedBlobs: map[string]Ref{}, PreviousCandidateHead: proof.record.CandidateHead}
	for _, v := range proof.originals {
		if err := ctx.Err(); err != nil {
			return maintenancePlan{}, err
		}
		if keep[v.ID] {
			next.Versions = append(next.Versions, v)
		}
		if proof.verified[v.ID] {
			for _, ref := range maintenanceVersionRefs(v) {
				if ref.OID == "" {
					continue
				}
				if other, found := next.VerifiedBlobs[ref.OID]; found && other != ref {
					return maintenancePlan{}, ErrIntegrity
				}
				next.VerifiedBlobs[ref.OID] = ref
			}
		}
	}
	if len(next.Versions) != len(keep) {
		return maintenancePlan{}, ErrIntegrity
	}
	job.Phase = "copying"
	job.PlannedVersions, job.ExpiredVersions = len(next.Versions), len(proof.originals)-len(next.Versions)
	job.CompletedVersions, job.CandidateHead = 0, ""
	job.TailVersions, job.TailSourceHead = 0, ""
	job.CopiedBytesInVersion = 0
	if job.ExpiredVersions == 0 {
		next.Job = job
		return next, nil
	}
	build := cloneRepository(source)
	build.gitDir = filepath.Join(source.dir, filepath.FromSlash(job.CandidateEpoch))
	if err := platform.CheckNoSymlinks(build.gitDir); err != nil {
		return maintenancePlan{}, err
	}
	head, err := build.head(ctx)
	if err != nil || head != proof.record.CandidateHead {
		return maintenancePlan{}, errors.Join(ErrIntegrity, err)
	}
	oldLedger, _ := json.Marshal(previous.Ledger)
	newLedger, _ := json.Marshal(next.Ledger)
	if bytes.Equal(oldLedger, newLedger) {
		for i, v := range previous.Versions {
			if i == len(next.Versions) || !maintenanceVersionEqual(v, next.Versions[i]) {
				break
			}
			job.CompletedVersions++
		}
	}
	if job.CompletedVersions > 0 {
		v := next.Versions[job.CompletedVersions-1]
		saved, err := build.version(ctx, v.ID)
		if err != nil || !maintenanceVersionEqual(v, saved) || !validHistoryOID(saved.Commit) || saved.Commit == head {
			return maintenancePlan{}, errors.Join(ErrIntegrity, err)
		}
		if _, err = build.git(ctx, nil, "merge-base", "--is-ancestor", saved.Commit, head); err != nil {
			return maintenancePlan{}, errors.Join(ErrIntegrity, err)
		}
		if err = verifyMaintenanceVersion(ctx, build, saved.Commit, next.Ledger, v); err != nil {
			return maintenancePlan{}, err
		}
		job.CandidateHead = saved.Commit
	}
	next.Job = job
	return next, nil
}

func withoutVerifiedMaintenanceBlobs(v Version, verified map[string]Ref) Version {
	if len(verified) == 0 {
		return v
	}
	filter := func(refs map[string]Ref) map[string]Ref {
		out := make(map[string]Ref, len(refs))
		for role, ref := range refs {
			if ref.OID == "" || verified[ref.OID] != ref {
				out[role] = ref
			}
		}
		return out
	}
	v.Bodies = filter(v.Bodies)
	v.Media = filter(v.Media)
	return v
}

func (r *Repository) rewindMaintenanceCandidate(ctx context.Context, build *Repository, rec *maintenanceRecord, head string) error {
	if head != rec.RewindFrom && head != rec.Job.CandidateHead {
		return ErrIntegrity
	}
	index := filepath.Join(filepath.Dir(build.gitDir), "index.db")
	if err := platform.CheckNoSymlinks(index); err != nil {
		return err
	}
	if info, err := os.Lstat(index); err == nil && !info.Mode().IsRegular() {
		return ErrIntegrity
	} else if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := os.Remove(index); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := platform.SyncDir(filepath.Dir(index)); err != nil {
		return err
	}
	if head == rec.RewindFrom {
		args := []string{"update-ref", "refs/heads/history", rec.Job.CandidateHead, head}
		if rec.Job.CandidateHead == "" {
			args = []string{"update-ref", "-d", "refs/heads/history", head}
		}
		if _, err := build.git(ctx, nil, args...); err != nil {
			return err
		}
	}
	next := *rec
	next.RewindFrom = ""
	if err := r.writeMaintenance(next); err != nil {
		return err
	}
	*rec = next
	return nil
}
