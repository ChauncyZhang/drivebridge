package ai

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

// Inventory is an observation of original bytes, never execution authority or
// a complete reference projection. Legacy records remain unattributed.
type RepositoryInventoryPosition struct {
	SnapshotSHA256 string   `json:"snapshot_sha256"`
	Buckets        [][]byte `json:"buckets,omitempty"`
	Key            []byte   `json:"key"`
}
type RepositoryInventoryRequest struct {
	Bootstrap RepositoryBootstrapRequest   `json:"bootstrap"`
	Snapshot  RepositoryBootstrap          `json:"snapshot"`
	After     *RepositoryInventoryPosition `json:"after,omitempty"`
	Limit     int                          `json:"limit"`
}
type RepositoryInventoryRow struct {
	Position    RepositoryInventoryPosition `json:"position"`
	Bucket      bool                        `json:"bucket"`
	Sequence    uint64                      `json:"sequence,omitempty"`
	ValueBytes  int64                       `json:"value_bytes"`
	ValueSHA256 string                      `json:"value_sha256,omitempty"`
	JSONState   string                      `json:"json_state,omitempty"`
}
type RepositoryInventoryPage struct {
	Snapshot  RepositoryBootstrap          `json:"snapshot"`
	Rows      []RepositoryInventoryRow     `json:"rows"`
	Next      *RepositoryInventoryPosition `json:"next,omitempty"`
	Exhausted bool                         `json:"exhausted"`
}

func ValidRepositoryInventory(req RepositoryInventoryRequest, page RepositoryInventoryPage) bool {
	if !validRepositoryInventoryRequest(req) || hashJSON(page.Snapshot) != hashJSON(req.Snapshot) || len(page.Rows) > req.Limit {
		return false
	}
	if len(page.Rows) == 0 && (!page.Exhausted || req.After == nil) {
		return false
	}
	previous := req.After
	for _, row := range page.Rows {
		if len(row.Position.Key) == 0 || row.Position.SnapshotSHA256 != hashJSON(req.Snapshot) {
			return false
		}
		for _, name := range row.Position.Buckets {
			if len(name) == 0 {
				return false
			}
		}
		if previous != nil && compareInventoryPositions(*previous, row.Position) >= 0 {
			return false
		}
		if row.Bucket {
			if row.ValueBytes != 0 || row.ValueSHA256 != "" || row.JSONState != "" {
				return false
			}
		} else if row.Sequence != 0 || row.ValueBytes < 0 || !repositoryHash(row.ValueSHA256) || row.JSONState != "json" && row.JSONState != "invalid_json" && row.JSONState != "opaque" {
			return false
		}
		p := row.Position
		previous = &p
	}
	if page.Exhausted {
		if page.Next != nil {
			return false
		}
	} else if page.Next == nil || previous == nil || page.Next.SnapshotSHA256 != hashJSON(req.Snapshot) || compareInventoryPositions(*page.Next, *previous) != 0 {
		return false
	}
	raw, err := json.Marshal(page)
	return err == nil && len(raw) <= repositoryInventoryPageBytes
}

func compareInventoryPositions(a, b RepositoryInventoryPosition) int {
	partsA, partsB := len(a.Buckets)+1, len(b.Buckets)+1
	for i := 0; i < min(partsA, partsB); i++ {
		x, y := a.Key, b.Key
		if i < len(a.Buckets) {
			x = a.Buckets[i]
		}
		if i < len(b.Buckets) {
			y = b.Buckets[i]
		}
		if cmp := bytes.Compare(x, y); cmp != 0 {
			return cmp
		}
	}
	if partsA < partsB {
		return -1
	}
	if partsA > partsB {
		return 1
	}
	return 0
}

const repositoryInventoryPageBytes = 1 << 20

