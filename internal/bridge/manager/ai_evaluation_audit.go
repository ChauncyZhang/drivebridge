package manager

import (
	"context"
	"os"
	"path/filepath"
	"runtime"

	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
)

type evaluationJournalOrigin struct {
	IdentitySHA256 string          `json:"identity_sha256"`
	MountID        model.MountID   `json:"mount_id"`
	RemoteID       model.RemoteID  `json:"remote_id"`
	ProfileID      model.ProfileID `json:"profile_id"`
	Platform       string          `json:"platform"`
	Arch           string          `json:"arch"`
}

func evaluationOrigin(account mountSpec) evaluationJournalOrigin {
	return evaluationJournalOrigin{account.Profile.IdentityHash, account.Mount.ID, account.Remote.ID, account.Profile.ID, runtime.GOOS, runtime.GOARCH}
}

func (o evaluationJournalOrigin) valid(header aiEvaluationHeader, target *AIEvaluationPreparation) bool {
	if !evaluationHash(o.IdentitySHA256, 32) || !validID(string(o.MountID)) || !validID(string(o.RemoteID)) || !validID(string(o.ProfileID)) ||
		o.Platform == "" || o.Arch == "" || header.AccountSHA256 != evaluationDigest([]string{string(o.MountID), string(o.RemoteID), string(o.ProfileID), o.IdentitySHA256}) {
		return false
	}
	return target == nil || (target.Target.MountID == o.MountID && target.Target.ProfileID == o.ProfileID &&
		(target.Slot.Layer != "native" || target.Slot.Platform == o.Platform))
}

type AIEvaluationAuditReport struct {
	SchemaVersion   int                      `json:"schema_version"`
	ManifestSHA256  string                   `json:"manifest_sha256"`
	SourceCommit    string                   `json:"source_commit"`
	VerifiedRuns    int                      `json:"verified_runs"`
	PendingJournals int                      `json:"pending_journals"`
	Passed          bool                     `json:"passed"`
	Audit           ai.AutonomyEvidenceAudit `json:"audit"`
}

func (m *Manager) evaluationAccount(ctx context.Context) (mountSpec, error) {
	var account mountSpec
	core, err := m.LoadConfig(ctx)
	if err != nil {
		return account, err
	}
	mountID := uniqueAIAccountMount(core)
	if mountID == "" {
		return account, ErrConfig
	}
	account, err = m.spec(ctx, mountID)
	if err != nil {
		return account, err
	}
	if !account.Remote.AccountRoot || !evaluationHash(account.Profile.IdentityHash, 32) {
		return account, model.ErrIdentityChanged
	}
	return account, nil
}

