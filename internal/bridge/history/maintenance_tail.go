package history

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	bolt "go.etcd.io/bbolt"
)

func readMaintenanceTailEvent(ctx context.Context, source *Repository, commit string) (Version, ledger, error) {
	var v Version
	raw, err := source.git(ctx, nil, "cat-file", "blob", commit+":last-event.json")
	if err != nil {
		return v, ledger{}, errors.Join(ErrIntegrity, err)
	}
	if json.Unmarshal(raw, &v) != nil || !validVersion(v.ID) || v.Event.ProfileID != source.profile ||
		v.Event.IdentityHash != source.identity || v.Commit != "" {
		return v, ledger{}, ErrIntegrity
	}
	l, err := source.loadLedger(ctx, commit)
	if err != nil {
		return v, l, err
	}
	if v.Order == 0 || l.Order != v.Order || v.Event.Sequence == 0 || l.Sources[v.Event.Source] != v.Event.Sequence {
		return v, l, ErrIntegrity
	}
	v.Commit = commit
	return v, l, nil
}

func (r *Repository) nextMaintenanceTail(ctx context.Context, source *Repository, sourceEpoch, previous string) (Version, ledger, error) {
	base, err := source.loadLedger(ctx, previous)
	if err != nil {
		return Version{}, ledger{}, err
	}
	var tip, next string
	err = r.locked(ctx, func(ctx context.Context) error {
		catalogue, err := r.loadCatalogue()
		if err != nil {
			return err
		}
		if catalogue.Active != sourceEpoch || r.gitDir != source.gitDir {
			return ErrMaintenanceChanged
		}
		tip, err = r.head(ctx)
		if err != nil || tip == previous {
			return err
		}
		if tip == "" || base.Order == ^uint64(0) {
			return ErrIntegrity
		}
		if err = r.syncIndex(ctx); err != nil {
			return err
		}
		return r.index(func(tx *bolt.Tx) error {
			id := tx.Bucket([]byte("order")).Get([]byte(fmt.Sprintf("%020d", base.Order+1)))
			if len(id) == 0 {
				return ErrIntegrity
			}
			var indexed Version
			if raw := tx.Bucket([]byte("versions")).Get(id); json.Unmarshal(raw, &indexed) != nil ||
				indexed.ID != string(id) || !validHistoryOID(indexed.Commit) {
				return ErrIntegrity
			}
			next = indexed.Commit
			return nil
		})
	})
	if err != nil || next == "" {
		return Version{}, ledger{}, err
	}
	// Index order gives the next candidate in bounded time. Use Git itself
	// to prove its source ancestry and read the actual event and watermarks.
	parents, err := source.git(ctx, nil, "rev-list", "--max-count=1", "--parents", next)
	if err != nil || strings.TrimSpace(string(parents)) != next+" "+previous {
		return Version{}, ledger{}, errors.Join(ErrIntegrity, err)
	}
	if next != tip {
		if _, err := source.git(ctx, nil, "merge-base", "--is-ancestor", next, tip); err != nil {
			return Version{}, ledger{}, errors.Join(ErrIntegrity, err)
		}
	}
	v, l, err := readMaintenanceTailEvent(ctx, source, next)
	if err != nil {
		return v, l, err
	}
	if v.Order != base.Order+1 {
		return v, l, ErrIntegrity
	}
	return v, l, nil
}

func (r *Repository) stepMaintenanceTail(ctx context.Context, source, build *Repository, record *maintenanceRecord, head string, budget int64, reused map[string]Ref) error {
	previous := record.Job.SourceHead
	if record.Job.TailSourceHead != "" {
		previous = record.Job.TailSourceHead
	}
	v, l, err := r.nextMaintenanceTail(ctx, source, record.Job.SourceEpoch, previous)
	if err != nil {
		return err
	}
	if record.TailPending != "" && record.TailPending != v.Commit {
		return ErrIntegrity
	}
	if v.Commit == "" {
		if record.Job.Phase == "ready_to_verify" {
			return nil
		}
		next := *record
		next.Job.Phase = "ready_to_verify"
		if err := r.writeMaintenance(next); err != nil {
			return err
		}
		*record = next
		return nil
	}
	copyVersion := withoutVerifiedMaintenanceBlobs(v, reused)
	if record.Copy != nil && !record.Copy.valid(maintenanceVersionRefs(copyVersion), record.Job.CopiedBytesInVersion) {
		return ErrIntegrity
	}
	if record.PendingHead != "" {
		return r.finishMaintenanceRef(ctx, build, record, head, l, v)
	}
	if record.TailPending == "" {
		next := *record
		next.TailPending = v.Commit
		next.Job.Phase = "catching_up"
		if err := r.writeMaintenance(next); err != nil {
			return err
		}
		*record = next
	}
	_, done, err := r.copyMaintenanceVersionBounded(ctx, source, build, record, copyVersion, budget)
	if err != nil || !done {
		return err
	}
	return r.commitMaintenanceVersion(ctx, build, record, l, v)
}
