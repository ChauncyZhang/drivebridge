package manager

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"github.com/rclone/rclone/internal/bridge/platform"
)

// Checkpoints precede mutable publication and are never retired here. The
// separate genesis/head witnesses detect missing chains and lost committed
// suffixes even when both mutable files have disappeared.
type historyRootCheckpoint struct {
	Schema          int                  `json:"schema"`
	Previous        string               `json:"previous,omitempty"`
	Catalogue       historyRootCatalogue `json:"catalogue"`
	LegacyCatalogue []byte               `json:"legacy_catalogue,omitempty"`
	LegacyOrigin    []byte               `json:"legacy_origin,omitempty"`
}

type historyRootWitness struct {
	Schema       int    `json:"schema"`
	IdentityHash string `json:"identity_hash"`
	Instance     string `json:"instance"`
	Revision     uint64 `json:"revision"`
	Checkpoint   string `json:"checkpoint"`
}

type historyRootJournal struct {
	Records map[string]historyRootCheckpoint
	Tip     string
	Head    string
}

func historyRootDigest(raw []byte) string {
	h := sha256.Sum256(raw)
	return hex.EncodeToString(h[:])
}

func readHistoryRootJSON(path string, out any) ([]byte, error) {
	if err := platform.CheckNoSymlinks(path); err != nil {
		return nil, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > 32<<20 {
		return nil, ErrConfig
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if err = json.Unmarshal(raw, out); err != nil {
		return nil, ErrConfig
	}
	return raw, nil
}

func historyRootMetadataAbsent(name string) bool {
	for _, suffix := range []string{"", ".origin", ".anchor", ".head", ".checkpoints"} {
		if _, err := os.Lstat(name + suffix); !os.IsNotExist(err) {
			return false
		}
	}
	return true
}

func validRootWitness(w historyRootWitness, c historyRootCatalogue, hash string) bool {
	return w.Schema == 1 && w.IdentityHash == c.IdentityHash && w.Instance == c.Instance && w.Revision == c.Revision && w.Checkpoint == hash
}

func validHistoryRootSuccessor(before, after historyRootCatalogue) bool {
	if before.Revision == ^uint64(0) || after.Revision != before.Revision+1 || after.Instance != before.Instance || after.IdentityHash != before.IdentityHash || after.Schema < before.Schema || after.Schema > 3 {
		return false
	}
	next := make(map[string]historyRoot, len(after.Roots))
	for _, r := range after.Roots {
		next[historyRootKey(r.Owner)] = r
	}
	for _, old := range before.Roots {
		key := historyRootKey(old.Owner)
		r, ok := next[key]
		delete(next, key)
		if !ok || r.Owner != old.Owner || r.InitialAbsent != old.InitialAbsent {
			return false
		}
		if r.State == "retired" && old.State != "retired" {
			if old.State != "ready" || r.Source != old.Source || !validHistoryRootRetirement(r) {
				return false
			}
		} else if (old.State != "pending" || r.State == "pending") && !reflect.DeepEqual(r, old) {
			return false
		}
	}
	for _, r := range next {
		if r.State == "retired" {
			return false
		}
	}
	return true
}

func decodeHistoryRootCheckpoint(raw []byte, hash, identity string) (historyRootCheckpoint, error) {
	var record historyRootCheckpoint
	if len(raw) >= 32<<20 || historyRootDigest(raw) != hash || json.Unmarshal(raw, &record) != nil || record.Schema != 1 || record.Catalogue.Schema < 2 || record.Catalogue.Schema > 3 || validateHistoryRoots(record.Catalogue, identity) != nil {
		return record, ErrHistoryProtectionSnapshot
	}
	if record.Previous == "" {
		for _, root := range record.Catalogue.Roots {
			if root.State == "retired" {
				return record, ErrHistoryProtectionSnapshot
			}
		}
	}
	if len(record.LegacyCatalogue) != 0 || len(record.LegacyOrigin) != 0 {
		var legacy historyRootCatalogue
		var origin historyRootOrigin
		if json.Unmarshal(record.LegacyCatalogue, &legacy) != nil || json.Unmarshal(record.LegacyOrigin, &origin) != nil || validateHistoryRoots(legacy, identity) != nil || origin.Schema != legacy.Schema || origin.IdentityHash != identity || origin.Instance != legacy.Instance {
			return record, ErrConfig
		}
		if legacy.Schema == 1 {
			if record.Previous != "" {
				return record, ErrConfig
			}
		} else if legacy.Schema == 2 && record.Catalogue.Schema == 3 {
			if legacy.Revision == ^uint64(0) || origin.Revision != legacy.Revision || origin.Checkpoint != record.Previous {
				return record, ErrConfig
			}
			legacy.Revision++
		} else {
			return record, ErrConfig
		}
		legacy.Schema = record.Catalogue.Schema
		if !reflect.DeepEqual(legacy, record.Catalogue) {
			return record, ErrConfig
		}
	}
	return record, nil
}

// Called only under the original account admission and fixed catalogue lock.
// Never choose an arbitrary highest revision: validate one complete unbranched
// hash chain from the immutable genesis, retaining every preceding member.
func loadHistoryRootJournal(ctx context.Context, name, identity string) (historyRootJournal, error) {
	j := historyRootJournal{Records: map[string]historyRootCheckpoint{}}
	if historyRootMetadataAbsent(name) {
		return j, nil
	}
	var anchor, head historyRootWitness
	_, anchorErr := readHistoryRootJSON(name+".anchor", &anchor)
	_, headErr := readHistoryRootJSON(name+".head", &head)
	if os.IsNotExist(anchorErr) && os.IsNotExist(headErr) {
		if _, err := os.Lstat(name + ".checkpoints"); os.IsNotExist(err) {
			return j, nil
		}
	}
	if anchorErr != nil || headErr != nil {
		return j, errors.Join(ErrHistoryProtectionSnapshot, anchorErr, headErr)
	}
	dir := name + ".checkpoints"
	if err := platform.CheckNoSymlinks(dir); err != nil {
		return j, err
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		return j, err
	}
	if len(files) == 0 || len(files) > 100000 {
		return j, ErrHistoryProtectionSnapshot
	}
	children := map[string]string{}
	var total int
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return j, err
		}
		// atomicJSON's unpublished temporary files are not committed records.
		if strings.HasPrefix(file.Name(), ".state-") && file.Type().IsRegular() {
			continue
		}
		hash := strings.TrimSuffix(file.Name(), ".json")
		decoded, err := hex.DecodeString(hash)
		if err != nil || len(decoded) != sha256.Size || file.Name() != hash+".json" {
			return j, ErrConfig
		}
		var record historyRootCheckpoint
		raw, err := readHistoryRootJSON(filepath.Join(dir, file.Name()), &record)
		if err != nil {
			return j, err
		}
		total += len(raw)
		if total > 128<<20 {
			return j, ErrHistoryProtectionSnapshot
		}
		record, err = decodeHistoryRootCheckpoint(raw, hash, identity)
		if err != nil {
			return j, err
		}
		if _, duplicate := children[record.Previous]; duplicate {
			return j, ErrHistoryProtectionSnapshot
		}
		children[record.Previous], j.Records[hash] = hash, record
	}
	j.Head = head.Checkpoint
	genesis := children[""]
	if genesis == "" || !validRootWitness(anchor, j.Records[genesis].Catalogue, genesis) {
		return j, ErrHistoryProtectionSnapshot
	}
	seen, foundHead := 0, false
	for hash := genesis; hash != ""; hash = children[hash] {
		record, ok := j.Records[hash]
		if !ok || seen >= len(j.Records) {
			return j, ErrHistoryProtectionSnapshot
		}
		if hash == head.Checkpoint {
			foundHead = validRootWitness(head, record.Catalogue, hash)
		}
		if j.Tip != "" && !validHistoryRootSuccessor(j.Records[j.Tip].Catalogue, record.Catalogue) {
			return j, ErrHistoryProtectionSnapshot
		}
		j.Tip = hash
		seen++
	}
	if seen != len(j.Records) || !foundHead {
		return j, ErrHistoryProtectionSnapshot
	}
	return j, nil
}