// AuditAIEvaluation recomputes trusted runtime journals against the approved
// corpus. It does not run or retry any evaluation operations.
func (m *Manager) AuditAIEvaluation(ctx context.Context, options AIEvaluationResumeOptions, additional []string) (AIEvaluationAuditReport, error) {
	out := AIEvaluationAuditReport{SchemaVersion: 1, SourceCommit: options.SourceCommit}
	manifest, manifestHash, err := loadEvaluationManifest(options.ManifestPath)
	if err != nil {
		return out, err
	}
	out.ManifestSHA256 = manifestHash
	required := ai.RequiredAutonomyRuns(manifest)
	if !evaluationHash(options.SourceCommit, 20) && !evaluationHash(options.SourceCommit, 32) {
		return out, ErrConfig
	}
	paths, err := evaluationAuditPaths(options.JournalPath, additional, len(required))
	if err != nil {
		return out, err
	}
	account, err := m.evaluationAccount(ctx)
	if err != nil {
		return out, err
	}
	header := aiEvaluationHeader{1, manifestHash, options.SourceCommit, hashConfig(m.ConfigFile()), evaluationAccountSHA256(account)}
	slots := make(map[ai.AutonomyRunSlot]bool, len(required))
	for _, run := range required {
		slots[run.Slot] = true
	}
	var evidence []ai.AutonomyRunEvidence
	used := make(map[[2]string]bool)
	claimedSlots := make(map[ai.AutonomyRunSlot]bool)
	pending := 0
	for _, path := range paths {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		pathKey := [2]string{"journal", filepath.Clean(path)}
		if used[pathKey] {
			return out, ErrInstanceChanged
		}
		used[pathKey] = true
		j, err := decodeAIEvaluationJournal(path)
		if err != nil {
			return out, err
		}
		if !evaluationAuditOrigin(j, header, account.Profile.IdentityHash) {
			return out, ErrInstanceChanged
		}
		if _, err := validateAIEvaluationJournal(j); err != nil {
			return out, err
		}
		if run, exists := evaluationJournalRun(j); exists {
			key := [2]string{"execution", run.ExecutionID}
			if !validID(run.ExecutionID) || !slots[run.Slot] || claimedSlots[run.Slot] || used[key] ||
				j.Origin != nil && run.Slot.Layer == "native" && run.Slot.Platform != j.Origin.Platform {
				return out, ErrInstanceChanged
			}
			claimedSlots[run.Slot], used[key] = true, true
		}
		if j.RunEvidence == nil {
			pending++
			continue
		}
		proof, err := evaluationFileRunEvidence(manifest, options.ManifestPath, j)
		if err != nil {
			return out, err
		}
		if proof == nil || evaluationDigest(proof) != evaluationDigest(j.RunEvidence) {
			return out, ErrInstanceChanged
		}
		readback, ok := j.FileReadback.ContentObservation()
		if !ok {
			return out, ErrInstanceChanged
		}
		keys := [][2]string{
			{"task", j.Original.TaskID}, {"cycle", j.Original.CycleID}, {"receipt", j.FileReadback.Completed.Receipt.RequestID},
			{"file", j.FileReadback.ObjectSHA256}, {"parent", j.FileReadback.ParentSHA256}, {"readback", readback.ObservationID},
		}
		for _, key := range keys {
			if key[1] == "" || used[key] {
				return out, ErrInstanceChanged
			}
			used[key] = true
		}
		evidence = append(evidence, *proof)
	}
	audit, err := ai.AuditAutonomyRuns(manifest, options.SourceCommit, evidence)
	if err != nil {
		return out, err
	}
	out.Audit, out.PendingJournals = audit, pending
	out.VerifiedRuns = audit.RequiredRuns - len(audit.Missing) - len(audit.Unproven) - len(audit.Failed)
	out.Passed = audit.Passed
	return out, nil
}

func evaluationAuditPaths(primary string, additional []string, max int) ([]string, error) {
	var paths []string
	for _, path := range append([]string{primary}, additional...) {
		if !filepath.IsAbs(path) {
			return nil, ErrConfig
		}
		if err := platform.CheckNoSymlinks(path); err != nil {
			return nil, err
		}
		info, err := os.Stat(path)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			paths = append(paths, path)
		} else {
			entries, err := os.ReadDir(path)
			if err != nil {
				return nil, err
			}
			for _, entry := range entries {
				if !entry.IsDir() && filepath.Ext(entry.Name()) == ".json" {
					paths = append(paths, filepath.Join(path, entry.Name()))
				}
			}
		}
		if len(paths) > max {
			return nil, ErrConfig
		}
	}
	return paths, nil
}

func evaluationAuditOrigin(j aiEvaluationJournal, local aiEvaluationHeader, identity string) bool {
	h := j.Header
	if h.SchemaVersion != local.SchemaVersion || h.ManifestSHA256 != local.ManifestSHA256 || h.SourceCommit != local.SourceCommit ||
		!evaluationHash(h.ConfigID, 32) {
		return false
	}
	if j.Origin == nil {
		return h == local
	}
	return j.Origin.IdentitySHA256 == identity && j.Origin.valid(h, j.Preparation)
}

func evaluationJournalRun(j aiEvaluationJournal) (AIEvaluationFilePreparation, bool) {
	if p := j.Preparation; p != nil {
		return AIEvaluationFilePreparation{Slot: p.Slot, ExecutionID: p.ExecutionID}, true
	}
	if p := j.Provision; p != nil {
		return p.Run, true
	}
	if j.RunFile != nil {
		return *j.RunFile, true
	}
	return AIEvaluationFilePreparation{}, false
}
