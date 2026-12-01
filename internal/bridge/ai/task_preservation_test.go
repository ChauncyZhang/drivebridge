package ai

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

func TestTaskMutationPreservesOpaqueOriginalMetadata(t *testing.T) {
	for _, operation := range []string{"save", "cancel"} {
		t.Run(operation, func(t *testing.T) {
			ctx := context.Background()
			r, err := OpenRepository(pipelineDir(t))
			require.NoError(t, err)
			defer r.Close()
			task, err := r.Enqueue(ctx, model.AITarget{MountID: "original-mount", EntryID: "original-entry"}, "original", "input")
			require.NoError(t, err)
			require.NoError(t, r.db.Update(func(tx *bolt.Tx) error {
				var fields map[string]json.RawMessage
				require.NoError(t, json.Unmarshal(tx.Bucket([]byte("tasks")).Get([]byte(task.ID)), &fields))
				fields["opaque_original"] = json.RawMessage(`{"exact_integer":9007199254740993,"receipt":"original-unknown-metadata"}`)
				raw, err := json.Marshal(fields)
				if err != nil {
					return err
				}
				return tx.Bucket([]byte("tasks")).Put([]byte(task.ID), raw)
			}))
			if operation == "save" {
				task.LastError = "updated-diagnostic"
				task.Capture = &model.AICapture{Kind: model.KindFile}
				task, err = r.SaveTask(ctx, task)
				require.NoError(t, err)
				// Removing an understood optional field must still work.
				task.Capture = nil
				_, err = r.SaveTask(ctx, task)
			} else {
				_, err = r.Cancel(ctx, task.ID)
			}
			require.NoError(t, err)
			require.NoError(t, r.db.View(func(tx *bolt.Tx) error {
				var fields map[string]json.RawMessage
				require.NoError(t, json.Unmarshal(tx.Bucket([]byte("tasks")).Get([]byte(task.ID)), &fields))
				require.JSONEq(t, `{"exact_integer":9007199254740993,"receipt":"original-unknown-metadata"}`, string(fields["opaque_original"]))
				require.Contains(t, string(fields["opaque_original"]), "9007199254740993")
				require.NotContains(t, fields, "capture")
				return nil
			}))
		})
	}
}
