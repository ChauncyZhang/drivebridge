package store

import (
	"encoding/json"

	"github.com/rclone/rclone/internal/bridge/model"
)

// These two fields are the durable doc operation journal contract used by the
// original executor. Other payload values and evidence hashes are not edges.
func jobSnapshotReferences(j jobRecord) ([]model.SnapshotID, error) {
	ids := []model.SnapshotID{j.Job.BaseRemote, j.ConfirmedSnapshot}
	for _, operation := range j.Operations {
		var payload struct {
			Before model.SnapshotID `json:"before_snapshot"`
		}
		if len(operation.Payload) > 0 {
			if err := json.Unmarshal(operation.Payload, &payload); err != nil {
				return nil, err
			}
		}
		ids = append(ids, payload.Before)
	}
	for _, raw := range j.Results {
		var result struct {
			After model.SnapshotID `json:"after_snapshot"`
		}
		if err := json.Unmarshal(raw, &result); err != nil {
			return nil, err
		}
		ids = append(ids, result.After)
	}
	return ids, nil
}
