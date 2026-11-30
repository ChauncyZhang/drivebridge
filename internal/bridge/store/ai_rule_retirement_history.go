package store

import (
	"cmp"
	"context"
	"errors"
	"slices"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

const retiredRuleVersionsKey = "ai_retired_rule_history_versions"

type ruleHistoryReferences struct {
	snapshots map[model.HistorySnapshotReference]bool
	artifacts map[model.HistoryArtifactReference]bool
}

func (s *Store) ruleRetirementReferences(ctx context.Context, tx *bolt.Tx, source string) (ruleHistoryReferences, error) {
	rules, err := s.confirmedAIRuleResolutionsTx(ctx, tx)
	if err != nil || len(rules) == 0 {
		return ruleHistoryReferences{}, err
	}
	refs := ruleHistoryReferences{snapshots: map[model.HistorySnapshotReference]bool{}, artifacts: map[model.HistoryArtifactReference]bool{}}
	for _, rule := range rules {
		c := rule.Candidate
		refs.snapshots[model.HistorySnapshotReference{MountID: c.MountID, EntryID: c.EntryID, SnapshotID: rule.FinalSnapshot, Source: source}] = true
		for _, ref := range rule.HistoryArtifacts(source) {
			refs.artifacts[ref] = true
		}
	}
	return refs, nil
}

func recordRuleRetirementVersions(tx *bolt.Tx, events []model.HistoryEvent, refs ruleHistoryReferences, create bool) error {
	if len(refs.snapshots) == 0 {
		return nil
	}
	foundSnapshots := map[model.HistorySnapshotReference]bool{}
	foundArtifacts := map[model.HistoryArtifactReference]bool{}
	var selected []model.HistoryEvent
	for _, event := range events {
		keep := false
		for _, snapshot := range []*model.Snapshot{event.RemoteSnapshot, event.LocalSnapshot, event.ConflictRemoteSnapshot} {
			if snapshot == nil {
				continue
			}
			key := model.HistorySnapshotReference{MountID: event.MountID, EntryID: event.Entry.ID, SnapshotID: snapshot.ID, Source: event.Source}
			if refs.snapshots[key] && !foundSnapshots[key] {
				foundSnapshots[key], keep = true, true
			}
		}
		for role, id := range event.Bodies {
			key := model.HistoryArtifactReference{MountID: event.MountID, EntryID: event.Entry.ID, BlobID: id, Role: role, Source: event.Source}
			if refs.artifacts[key] && !foundArtifacts[key] {
				foundArtifacts[key], keep = true, true
			}
		}
		if keep {
			selected = append(selected, event)
		}
	}
	if len(foundSnapshots) != len(refs.snapshots) || len(foundArtifacts) != len(refs.artifacts) {
		return ErrIntegrity
	}
	slices.SortFunc(selected, func(a, b model.HistoryEvent) int { return cmp.Compare(a.Sequence, b.Sequence) })
	ids := make([]string, 0, len(selected))
	for _, event := range selected {
		ids = append(ids, event.ID)
	}
	if create {
		return put(tx, "meta", retiredRuleVersionsKey, ids)
	}
	var recorded []string
	if err := get(tx, "meta", retiredRuleVersionsKey, &recorded); err != nil || !slices.Equal(ids, recorded) {
		return errors.Join(ErrIntegrity, err)
	}
	return nil
}
