package ai

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

func inventoryDigest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func TestRepositoryInventoryReadsMalformedOriginalLegacyWithoutMigration(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(pipelineDir(t), "original-ai")
	old := produceOldRepository(t, dir)
	db, err := bolt.Open(filepath.Join(dir, "ai.db"), 0600, nil)
	require.NoError(t, err)
	var originalTask []byte
	broken := []byte(`{"scope":`)
	expected := map[string]string{}
	require.NoError(t, db.Update(func(tx *bolt.Tx) error {
		var fields map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(tx.Bucket([]byte("tasks")).Get([]byte(old.Tasks[0].ID)), &fields))
		fields["apply"] = json.RawMessage(`["unknown-original-write","private-body-sentinel"]`)
		originalTask, err = json.Marshal(fields)
		require.NoError(t, err)
		require.NoError(t, tx.Bucket([]byte("tasks")).Put([]byte(old.Tasks[0].ID), originalTask))
		cursors, err := tx.CreateBucketIfNotExists([]byte("failure_cursors"))
		require.NoError(t, err)
		require.NoError(t, cursors.Put([]byte("original-broken-cursor"), broken))
		unknown, err := tx.CreateBucket([]byte("future-original-bucket"))
		require.NoError(t, err)
		require.NoError(t, unknown.Put([]byte("first"), []byte("private-body-sentinel")))
		nested, err := unknown.CreateBucket([]byte("nested"))
		require.NoError(t, err)
		require.NoError(t, nested.SetSequence(77))
		require.NoError(t, nested.Put([]byte("last"), []byte(`{"original":true}`)))
		_, err = nested.CreateBucket([]byte("empty"))
		return err
	}))
	require.NoError(t, db.View(func(tx *bolt.Tx) error {
		var walk func(*bolt.Bucket, string) error
		walk = func(b *bolt.Bucket, path string) error {
			expected[path] = "bucket"
			return b.ForEach(func(key, value []byte) error {
				name := path + "/" + string(key)
				if value == nil {
					return walk(b.Bucket(key), name)
				}
				expected[name] = inventoryDigest(value)
				return nil
			})
		}
		return tx.ForEach(func(key []byte, b *bolt.Bucket) error { return walk(b, string(key)) })
	}))
	require.NoError(t, db.Close())
	before, err := os.ReadFile(filepath.Join(dir, "ai.db"))
	require.NoError(t, err)
	req := bootstrapRequest(dir)
	header, err := ReadRepositoryBootstrap(ctx, req)
	require.NoError(t, err)
	request := RepositoryInventoryRequest{Bootstrap: req, Snapshot: header, Limit: 1}
	seen := map[string]RepositoryInventoryRow{}
	for i := 0; ; i++ {
		require.Less(t, i, 200, "the original traversal must make progress")
		page, err := ReadRepositoryInventory(ctx, request)
		require.NoError(t, err, "malformed original Task and cursor must not prevent pre-upgrade inventory")
		require.Equal(t, header, page.Snapshot)
		require.Len(t, page.Rows, 1)
		row := page.Rows[0]
		parts := make([]string, 0, len(row.Position.Buckets)+1)
		for _, part := range row.Position.Buckets {
			parts = append(parts, string(part))
		}
		parts = append(parts, string(row.Position.Key))
		name := strings.Join(parts, "/")
		require.NotContains(t, seen, name)
		seen[name] = row
		public, err := json.Marshal(page)
		require.NoError(t, err)
		require.NotContains(t, string(public), "private-body-sentinel")
		require.Empty(t, page.Snapshot.Source, "legacy bytes cannot invent original source/account identity")
		require.Nil(t, page.Snapshot.Scope)
		if page.Exhausted {
			require.Nil(t, page.Next)
			break
		}
		require.NotNil(t, page.Next)
		require.Equal(t, row.Position, *page.Next)
		request.After = page.Next
	}
	require.Equal(t, inventoryDigest(originalTask), seen["tasks/"+old.Tasks[0].ID].ValueSHA256)
	require.Equal(t, inventoryDigest(broken), seen["failure_cursors/original-broken-cursor"].ValueSHA256)
	require.Equal(t, "invalid_json", seen["failure_cursors/original-broken-cursor"].JSONState)
	require.Equal(t, "json", seen["tasks/"+old.Tasks[0].ID].JSONState, "syntactic JSON never means a valid executable Task")
	require.Equal(t, inventoryDigest([]byte(`{"original":true}`)), seen["future-original-bucket/nested/last"].ValueSHA256)
	require.True(t, seen["future-original-bucket/nested/empty"].Bucket)
	require.Equal(t, uint64(77), seen["future-original-bucket/nested"].Sequence)
	for _, task := range old.Tasks {
		require.Contains(t, seen, "tasks/"+task.ID)
	}
	require.Contains(t, seen, "budgets")
	require.Contains(t, seen, "attempts")
	actual := map[string]string{}
	for key, row := range seen {
		if row.Bucket {
			actual[key] = "bucket"
		} else {
			actual[key] = row.ValueSHA256
		}
	}
	require.Equal(t, expected, actual, "every original budget, attempt, unknown bucket and raw record must survive traversal")
	after, err := os.ReadFile(filepath.Join(dir, "ai.db"))
	require.NoError(t, err)
	require.Equal(t, before, after, "no migration, index rebuild, quota reservation or rewriting original unknown intents")
	_, err = os.Stat(filepath.Join(dir, "upgrades"))
	require.True(t, os.IsNotExist(err))
}

