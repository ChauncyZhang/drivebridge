package history

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gofrs/flock"
	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
)

const maintenanceRecordName = "compact-job.json"

var ErrMaintenanceChanged = errors.New("history maintenance input changed")
var ErrMaintenancePolicyChanged = fmt.Errorf("retention policy changed: %w", ErrMaintenanceChanged)

type MaintenanceJob struct {
	ID                   string                          `json:"id"`
	Phase                string                          `json:"phase"`
	SourceEpoch          string                          `json:"source_epoch"`
	SourceHead           string                          `json:"source_head"`
	CandidateEpoch       string                          `json:"candidate_epoch"`
	CandidateHead        string                          `json:"candidate_head,omitempty"`
	PolicyHash           string                          `json:"policy_hash"`
	PlannedVersions      int                             `json:"planned_versions"`
	CompletedVersions    int                             `json:"completed_versions"`
	ExpiredVersions      int                             `json:"expired_versions"`
	CopiedBytesInVersion int64                           `json:"copied_bytes_in_version,omitempty"`
	TailSourceHead       string                          `json:"tail_source_head,omitempty"`
	TailVersions         int                             `json:"tail_versions,omitempty"`
	Storage              model.HistoryMaintenanceStorage `json:"storage,omitzero"`
}

type MaintenanceBudget struct {
	MaxVersions int
	MaxBytes    int64
}

type maintenancePlan struct {
	Job                   MaintenanceJob  `json:"job"`
	Profile               model.ProfileID `json:"profile"`
	Identity              string          `json:"identity"`
	Ledger                ledger          `json:"source_watermarks"`
	Versions              []Version       `json:"versions"`
	VerifiedBlobs         map[string]Ref  `json:"verified_blobs,omitempty"`
	PreviousCandidateHead string          `json:"previous_candidate_head,omitempty"`
}

type maintenanceRecord struct {
	Schema      int              `json:"schema"`
	Job         MaintenanceJob   `json:"job"`
	PlanHash    string           `json:"plan_sha256"`
	PendingHead string           `json:"pending_head,omitempty"`
	TailPending string           `json:"tail_pending,omitempty"`
	Copy        *maintenanceCopy `json:"body_copy,omitempty"`
	Revised     bool             `json:"revised,omitempty"`
	RewindFrom  string           `json:"rewind_from,omitempty"`
}