func immutableHistoryRootJSON(path string, v any) (string, error) {
	raw, err := json.Marshal(v)
	if err != nil || len(raw) >= 32<<20 {
		return "", errors.Join(ErrConfig, err)
	}
	raw = append(raw, '\n')
	return immutableHistoryRootBytes(path, raw)
}

// Preserve exact old checkpoint bytes: re-marshalling can change whitespace or
// opaque fields and would break the original hash/parent chain.
func immutableHistoryRootBytes(path string, raw []byte) (string, error) {
	if len(raw) >= 32<<20 || !json.Valid(raw) {
		return "", ErrConfig
	}
	var oldValue any
	if old, err := readHistoryRootJSON(path, &oldValue); err == nil {
		if !bytes.Equal(old, raw) {
			return "", ErrHistoryProtectionSnapshot
		}
		return historyRootDigest(raw), nil
	} else if !os.IsNotExist(err) {
		return "", err
	}
	if err := atomicHistoryRootBytes(path, raw); err != nil {
		return "", err
	}
	return historyRootDigest(raw), nil
}

func atomicHistoryRootBytes(path string, raw []byte) error {
	if len(raw) >= 32<<20 || !json.Valid(raw) {
		return ErrConfig
	}
	if err := platform.EnsurePrivateDir(filepath.Dir(path)); err != nil {
		return err
	}
	if err := platform.CheckNoSymlinks(path); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".state-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = platform.SecurePrivate(f.Name(), false); err == nil {
		_, err = f.Write(raw)
	}
	if err == nil {
		err = platform.SyncFile(f)
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err = platform.ReplaceFile(f.Name(), path); err != nil {
		return err
	}
	if err = platform.SyncDir(filepath.Dir(path)); err != nil {
		return err
	}
	return nil
}