func TestRepositoryInventoryBoundsWideOriginalKeysWithoutSkipping(t *testing.T) {
	ctx := context.Background()
	r, err := OpenRepository(filepath.Join(pipelineDir(t), "ai"))
	require.NoError(t, err)
	defer r.Close()
	require.NoError(t, r.db.Update(func(tx *bolt.Tx) error {
		b, err := tx.CreateBucket([]byte("wide-original-keys"))
		if err != nil {
			return err
		}
		for i := 0; i < 40; i++ {
			key := append([]byte{byte(i + 1)}, []byte(strings.Repeat("w", 30<<10))...)
			if err := b.Put(key, []byte{0}); err != nil {
				return err
			}
		}
		return nil
	}))
	base := bootstrapRequest(r.dir)
	header, err := r.RepositoryBootstrap(ctx, base)
	require.NoError(t, err)
	req := RepositoryInventoryRequest{Bootstrap: base, Snapshot: header, Limit: 500}
	count, pages := 0, 0
	for {
		page, err := r.RepositoryInventory(ctx, req)
		require.NoError(t, err)
		require.True(t, ValidRepositoryInventory(req, page))
		raw, err := json.Marshal(page)
		require.NoError(t, err)
		require.LessOrEqual(t, len(raw), 1<<20)
		for _, row := range page.Rows {
			if len(row.Position.Buckets) == 1 && string(row.Position.Buckets[0]) == "wide-original-keys" {
				count++
			}
		}
		pages++
		require.Less(t, pages, 10)
		if page.Exhausted {
			break
		}
		req.After = page.Next
	}
	require.Equal(t, 40, count)
	require.Greater(t, pages, 1, "serialized byte cap must stop a page before row count alone does")
}

func TestRepositoryInventoryProtectedReadDoesNotReenterAccountAdmission(t *testing.T) {
	ctx := context.Background()
	root := pipelineDir(t)
	scope := repositoryProtectionScope()
	domain := filepath.Join(root, "domain")
	r, err := OpenProtectedRepository(ctx, filepath.Join(root, "ai"), scope, domain, RepositoryOptions{})
	require.NoError(t, err)
	defer r.Close()
	base := bootstrapRequest(r.dir)
	header, err := r.RepositoryBootstrap(ctx, base)
	require.NoError(t, err)
	release, err := platform.AcquireHistoryProtectionAt(ctx, domain, scope.Accounts[0].IdentityHash, false)
	require.NoError(t, err)
	defer release()
	limited, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	page, err := r.RepositoryInventory(limited, RepositoryInventoryRequest{Bootstrap: base, Snapshot: header, Limit: 500})
	require.NoError(t, err)
	require.True(t, page.Exhausted)
	require.Equal(t, header, page.Snapshot)
}

