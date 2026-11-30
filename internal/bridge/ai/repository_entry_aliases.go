package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"time"

	bolt "go.etcd.io/bbolt"
)

const originalEntryAliasesBucket = "original_entry_quota_aliases"
const providerEntryPrefix = "provider:"

type originalEntryQuotaAlias struct {
	Binding  string `json:"binding"`
	Entry    string `json:"entry"`
	MountKey string `json:"mount_entry_key"`
}

func originalEntryQuotaKeys(t Task) originalEntryQuotaAlias {
	return originalEntryQuotaAlias{Binding: t.TargetBinding, Entry: string(t.Target.EntryID),
		MountKey: hashJSON([]any{t.Target.MountID, t.Target.EntryID})}
}

func (r *Repository) recordOriginalEntryQuotaAliasTx(tx *bolt.Tx, t Task, resource string) error {
	if r.protection == nil || r.protection.chargeFence == nil || resource == "" || t.Target.EntryID == "" {
		return nil
	}
	aliases := tx.Bucket([]byte(originalEntryAliasesBucket))
	if aliases == nil || !repositoryHash(resource) || !repositoryHash(t.TargetBinding) {
		return ErrEvidenceIntegrity
	}
	providers, err := aliases.CreateBucketIfNotExists([]byte(providerEntryPrefix + resource))
	if err != nil {
		return err
	}
	record, err := json.Marshal(originalEntryQuotaKeys(t))
	if err != nil {
		return err
	}
	if prior := providers.Get([]byte(t.ID)); prior != nil {
		if !bytes.Equal(prior, record) {
			return ErrEvidenceIntegrity
		}
		return nil
	}
	return providers.Put([]byte(t.ID), record)
}

// ReconcileBoundEntryQuotaAliases indexes proof persisted by a previous
// compatible writer. It does not create or extend a rolling reservation.
func (r *Repository) ReconcileBoundEntryQuotaAliases(ctx context.Context, id string, revision uint64) error {
	if r.protection == nil || r.protection.chargeFence == nil {
		return nil
	}
	checked, err := r.Task(ctx, id)
	if err != nil {
		return err
	}
	if checked.Revision != revision || checked.targetBinding == nil {
		return ErrTaskChanged
	}
	return r.update(ctx, func(tx *bolt.Tx) error {
		var current Task
		if err := aiGet(tx, "tasks", id, &current); err != nil {
			return err
		}
		if current.Revision != revision || current.TargetBinding != checked.TargetBinding {
			return ErrTaskChanged
		}
		return r.recordOriginalEntryQuotaAliasTx(tx, current, checked.targetBinding.Proof.ResourceHash)
	})
}

func originalEntryCycleCounterTx(ctx context.Context, tx *bolt.Tx, key string) (out RepositoryEntryCycles, err error) {
	budgets := tx.Bucket([]byte("budgets"))
	read := func(key string) error {
		if budgets == nil {
			return nil
		}
		physical := []byte("entry-cycles:" + key)
		if budgets.Bucket(physical) != nil {
			return ErrEvidenceIntegrity
		}
		raw := budgets.Get(physical)
		if raw == nil {
			return nil
		}
		counts, err := decodeEntryCycles(raw)
		if err != nil {
			return err
		}
		if out.Reservations == nil {
			out.Reservations = map[string]time.Time{}
		}
		for cycle, at := range counts {
			if at.After(out.Reservations[cycle]) {
				out.Reservations[cycle] = at.UTC()
			}
		}
		return nil
	}
	if err = read(key); err != nil {
		return out, err
	}
	if strings.HasPrefix(key, providerEntryPrefix) {
		if aliases := tx.Bucket([]byte(originalEntryAliasesBucket)); aliases != nil {
			if provider := aliases.Bucket([]byte(key)); provider != nil {
				seen := map[string]bool{key: true}
				err = provider.ForEach(func(id, raw []byte) error {
					if err := ctx.Err(); err != nil {
						return err
					}
					var alias originalEntryQuotaAlias
					var task Task
					if json.Unmarshal(raw, &alias) != nil || aiGet(tx, "tasks", string(id), &task) != nil ||
						task.ID != string(id) || !repositoryHash(task.TargetBinding) || alias != originalEntryQuotaKeys(task) ||
						alias.Entry == "" || alias.MountKey == "" {
						return ErrEvidenceIntegrity
					}
					for _, alias := range []string{alias.Entry, alias.MountKey} {
						if !seen[alias] {
							if err := read(alias); err != nil {
								return err
							}
							seen[alias] = true
						}
					}
					return nil
				})
				if err != nil {
					return RepositoryEntryCycles{}, err
				}
			}
		}
	}
	if out.Reservations != nil {
		out.CounterSHA256 = hashJSON(out.Reservations)
	}
	return out, nil
}