func validRepositoryInventoryRequest(req RepositoryInventoryRequest) bool {
	if req.Limit < 1 || req.Limit > 500 || !ValidRepositoryBootstrap(req.Bootstrap, req.Snapshot) {
		return false
	}
	if req.After != nil {
		if len(req.After.Key) == 0 || req.After.SnapshotSHA256 != hashJSON(req.Snapshot) {
			return false
		}
		for _, name := range req.After.Buckets {
			if len(name) == 0 {
				return false
			}
		}
	}
	raw, err := json.Marshal(req)
	return err == nil && len(raw) <= repositoryInventoryPageBytes
}

func (r *Repository) RepositoryInventory(ctx context.Context, req RepositoryInventoryRequest) (RepositoryInventoryPage, error) {
	if err := ctx.Err(); err != nil {
		return RepositoryInventoryPage{}, err
	}
	if !validRepositoryInventoryRequest(req) {
		return RepositoryInventoryPage{}, model.ErrIdentityChanged
	}
	before, err := r.RepositoryBootstrap(ctx, req.Bootstrap)
	if err != nil {
		return RepositoryInventoryPage{}, err
	}
	if hashJSON(before) != hashJSON(req.Snapshot) {
		return RepositoryInventoryPage{}, model.ErrVersionChanged
	}
	page := RepositoryInventoryPage{Snapshot: before, Rows: []RepositoryInventoryRow{}}
	err = r.db.View(func(tx *bolt.Tx) error {
		if uint64(tx.ID()) != before.Revision {
			return model.ErrVersionChanged
		}
		position := req.After
		for len(page.Rows) < req.Limit {
			if err := ctx.Err(); err != nil {
				return err
			}
			next, err := nextRepositoryInventoryPosition(tx, position)
			if err != nil {
				return err
			}
			if next == nil {
				page.Exhausted = true
				break
			}
			next.SnapshotSHA256 = hashJSON(before)
			row, err := repositoryInventoryRow(ctx, tx, *next)
			if err != nil {
				return err
			}
			page.Rows = append(page.Rows, row)
			page.Next = next
			raw, err := json.Marshal(page)
			if err != nil {
				return err
			}
			if len(raw) > repositoryInventoryPageBytes {
				page.Rows = page.Rows[:len(page.Rows)-1]
				if len(page.Rows) == 0 {
					return ErrEvidenceIntegrity
				}
				page.Next = &page.Rows[len(page.Rows)-1].Position
				return nil
			}
			position = next
		}
		// Report exhaustion on the last nonempty page without requiring a
		// fabricated empty-success page. The lookahead does not read a value.
		if !page.Exhausted {
			next, err := nextRepositoryInventoryPosition(tx, position)
			if err != nil {
				return err
			}
			page.Exhausted = next == nil
		}
		if page.Exhausted {
			page.Next = nil
		}
		return ctx.Err()
	})
	if err == nil {
		var after RepositoryBootstrap
		after, err = r.RepositoryBootstrap(ctx, req.Bootstrap)
		if err == nil && hashJSON(after) != hashJSON(before) {
			err = model.ErrVersionChanged
		}
	}
	if err != nil {
		return RepositoryInventoryPage{}, err
	}
	return page, nil
}

func ReadRepositoryInventory(ctx context.Context, req RepositoryInventoryRequest) (out RepositoryInventoryPage, err error) {
	if !validRepositoryInventoryRequest(req) {
		return out, model.ErrIdentityChanged
	}
	err = readOriginalRepository(ctx, req.Bootstrap, func(r *Repository) error {
		var e error
		out, e = r.RepositoryInventory(ctx, req)
		return e
	})
	if err != nil {
		return RepositoryInventoryPage{}, err
	}
	return out, nil
}

func inventoryBucket(tx *bolt.Tx, names [][]byte) (*bolt.Bucket, error) {
	var b *bolt.Bucket
	for i, name := range names {
		if i == 0 {
			b = tx.Bucket(name)
		} else {
			b = b.Bucket(name)
		}
		if b == nil {
			return nil, ErrEvidenceIntegrity
		}
	}
	return b, nil
}