func TestRepositoryInventoryRejectsInvalidContinuationAndSnapshot(t *testing.T) {
	ctx := context.Background()
	r, err := OpenRepository(filepath.Join(pipelineDir(t), "ai"))
	require.NoError(t, err)
	defer r.Close()
	base := bootstrapRequest(r.dir)
	header, err := r.RepositoryBootstrap(ctx, base)
	require.NoError(t, err)
	for _, mutation := range []string{"zero_limit", "large_limit", "foreign_root", "fence", "header", "revision", "absent_key", "absent_bucket", "empty_path", "canceled"} {
		t.Run(mutation, func(t *testing.T) {
			req := RepositoryInventoryRequest{Bootstrap: base, Snapshot: header, Limit: 1}
			call := ctx
			switch mutation {
			case "zero_limit":
				req.Limit = 0
			case "large_limit":
				req.Limit = 501
			case "foreign_root":
				req.Bootstrap.Root = filepath.Dir(r.dir)
			case "fence":
				req.Bootstrap.Fence = ""
			case "header":
				req.Snapshot.HeaderSHA256 = strings.Repeat("b", 64)
			case "revision":
				req.Snapshot.Revision++
			case "absent_key":
				req.After = &RepositoryInventoryPosition{Key: []byte("no-such-bucket")}
			case "absent_bucket":
				req.After = &RepositoryInventoryPosition{Buckets: [][]byte{[]byte("no-such-bucket")}, Key: []byte("row")}
			case "empty_path":
				req.After = &RepositoryInventoryPosition{Buckets: [][]byte{nil}, Key: []byte("row")}
			case "canceled":
				canceled, cancel := context.WithCancel(ctx)
				cancel()
				call = canceled
			}
			if req.After != nil {
				req.After.SnapshotSHA256 = hashJSON(req.Snapshot)
			}
			page, err := r.RepositoryInventory(call, req)
			require.Error(t, err)
			require.Equal(t, RepositoryInventoryPage{}, page)
		})
	}
}

func TestRepositoryInventoryInvalidatesOriginalSnapshotAfterAcceptedWrite(t *testing.T) {
	ctx := context.Background()
	r, err := OpenRepository(filepath.Join(pipelineDir(t), "ai"))
	require.NoError(t, err)
	defer r.Close()
	base := bootstrapRequest(r.dir)
	header, err := r.RepositoryBootstrap(ctx, base)
	require.NoError(t, err)
	request := RepositoryInventoryRequest{Bootstrap: base, Snapshot: header, Limit: 1}
	first, err := r.RepositoryInventory(ctx, request)
	require.NoError(t, err)
	require.False(t, first.Exhausted)
	request.After = first.Next
	_, err = r.Enqueue(ctx, model.AITarget{DiagnosticCycle: "original-new-probe"}, "probe", "original-input")
	require.NoError(t, err)
	page, err := r.RepositoryInventory(ctx, request)
	require.ErrorIs(t, err, model.ErrVersionChanged)
	require.Equal(t, RepositoryInventoryPage{}, page)
}

