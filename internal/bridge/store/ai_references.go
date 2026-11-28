package store

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

// References come from schema-owned fields, never from arbitrary hashes in
// prompts, evidence digests or operation payloads. Artifact ownership preserves
// bytes; it does not preserve every historical version using the same codec.
type aiReferences struct {
	blobs      map[model.BlobID]bool
	needed     map[model.EntryID]map[model.BlobID]bool
	snapshots  map[model.SnapshotID]model.EntryID
	jobs       map[model.JobID]bool
	namespaces map[string]bool
	requests   map[string]bool
}

func aiInventoryTx(tx *bolt.Tx) (bool, error) {
	meta := tx.Bucket([]byte("meta"))
	if meta == nil {
		return false, ErrIntegrity
	}
	version := string(meta.Get([]byte("schema_version")))
	legacy := version == "1" || version == "2" || version == "3" || version == "4"
	if !legacy && version != "5" && version != "6" {
		return false, ErrIntegrity
	}
	absent := 0
	names := []string{"ai_pins", "ai_validations", "ai_receipts", "ai_recovery_receipts", "ai_rules"}
	for _, name := range names {
		if tx.Bucket([]byte(name)) == nil {
			absent++
		}
	}
	if absent == len(names) && legacy {
		return false, nil
	}
	if absent != 0 {
		return false, ErrIntegrity
	}
	for _, name := range []string{"jobs", "snapshots", "namespace", "recovery"} {
		if tx.Bucket([]byte(name)) == nil {
			return false, ErrIntegrity
		}
	}
	return true, nil
}