func maintenanceJSONHash(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func readMaintenanceJSON(path string, max int64, out any) ([]byte, error) {
	if err := platform.CheckNoSymlinks(path); err != nil {
		return nil, err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > max {
		return nil, ErrIntegrity
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > max || json.Unmarshal(raw, out) != nil {
		return nil, ErrIntegrity
	}
	return raw, nil
}

func (r *Repository) maintenanceLock(ctx context.Context) (func(), error) {
	if err := platform.CheckHistoryMaintenanceAdmission(ctx); err != nil {
		return nil, err
	}
	name := filepath.Join(r.dir, "compact.lock")
	if err := platform.CheckNoSymlinks(name); err != nil {
		return nil, err
	}
	lock := flock.New(name)
	ok, err := lock.TryLockContext(ctx, 10*time.Millisecond)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, context.Canceled
	}
	if err = platform.SecurePrivate(name, false); err != nil {
		_ = lock.Unlock()
		return nil, err
	}
	return func() { _ = lock.Unlock() }, nil
}

func maintenancePlanName(root, id string) string {
	return filepath.Join(root, "epochs", id, "maintenance-plan.json")
}

func validHistoryOID(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	b, err := hex.DecodeString(s)
	return err == nil && hex.EncodeToString(b) == s
}

func sameMaintenanceInput(a, b MaintenanceJob) bool {
	return a.ID == b.ID && a.SourceEpoch == b.SourceEpoch && a.SourceHead == b.SourceHead &&
		a.CandidateEpoch == b.CandidateEpoch && a.PolicyHash == b.PolicyHash &&
		a.PlannedVersions == b.PlannedVersions && a.ExpiredVersions == b.ExpiredVersions
}

func (r *Repository) readMaintenance() (maintenanceRecord, maintenancePlan, error) {
	return r.readMaintenanceAt(filepath.Join(r.dir, maintenanceRecordName), "")
}

func (r *Repository) readMaintenanceAt(recordName, alternatePlanDir string) (record maintenanceRecord, plan maintenancePlan, err error) {
	_, err = readMaintenanceJSON(recordName, 16<<10, &record)
	if err != nil {
		return
	}
	j := record.Job
	copying := j.CompletedVersions < j.PlannedVersions
	if record.Schema != 1 || !validUUID(j.ID) || !validEpoch(j.SourceEpoch) || !validHistoryOID(j.SourceHead) ||
		j.CandidateEpoch != "epochs/"+j.ID+"/history.git" || j.SourceEpoch == j.CandidateEpoch ||
		!validHash(j.PolicyHash) || !validHash(record.PlanHash) || j.PlannedVersions < 1 || j.ExpiredVersions < 1 ||
		j.CompletedVersions < 0 || j.CompletedVersions > j.PlannedVersions ||
		(j.CompletedVersions == 0 && j.CandidateHead != "") || (j.CompletedVersions != 0 && !validHistoryOID(j.CandidateHead)) ||
		(record.PendingHead != "" && (!validHistoryOID(record.PendingHead) || !copying && record.TailPending == "")) ||
		(copying && (j.Phase != "copying" || j.TailSourceHead != "" || record.TailPending != "")) ||
		(!copying && j.Phase != "catching_up" && j.Phase != "ready_to_verify") ||
		(j.Phase == "ready_to_verify" && record.TailPending != "") ||
		j.TailVersions < 0 || (j.TailVersions == 0) != (j.TailSourceHead == "") ||
		(j.TailSourceHead != "" && (!validHistoryOID(j.TailSourceHead) || j.TailSourceHead == j.SourceHead)) ||
		(record.TailPending != "" && (!validHistoryOID(record.TailPending) || record.TailPending == j.SourceHead || record.TailPending == j.TailSourceHead)) ||
		(record.RewindFrom != "" && (!record.Revised || !copying || !validHistoryOID(record.RewindFrom) ||
			record.RewindFrom == j.CandidateHead || record.Copy != nil || record.PendingHead != "")) {
		return record, plan, ErrIntegrity
	}
	planFile := maintenancePlanPath(r.dir, record)
	if alternatePlanDir != "" {
		planFile = filepath.Join(alternatePlanDir, filepath.Base(planFile))
	}
	raw, err := readMaintenanceJSON(planFile, 128<<20, &plan)
	if err != nil {
		return record, plan, err
	}
	if record.PlanHash != maintenanceJSONHash(raw) || !sameMaintenanceInput(j, plan.Job) ||
		plan.Profile != r.profile || plan.Identity != r.identity || plan.Ledger.Schema != 1 ||
		plan.Ledger.Profile != r.profile || plan.Ledger.Identity != r.identity || plan.Ledger.Sources == nil ||
		len(plan.Versions) != j.PlannedVersions ||
		(record.Revised != validHistoryOID(plan.PreviousCandidateHead)) ||
		(!record.Revised && (plan.PreviousCandidateHead != "" || len(plan.VerifiedBlobs) != 0)) ||
		(record.RewindFrom != "" && (record.RewindFrom != plan.PreviousCandidateHead ||
			j.CandidateHead != plan.Job.CandidateHead || j.CompletedVersions != plan.Job.CompletedVersions)) {
		return record, plan, ErrIntegrity
	}
	if record.Copy != nil {
		if record.PendingHead != "" || !copying && record.TailPending == "" {
			return record, plan, ErrIntegrity
		}
		if copying && !record.Copy.valid(maintenanceVersionRefs(withoutVerifiedMaintenanceBlobs(plan.Versions[j.CompletedVersions], plan.VerifiedBlobs)), j.CopiedBytesInVersion) {
			return record, plan, ErrIntegrity
		}
	} else if j.CopiedBytesInVersion != 0 {
		return record, plan, ErrIntegrity
	}
	return
}

func (r *Repository) writeMaintenance(record maintenanceRecord) error {
	raw, err := json.Marshal(record)
	if err != nil {
		return err
	}
	return writePrivate(filepath.Join(r.dir, maintenanceRecordName), raw)
}

func (r *Repository) maintenanceSource(ctx context.Context, job MaintenanceJob) (*Repository, error) {
	var source *Repository
	err := r.locked(ctx, func(ctx context.Context) error {
		catalogue, err := r.loadCatalogue()
		if err != nil {
			return err
		}
		if catalogue.Active != job.SourceEpoch {
			return ErrMaintenanceChanged
		}
		current, err := r.head(ctx)
		if err != nil {
			return err
		}
		if current == "" {
			return ErrMaintenanceChanged
		}
		if current != job.SourceHead {
			if _, err := r.git(ctx, nil, "merge-base", "--is-ancestor", job.SourceHead, current); err != nil {
				return errors.Join(ErrMaintenanceChanged, err)
			}
		}
		source = cloneRepository(r)
		return nil
	})
	return source, err
}

func normalizeMaintenancePolicy(policy RetentionPolicy) (RetentionPolicy, string, error) {
	if policy.Now.IsZero() {
		policy.Now = time.Now().UTC()
	}
	if policy.Keep == 0 {
		policy.Keep = 30 * 24 * time.Hour
	}
	if policy.MinimumVersions == 0 {
		policy.MinimumVersions = 10
	}
	if policy.MaxBytes == 0 {
		policy.MaxBytes = model.DefaultHistoryPolicy().MaxBytes
	}
	if policy.Keep < 0 || policy.MinimumVersions < 1 || policy.MaxBytes < 0 {
		return policy, "", ErrIntegrity
	}
	policyBytes, err := json.Marshal(struct {
		Keep            time.Duration
		MinimumVersions int
	}{policy.Keep, policy.MinimumVersions})
	return policy, maintenanceJSONHash(policyBytes), err
}

// ResumeMaintenance finds an unfinished job without using a new protection
// snapshot to amend the immutable planning input.
func (r *Repository) ResumeMaintenance(ctx context.Context, policy RetentionPolicy) (MaintenanceJob, error) {
	_, policyHash, err := normalizeMaintenancePolicy(policy)
	if err != nil {
		return MaintenanceJob{}, err
	}
	unlock, err := r.maintenanceLock(ctx)
	if err != nil {
		return MaintenanceJob{}, err
	}
	defer unlock()
	record, _, err := r.readMaintenance()
	if errors.Is(err, os.ErrNotExist) && record.Schema == 0 {
		return MaintenanceJob{}, nil
	}
	if err != nil {
		return MaintenanceJob{}, err
	}
	published, err := r.maintenanceAlreadyPublished(ctx, record)
	if err != nil || published {
		return MaintenanceJob{}, err
	}
	if record.Job.PolicyHash != policyHash {
		return MaintenanceJob{}, ErrMaintenancePolicyChanged
	}
	return record.Job, nil
}

// StartMaintenance persists the original retention plan before building a
// disconnected candidate. Reopening returns the same durable job.
func (r *Repository) StartMaintenance(ctx context.Context, policy RetentionPolicy) (MaintenanceJob, error) {
	policy, policyHash, err := normalizeMaintenancePolicy(policy)
	if err != nil {
		return MaintenanceJob{}, err
	}
	unlock, err := r.maintenanceLock(ctx)
	if err != nil {
		return MaintenanceJob{}, err
	}
	defer unlock()
	record, _, err := r.readMaintenance()
	if err == nil {
		published, checkErr := r.maintenanceAlreadyPublished(ctx, record)
		if checkErr != nil {
			return MaintenanceJob{}, checkErr
		}
		if published {
			if err := r.clearMaintenanceRecord(); err != nil {
				return MaintenanceJob{}, err
			}
		} else {
			if _, err := r.maintenanceSource(ctx, record.Job); err != nil {
				return MaintenanceJob{}, err
			}
			if record.Job.PolicyHash == policyHash {
				return record.Job, nil
			}
			// Invalidate an incompatible plan before allocating for its
			// replacement so low-space recovery can reclaim its work.
			if err := r.recordAbandonedMaintenance(ctx, record); err != nil {
				return MaintenanceJob{}, err
			}
			if err := r.clearMaintenanceRecord(); err != nil {
				return MaintenanceJob{}, err
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) || record.Schema != 0 {
		return MaintenanceJob{}, err
	}

	plan := maintenancePlan{Profile: r.profile, Identity: r.identity}
	var catalogueAtPlan catalogue
	var allAtPlan []Version
	err = r.locked(ctx, func(ctx context.Context) error {
		if err := r.syncIndex(ctx); err != nil {
			return err
		}
		catalogue, err := r.loadCatalogue()
		if err != nil {
			return err
		}
		catalogueAtPlan = catalogue
		head, err := r.head(ctx)
		if err != nil || head == "" {
			return err
		}
		all, err := r.allVersions(ctx)
		if err != nil {
			return err
		}
		allAtPlan = all
		pins, err := r.readPins()
		if err != nil {
			return err
		}
		leases, err := r.activeLeases(all)
		if err != nil {
			return err
		}
		plan.Versions = retainVersions(all, policy, pins, leases)
		if len(plan.Versions) == len(all) {
			plan.Job.PlannedVersions = len(all)
			return nil
		}
		plan.Ledger, err = r.loadLedger(ctx, head)
		if err != nil {
			return err
		}
		id := uuid.NewString()
		plan.Job = MaintenanceJob{ID: id, Phase: "copying", SourceEpoch: catalogue.Active, SourceHead: head,
			CandidateEpoch: "epochs/" + id + "/history.git", PolicyHash: policyHash, PlannedVersions: len(plan.Versions),
			ExpiredVersions: len(all) - len(plan.Versions)}
		return nil
	})
	if err != nil {
		return MaintenanceJob{}, err
	}
	plan.Job.Storage, err = r.measureMaintenancePlan(ctx, catalogueAtPlan, allAtPlan, plan.Versions, policy, plan.Job.ID != "")
	if err != nil {
		return MaintenanceJob{}, err
	}
	if plan.Job.ID == "" {
		plan.Job.Phase = "unchanged"
		return plan.Job, nil
	}
	candidate := &Repository{dir: r.dir, gitDir: filepath.Join(r.dir, filepath.FromSlash(plan.Job.CandidateEpoch)),
		executable: r.executable, profile: r.profile, identity: r.identity, protectionDomain: r.protectionDomain, availableSpace: r.availableSpace}
	if err = platform.EnsurePrivateDir(filepath.Dir(candidate.gitDir)); err != nil {
		return MaintenanceJob{}, err
	}
	if _, err = candidate.git(ctx, nil, "init", "--bare", "--initial-branch=history"); err != nil {
		return MaintenanceJob{}, err
	}
	raw, err := json.Marshal(plan)
	if err != nil || len(raw) > 128<<20 {
		return MaintenanceJob{}, errors.Join(ErrLimit, err)
	}
	if err = writePrivate(maintenancePlanName(r.dir, plan.Job.ID), raw); err != nil {
		return MaintenanceJob{}, err
	}
	record = maintenanceRecord{Schema: 1, Job: plan.Job, PlanHash: maintenanceJSONHash(raw)}
	return record.Job, r.writeMaintenance(record)
}

func (r *Repository) clearMaintenanceRecord() error {
	if err := os.Remove(filepath.Join(r.dir, maintenanceRecordName)); err != nil {
		return err
	}
	return platform.SyncDir(r.dir)
}

// Remember the exact verified private candidate before changing the durable
// job pointer. The candidate and its plan remain intact, separate from any
// active or retired history. Cleanup can review this record after a restart.
func (r *Repository) recordAbandonedMaintenance(ctx context.Context, old maintenanceRecord) error {
	return r.locked(ctx, func(ctx context.Context) error {
		current, err := r.loadCatalogue()
		if err != nil {
			return err
		}
		if current.Active != old.Job.SourceEpoch {
			return ErrMaintenanceChanged
		}
		for _, previous := range current.Previous {
			if previous.Git == old.Job.CandidateEpoch {
				return ErrIntegrity
			}
		}
		raw, err := json.Marshal(old)
		if err != nil {
			return err
		}
		name := filepath.Join(r.dir, "epochs", old.Job.ID, "abandoned-job.json")
		if err := platform.CheckNoSymlinks(name); err != nil {
			return err
		}
		return writePrivate(name, raw)
	})
}

// StepMaintenance advances the disconnected Git history through bounded copy
// work. A separate catch-up and protection check owns publication.
func (r *Repository) StepMaintenance(ctx context.Context, job MaintenanceJob, budget MaintenanceBudget) (MaintenanceJob, error) {
	if err := ctx.Err(); err != nil {
		return MaintenanceJob{}, err
	}
	if budget.MaxVersions < 1 || budget.MaxBytes < 1 {
		return MaintenanceJob{}, ErrLimit
	}
	unlock, err := r.maintenanceLock(ctx)
	if err != nil {
		return MaintenanceJob{}, err
	}
	defer unlock()
	record, plan, err := r.readMaintenance()
	if err != nil {
		return MaintenanceJob{}, err
	}
	if !sameMaintenanceInput(record.Job, job) {
		return MaintenanceJob{}, ErrMaintenanceChanged
	}
	if err := r.checkMaintenanceBatchSpace(ctx, record, budget); err != nil {
		return record.Job, err
	}
	source, err := r.maintenanceSource(ctx, job)
	if err != nil {
		return record.Job, err
	}
	build := cloneRepository(source)
	build.gitDir = filepath.Join(r.dir, filepath.FromSlash(job.CandidateEpoch))
	if err = platform.CheckNoSymlinks(build.gitDir); err != nil {
		return record.Job, err
	}
	head, err := build.head(ctx)
	if err != nil {
		return record.Job, errors.Join(ErrIntegrity, err)
	}
	if record.RewindFrom != "" {
		if err := r.rewindMaintenanceCandidate(ctx, build, &record, head); err != nil {
			return record.Job, err
		}
		head = record.Job.CandidateHead
	}
	if head != record.Job.CandidateHead && (record.PendingHead == "" || head != record.PendingHead) {
		return record.Job, ErrIntegrity
	}
	if record.Job.TailSourceHead != "" {
		last, cursor, err := readMaintenanceTailEvent(ctx, source, record.Job.TailSourceHead)
		if err != nil {
			return record.Job, err
		}
		if cursor.Order <= plan.Ledger.Order || cursor.Order-plan.Ledger.Order != uint64(record.Job.TailVersions) {
			return record.Job, ErrIntegrity
		}
		if err := verifyMaintenanceVersion(ctx, build, record.Job.CandidateHead, cursor, last); err != nil {
			return record.Job, err
		}
	} else if idx := record.Job.CompletedVersions - 1; idx >= 0 {
		if err = verifyMaintenanceVersion(ctx, build, record.Job.CandidateHead, plan.Ledger, plan.Versions[idx]); err != nil {
			return record.Job, err
		}
	}
	if record.Job.CompletedVersions == record.Job.PlannedVersions {
		err = r.stepMaintenanceTail(ctx, source, build, &record, head, budget.MaxBytes, plan.VerifiedBlobs)
		return record.Job, err
	}
	if record.PendingHead != "" {
		if err = r.finishMaintenanceRef(ctx, build, &record, head, plan.Ledger, plan.Versions[record.Job.CompletedVersions]); err != nil {
			return record.Job, err
		}
		return record.Job, nil
	}
	for n := 0; n < budget.MaxVersions && record.Job.CompletedVersions < record.Job.PlannedVersions; n++ {
		v := plan.Versions[record.Job.CompletedVersions]
		size, done, err := r.copyMaintenanceVersionBounded(ctx, source, build, &record, withoutVerifiedMaintenanceBlobs(v, plan.VerifiedBlobs), budget.MaxBytes)
		if err != nil || !done {
			return record.Job, err
		}
		if err := r.commitMaintenanceVersion(ctx, build, &record, plan.Ledger, v); err != nil {
			return record.Job, err
		}
		budget.MaxBytes -= size
	}
	return record.Job, nil
}

func (r *Repository) copyMaintenanceVersionBounded(ctx context.Context, source, build *Repository, record *maintenanceRecord, v Version, budget int64) (int64, bool, error) {
	if size, ok := maintenanceVersionBytes(v, min(budget, maintenanceChunkBytes)); record.Copy == nil && ok {
		err := build.importVersion(ctx, source, v)
		return size, err == nil, err
	}
	return r.copyMaintenanceVersion(ctx, build, source, record, v, budget)
}

func (r *Repository) commitMaintenanceVersion(ctx context.Context, build *Repository, record *maintenanceRecord, l ledger, v Version) error {
	pending, err := build.makeVersionCommit(ctx, record.Job.CandidateHead, l, v)
	if err != nil {
		return err
	}
	next := *record
	next.PendingHead = pending
	next.Copy = nil
	next.Job.CopiedBytesInVersion = 0
	if err := r.writeMaintenance(next); err != nil {
		return err
	}
	*record = next
	return r.finishMaintenanceRef(ctx, build, record, record.Job.CandidateHead, l, v)
}

func maintenanceVersionBytes(v Version, budget int64) (int64, bool) {
	bytes := int64(0)
	seen := map[Ref]bool{}
	for _, refs := range []map[string]Ref{v.Bodies, v.Media} {
		for _, ref := range refs {
			if seen[ref] {
				continue
			}
			if ref.Size < 0 || ref.Size > budget-bytes {
				return 0, false
			}
			seen[ref] = true
			bytes += ref.Size
		}
	}
	return bytes, true
}

func verifyMaintenanceVersion(ctx context.Context, build *Repository, oid string, l ledger, v Version) error {
	v.Commit = ""
	v.Pinned = false
	items := []struct {
		path  string
		value any
	}{
		{"last-event.json", v},
		{"source-watermarks.json", l},
	}
	for _, item := range items {
		want, err := json.Marshal(item.value)
		if err != nil {
			return err
		}
		actual, err := build.git(ctx, nil, "cat-file", "blob", oid+":"+item.path)
		if err != nil {
			return errors.Join(ErrIntegrity, err)
		}
		if !bytes.Equal(actual, want) {
			return ErrIntegrity
		}
	}
	return nil
}

func (r *Repository) finishMaintenanceRef(ctx context.Context, build *Repository, rec *maintenanceRecord, head string, l ledger, v Version) error {
	parents, err := build.git(ctx, nil, "rev-list", "--max-count=1", "--parents", rec.PendingHead)
	if err != nil {
		return errors.Join(ErrIntegrity, err)
	}
	want := rec.PendingHead
	if rec.Job.CandidateHead != "" {
		want += " " + rec.Job.CandidateHead
	}
	if strings.TrimSpace(string(parents)) != want {
		return ErrIntegrity
	}
	if err := verifyMaintenanceVersion(ctx, build, rec.PendingHead, l, v); err != nil {
		return err
	}
	if head != rec.PendingHead {
		if _, err := build.git(ctx, nil, "update-ref", "refs/heads/history", rec.PendingHead, head); err != nil {
			return err
		}
	}
	next := *rec
	next.Job.CandidateHead, next.PendingHead = rec.PendingHead, ""
	if rec.TailPending == "" {
		next.Job.CompletedVersions++
	} else {
		next.Job.TailSourceHead, next.TailPending = rec.TailPending, ""
		next.Job.TailVersions++
	}
	if next.Job.CompletedVersions == next.Job.PlannedVersions {
		next.Job.Phase = "catching_up"
	}
	if err := r.writeMaintenance(next); err != nil {
		return err
	}
	*rec = next
	return nil
}