func TestRepositoryInventoryOldCursorCannotBeReboundToNewSnapshot(t *testing.T) {
	ctx := context.Background()
	r, err := OpenRepository(filepath.Join(pipelineDir(t), "ai"))
	require.NoError(t, err)
	defer r.Close()
	base := bootstrapRequest(r.dir)
	header, err := r.RepositoryBootstrap(ctx, base)
	require.NoError(t, err)
	req := RepositoryInventoryRequest{Bootstrap: base, Snapshot: header, Limit: 1}
	first, err := r.RepositoryInventory(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, first.Next)
	_, err = r.Enqueue(ctx, model.AITarget{DiagnosticCycle: "original-later-probe"}, "probe", "original-later-input")
	require.NoError(t, err)
	req.Snapshot, err = r.RepositoryBootstrap(ctx, base)
	require.NoError(t, err)
	req.After = first.Next
	page, err := r.RepositoryInventory(ctx, req)
	require.Error(t, err, "a fresh header cannot rebind an old continuation and silently skip changed original rows")
	require.Equal(t, RepositoryInventoryPage{}, page)
}

func TestRepositoryInventoryRejectsAcceptedWriteDuringOriginalTraversal(t *testing.T) {
	ctx := context.Background()
	r, err := OpenRepository(filepath.Join(pipelineDir(t), "ai"))
	require.NoError(t, err)
	defer r.Close()
	// Reusable original pages let the real writer commit without waiting for a
	// mmap resize behind our read transaction. No production hook is installed.
	require.NoError(t, r.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket([]byte("notifications")).Put([]byte("padding"), []byte(strings.Repeat("p", 1<<20)))
	}))
	require.NoError(t, r.db.Update(func(tx *bolt.Tx) error { return tx.Bucket([]byte("notifications")).Delete([]byte("padding")) }))
	base := bootstrapRequest(r.dir)
	header, err := r.RepositoryBootstrap(ctx, base)
	require.NoError(t, err)
	accepted := false
	call := &bootstrapMutationContext{Context: ctx, at: 12, mutate: func() {
		require.Equal(t, 1, r.db.Stats().OpenTxN, "fault must enter while the original read snapshot is open")
		done := make(chan error, 1)
		go func() {
			done <- r.db.Update(func(tx *bolt.Tx) error {
				return tx.Bucket([]byte("notifications")).Put([]byte("accepted-during-traversal"), []byte("original-new-evidence"))
			})
		}()
		select {
		case err := <-done:
			require.NoError(t, err)
			accepted = true
		case <-time.After(time.Second):
			t.Error("fixture writer did not commit inside original traversal")
		}
	}}
	page, err := r.RepositoryInventory(call, RepositoryInventoryRequest{Bootstrap: base, Snapshot: header, Limit: 500})
	require.True(t, accepted, "the test requires a real accepted write, not only an attempted mutation")
	require.ErrorIs(t, err, model.ErrVersionChanged)
	require.Equal(t, RepositoryInventoryPage{}, page)
	require.NoError(t, r.db.View(func(tx *bolt.Tx) error {
		require.Equal(t, []byte("original-new-evidence"), tx.Bucket([]byte("notifications")).Get([]byte("accepted-during-traversal")))
		return nil
	}))
}

func TestRepositoryInventoryUnavailableOriginalNeverCreatesOrMigrates(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(pipelineDir(t), "absent")
	base := bootstrapRequest(dir)
	request := RepositoryInventoryRequest{Bootstrap: base, Snapshot: RepositoryBootstrap{SchemaVersion: 1, Root: dir, Fence: base.Fence, Floor: "2", State: "legacy_unattributed", Revision: 1, HeaderSHA256: strings.Repeat("a", 64)}, Limit: 1}
	_, err := ReadRepositoryInventory(ctx, request)
	require.Error(t, err)
	_, err = os.Stat(dir)
	require.True(t, os.IsNotExist(err))
	r, err := OpenRepository(dir)
	require.NoError(t, err)
	defer r.Close()
	request.Snapshot, err = r.RepositoryBootstrap(ctx, base)
	require.NoError(t, err)
	limited, cancel := context.WithTimeout(ctx, 120*time.Millisecond)
	defer cancel()
	_, err = ReadRepositoryInventory(limited, request)
	require.ErrorIs(t, err, bolt.ErrTimeout)
}