func aiReferencesTx(tx *bolt.Tx) (refs aiReferences, err error) {
	refs = aiReferences{
		blobs: map[model.BlobID]bool{}, needed: map[model.EntryID]map[model.BlobID]bool{},
		snapshots: map[model.SnapshotID]model.EntryID{}, jobs: map[model.JobID]bool{},
		namespaces: map[string]bool{}, requests: map[string]bool{},
	}
	present, err := aiInventoryTx(tx)
	if err != nil || !present {
		return refs, err
	}
	defer func() {
		if err != nil {
			err = errors.Join(ErrIntegrity, err)
		}
	}()
	blob := func(entry model.EntryID, id model.BlobID) error {
		if id == "" {
			return nil
		}
		if !blobName.MatchString(string(id)) {
			return ErrIntegrity
		}
		refs.blobs[id] = true
		if entry != "" {
			if refs.needed[entry] == nil {
				refs.needed[entry] = map[model.BlobID]bool{}
			}
			refs.needed[entry][id] = true
		}
		return nil
	}
	bundle := func(ref model.AIBundleRef) error {
		if ref == (model.AIBundleRef{}) {
			return nil
		}
		if !validBundle(ref) {
			return ErrIntegrity
		}
		return blob("", model.BlobID(ref.ID))
	}
	snapshot := func(entry model.EntryID, id model.SnapshotID) {
		if id != "" {
			refs.snapshots[id] = entry
		}
	}
	expected := func(v model.AIExpected) error {
		if v.Target.JobID != "" {
			refs.jobs[v.Target.JobID] = true
		}
		if v.Target.NamespaceID != "" {
			refs.namespaces[v.Target.NamespaceID] = true
		}
		if err := bundle(v.Bundle); err != nil {
			return err
		}
		return blob(v.Target.EntryID, model.BlobID(v.DraftHash))
	}
	entry := func(en model.Entry) error {
		for _, b := range []model.BlobID{en.Local, en.Visible, en.LocalCheckpoint, en.Desired} {
			if err := blob(en.ID, b); err != nil {
				return err
			}
		}
		snapshot(en.ID, en.RemoteCheckpoint)
		return nil
	}
	receipt := func(r model.AIApplyReceipt) error {
		refs.requests[r.RequestID] = true
		refs.jobs[r.JobID] = true
		if r.OriginalRequestID != "" {
			refs.requests[r.OriginalRequestID] = true
		}
		var v model.AIValidation
		if err := get(tx, "ai_validations", r.ValidationID, &v); err != nil {
			return err
		}
		return expected(v.Expected)
	}
	evidence := func(e model.AILearningEvidence) error {
		if e.Repair != nil {
			snapshot(e.Repair.Receipt.EntryID, e.Repair.FinalSnapshot)
			if err := receipt(e.Repair.Receipt); err != nil {
				return err
			}
		}
		if e.Recovery != nil {
			return expected(e.Recovery.Expected)
		}
		return nil
	}
	for _, scan := range []func() error{
		func() error {
			return each[model.AIBundleRef](tx, "ai_pins", func(ref model.AIBundleRef) error {
				if !validBundle(ref) {
					return ErrIntegrity
				}
				return bundle(ref)
			})
		},
		func() error {
			return each[model.AIValidation](tx, "ai_validations", func(v model.AIValidation) error {
				if err := expected(v.Expected); err != nil {
					return err
				}
				if err := blob(v.Expected.Target.EntryID, v.Desired); err != nil {
					return err
				}
				return blob(v.Expected.Target.EntryID, v.Converted)
			})
		},
		func() error { return each[model.AIApplyReceipt](tx, "ai_receipts", receipt) },
		func() error {
			return each[aiRecoveryRecord](tx, "ai_recovery_receipts", func(r aiRecoveryRecord) error {
				if err := expected(r.Request.Expected); err != nil {
					return err
				}
				snapshot(r.Request.Expected.Target.EntryID, r.ObservationSnapshot)
				if r.Completed != nil {
					return expected(r.Completed.Expected)
				}
				return nil
			})
		},
		func() error {
			return each[model.AIRuleRecord](tx, "ai_rules", func(r model.AIRuleRecord) error {
				if err := bundle(r.Bundle); err != nil {
					return err
				}
				if err := evidence(r.Evidence); err != nil {
					return err
				}
				for _, e := range r.Supporting {
					if err := evidence(e); err != nil {
						return err
					}
				}
				return nil // Quarantined rules still own their compensation evidence.
			})
		},
		func() error {
			c := tx.Bucket([]byte("meta")).Cursor()
			for k, raw := c.Seek([]byte("ai_trace:")); k != nil && strings.HasPrefix(string(k), "ai_trace:"); k, raw = c.Next() {
				var trace model.AIHistoryTrace
				if err := json.Unmarshal(raw, &trace); err != nil {
					return err
				}
				refs.requests[trace.RequestID] = true
				refs.jobs[trace.JobID] = true
				// Trace keys contain the entry and generation, but use the original
				// typed job below to associate semantic bodies with their owner.
				if err := blob("", trace.Original); err != nil {
					return err
				}
				if err := blob("", trace.Candidate); err != nil {
					return err
				}
				if err := bundle(trace.Bundle); err != nil {
					return err
				}
			}
			for k, raw := c.Seek([]byte(ruleRetryPrefix)); k != nil && strings.HasPrefix(string(k), ruleRetryPrefix); k, raw = c.Next() {
				var r model.AIRuleRetryRecord
				if err := json.Unmarshal(raw, &r); err != nil {
					return err
				}
				if !r.Accepted {
					continue
				}
				// Before this protection protocol, completed rule jobs could be
				// pruned after recording their independent final snapshot. Keep
				// that supported representation; pending work still needs its job.
				_, jobErr := jobTx(tx, r.Candidate.JobID)
				if r.FinalSnapshot == "" || jobErr == nil {
					refs.jobs[r.Candidate.JobID] = true
				} else if !errors.Is(jobErr, ErrNotFound) {
					return jobErr
				}
				snapshot(r.Candidate.EntryID, r.FinalSnapshot)
				if err := blob(r.Candidate.EntryID, r.Candidate.Local); err != nil {
					return err
				}
				for _, ref := range []model.AIBundleRef{r.Candidate.From, r.Candidate.To} {
					if err := bundle(ref); err != nil {
						return err
					}
				}
			}
			return nil
		},
	} {
		if err = scan(); err != nil {
			return refs, err
		}
	}
	for request := range refs.requests {
		var r recoveryRecord
		if err = get(tx, "recovery", "ai:"+request, &r); err != nil {
			return refs, err
		}
		for _, en := range r.Entries {
			if err = entry(en); err != nil {
				return refs, err
			}
		}
		if len(r.Entries) == 1 {
			snapshot(r.Entries[0].ID, r.SnapshotID)
		}
	}
	for id := range refs.jobs {
		var j jobRecord
		if j, err = jobTx(tx, id); err != nil {
			return refs, err
		}
		for _, b := range []model.BlobID{j.Job.Local, j.Job.BaseLocal, j.Job.Plan, j.Desired} {
			if err = blob(j.Job.EntryID, b); err != nil {
				return refs, err
			}
		}
		if err = bundle(j.Job.Bundle); err != nil {
			return refs, err
		}
		var snapshots []model.SnapshotID
		if snapshots, err = jobSnapshotReferences(j); err != nil {
			return refs, err
		}
		for _, id := range snapshots {
			snapshot(j.Job.EntryID, id)
		}
	}
	for id := range refs.namespaces {
		var n namespaceRecord
		if err = get(tx, "namespace", id, &n); err != nil {
			return refs, err
		}
		for _, en := range n.Before {
			if err = entry(en); err != nil {
				return refs, err
			}
		}
		for _, b := range []model.BlobID{n.Op.Input, n.Op.Previous} {
			if err = blob(n.Op.SrcID, b); err != nil {
				return refs, err
			}
		}
	}
	for id, owner := range refs.snapshots {
		var r snapshotRecord
		if err = get(tx, "snapshots", string(id), &r); err != nil {
			return refs, err
		}
		sn := r.Snapshot
		if sn.ID != id {
			return refs, ErrIntegrity
		}
		if err = bundle(sn.Bundle); err != nil {
			return refs, err
		}
		sn.Bundle = model.AIBundleRef{}
		for _, b := range sn.Blobs() {
			if err = blob(owner, b); err != nil {
				return refs, err
			}
		}
	}
	return refs, nil
}