func cloneInventoryPosition(names [][]byte, key []byte) *RepositoryInventoryPosition {
	out := &RepositoryInventoryPosition{Key: append([]byte(nil), key...)}
	for _, name := range names {
		out.Buckets = append(out.Buckets, append([]byte(nil), name...))
	}
	return out
}

// Depth-first byte ordering seeks from the exact original key. Unknown and
// empty buckets are entries too; no fixed allowlist silently drops old state.
func nextRepositoryInventoryPosition(tx *bolt.Tx, after *RepositoryInventoryPosition) (*RepositoryInventoryPosition, error) {
	if after == nil {
		key, _ := tx.Cursor().First()
		if key == nil {
			return nil, nil
		}
		return cloneInventoryPosition(nil, key), nil
	}
	names, key := after.Buckets, after.Key
	b, err := inventoryBucket(tx, names)
	if err != nil {
		return nil, err
	}
	cursor := tx.Cursor()
	if b != nil {
		cursor = b.Cursor()
	}
	found, value := cursor.Seek(key)
	if !bytes.Equal(found, key) {
		return nil, ErrEvidenceIntegrity
	}
	if value == nil {
		var child *bolt.Bucket
		if b == nil {
			child = tx.Bucket(key)
		} else {
			child = b.Bucket(key)
		}
		if child == nil {
			return nil, ErrEvidenceIntegrity
		}
		first, _ := child.Cursor().First()
		if first != nil {
			path := append(append([][]byte(nil), names...), key)
			return cloneInventoryPosition(path, first), nil
		}
	}
	for {
		next, _ := cursor.Next()
		if next != nil {
			return cloneInventoryPosition(names, next), nil
		}
		if len(names) == 0 {
			return nil, nil
		}
		key, names = names[len(names)-1], names[:len(names)-1]
		parent, err := inventoryBucket(tx, names)
		if err != nil {
			return nil, err
		}
		cursor = tx.Cursor()
		if parent != nil {
			cursor = parent.Cursor()
		}
		found, _ = cursor.Seek(key)
		if !bytes.Equal(found, key) {
			return nil, ErrEvidenceIntegrity
		}
	}
}

func repositoryInventoryRow(ctx context.Context, tx *bolt.Tx, position RepositoryInventoryPosition) (RepositoryInventoryRow, error) {
	row := RepositoryInventoryRow{Position: position}
	b, err := inventoryBucket(tx, position.Buckets)
	if err != nil {
		return row, err
	}
	cursor := tx.Cursor()
	if b != nil {
		cursor = b.Cursor()
	}
	key, value := cursor.Seek(position.Key)
	if !bytes.Equal(key, position.Key) {
		return row, ErrEvidenceIntegrity
	}
	if value == nil {
		var child *bolt.Bucket
		if b == nil {
			child = tx.Bucket(key)
		} else {
			child = b.Bucket(key)
		}
		if child == nil {
			return row, ErrEvidenceIntegrity
		}
		row.Bucket, row.Sequence = true, child.Sequence()
		return row, nil
	}
	row.ValueBytes = int64(len(value))
	digest := sha256.New()
	for chunk := value; len(chunk) > 0; {
		if err := ctx.Err(); err != nil {
			return row, err
		}
		n := min(len(chunk), 64<<10)
		_, _ = digest.Write(chunk[:n])
		chunk = chunk[n:]
	}
	row.ValueSHA256 = hex.EncodeToString(digest.Sum(nil))
	// A syntactically valid JSON value is still opaque, not a typed task or
	// verified action. Large original payloads need no decode/copy here.
	row.JSONState = "opaque"
	if len(value) <= repositoryInventoryPageBytes {
		row.JSONState = "invalid_json"
		if json.Valid(value) {
			row.JSONState = "json"
		}
	}
	return row, ctx.Err()
}