func publishHistoryRootCheckpoint(ctx context.Context, name string, c historyRootCatalogue, previous string, legacy, origin []byte) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	record := historyRootCheckpoint{Schema: 1, Previous: previous, Catalogue: c, LegacyCatalogue: legacy, LegacyOrigin: origin}
	if err := prepareRootCheckpointRecovery(ctx, name, record); err != nil {
		return "", err
	}
	raw, err := json.Marshal(record)
	if err != nil {
		return "", err
	}
	hash := historyRootDigest(append(raw, '\n'))
	if _, err = immutableHistoryRootJSON(filepath.Join(name+".checkpoints", hash+".json"), record); err != nil {
		return "", err
	}
	witness := historyRootWitness{Schema: 1, IdentityHash: c.IdentityHash, Instance: c.Instance, Revision: c.Revision, Checkpoint: hash}
	if previous == "" {
		if _, err = immutableHistoryRootJSON(name+".anchor", witness); err != nil {
			return "", err
		}
	}
	if err = atomicJSON(name+".head", witness); err != nil {
		return "", err
	}
	return hash, nil
}

func publishHistoryRootPair(name string, c historyRootCatalogue, hash string) error {
	witness := historyRootWitness{Schema: 1, IdentityHash: c.IdentityHash, Instance: c.Instance, Revision: c.Revision, Checkpoint: hash}
	if err := atomicJSON(name+".head", witness); err != nil {
		return err
	}
	o := historyRootOrigin{Schema: c.Schema, IdentityHash: c.IdentityHash, Instance: c.Instance, Revision: c.Revision, Checkpoint: hash}
	if err := atomicJSON(name+".origin", o); err != nil {
		return err
	}
	return atomicJSON(name, c)
}
