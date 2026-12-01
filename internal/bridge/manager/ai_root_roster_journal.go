package manager

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/platform"
)

var ErrAIRootRosterIntegrity = errors.New("original AI root roster evidence unavailable or inconsistent")

type aiRosterRecord struct {
	Schema   int                    `json:"schema"`
	Instance string                 `json:"instance"`
	Revision uint64                 `json:"revision"`
	Previous string                 `json:"previous,omitempty"`
	Roots    []AIRootInventoryState `json:"roots"`
}
type aiRosterPage struct {
	Schema   int                           `json:"schema"`
	Previous string                        `json:"previous,omitempty"`
	Request  ai.RepositoryInventoryRequest `json:"request"`
	Page     ai.RepositoryInventoryPage    `json:"page"`
}
type aiRosterOwner struct {
	Schema   int            `json:"schema"`
	Key      string         `json:"key"`
	Instance string         `json:"instance"`
	Record   aiRosterRecord `json:"record"`
	Page     *aiRosterPage  `json:"page,omitempty"`
}
type aiRosterWitness struct {
	Schema   int    `json:"schema"`
	Instance string `json:"instance"`
	Head     string `json:"head"`
	Revision uint64 `json:"revision"`
}
type aiRosterJournal struct {
	Roster  AIRootRoster
	Records map[string][]byte
	Pages   map[string][]byte
	Owners  map[string]aiRosterOwner
	Token   string
}

func aiRosterHash(s string) bool {
	if len(s) != 64 || strings.ToLower(s) != s {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}
func aiRosterRootKey(file, root string) string {
	return aiRootDigest([]string{"original_ai_root_v1", file, root})
}
func (m *Manager) aiRosterPaths() []string {
	return []string{filepath.Join(m.domain, "ai-root-roster", "state"), filepath.Join(m.domain, "ai-root-lineage", "state")}
}
func (m *Manager) aiRosterOwners() string { return filepath.Join(m.domain, "ai-root-owners") }
func aiRosterReceipt(root string) string  { return filepath.Join(root, "ai-root-source.json") }

func validAIRosterMember(s AIRootInventoryState, installation string) bool {
	if s.Header.ChargeInstallation != "" && s.Header.ChargeInstallation != installation {
		return false
	}
	if !filepath.IsAbs(s.ConfigFile) || filepath.Clean(s.ConfigFile) != s.ConfigFile || !filepath.IsAbs(s.Root) || filepath.Clean(s.Root) != s.Root || filepath.Base(s.Root) != hashConfig(s.ConfigFile) || !aiRosterHash(s.FileIdentity) || s.HighRevision == 0 || s.Header.Root != s.Root || s.Header.FileIdentity != s.FileIdentity || s.Header.Revision != s.HighRevision || s.Source != s.Header.Source {
		return false
	}
	request := ai.RepositoryBootstrapRequest{Root: s.Root, ConfigID: hashConfig(s.ConfigFile), Fence: s.Header.Fence, ExpectedSource: s.Source}
	if !ai.ValidRepositoryBootstrap(request, s.Header) {
		return false
	}
	if s.State != "scanning" && s.State != "observed" && s.State != "waiting_integrity" && s.State != "waiting_alias" {
		return false
	}
	if s.AliasOf != "" && !aiRosterHash(s.AliasOf) {
		return false
	}
	for _, scan := range []*AIRootInventoryScan{s.Scan, s.Seal} {
		if scan == nil {
			continue
		}
		if scan.Snapshot.ChargeInstallation != "" && scan.Snapshot.ChargeInstallation != installation {
			return false
		}
		if !ai.ValidRepositoryBootstrap(scan.Request, scan.Snapshot) || scan.Snapshot.Root != s.Root || scan.Snapshot.FileIdentity != s.FileIdentity || !aiRosterHash(scan.PageHead) || !aiRosterHash(scan.Digest) || scan.Rows == 0 || scan.Exhausted != (scan.Next == nil) {
			return false
		}
	}
	return (s.Seal == nil || s.Seal.Exhausted) && validOriginalDailyChargeFloors(s.DailyCharges) && validOriginalCycleChargeFloors(s.CycleCharges) && validOriginalEntryCycleFloors(s.EntryCycles)
}

func validAIRosterSuccessor(before, after aiRosterRecord) bool {
	if after.Instance != before.Instance || before.Revision == ^uint64(0) || after.Revision != before.Revision+1 {
		return false
	}
	next := map[string]AIRootInventoryState{}
	for _, s := range after.Roots {
		next[aiRosterRootKey(s.ConfigFile, s.Root)] = s
	}
	for _, old := range before.Roots {
		n, ok := next[aiRosterRootKey(old.ConfigFile, old.Root)]
		if !ok || n.FileIdentity != old.FileIdentity || n.HighRevision < old.HighRevision || old.Source != "" && n.Source != old.Source || old.AliasOf != "" && n.AliasOf != old.AliasOf {
			return false
		}
		if n.HighRevision == old.HighRevision && n.Header.HeaderSHA256 != old.Header.HeaderSHA256 {
			return false
		}
		if old.Source == "" && n.Source != "" && (old.Seal == nil || n.Header.OriginObservationSHA256 != aiRootDigest(old.Seal.Snapshot)) {
			return false
		}
		if !extendsOriginalDailyChargeFloors(old.DailyCharges, n.DailyCharges) || !extendsOriginalCycleChargeFloors(old.CycleCharges, n.CycleCharges) || !extendsOriginalEntryCycleFloors(old.EntryCycles, n.EntryCycles) {
			return false
		}
		if old.Header.ChargeInstallation != "" && old.Header.ChargeInstallation != n.Header.ChargeInstallation {
			return false
		}
		if old.Source != "" && n.Header.ScopeHash != old.Header.ScopeHash || !retainsAIChargeMembership(old.Header, n.Header) {
			return false
		}
		if old.Seal != nil && (n.Seal == nil || n.Seal.Snapshot.Revision < old.Seal.Snapshot.Revision || n.Seal.Snapshot.Revision == old.Seal.Snapshot.Revision && n.Seal.Digest != old.Seal.Digest) {
			return false
		}
	}
	return true
}

func aiRosterRowDigest(prior string, row ai.RepositoryInventoryRow) string {
	return aiRootDigest([]any{"original_ai_inventory_row_v1", prior, row.Position.Buckets, row.Position.Key, row.Bucket, row.Sequence, row.ValueBytes, row.ValueSHA256})
}

func validateAIRosterScan(ctx context.Context, scan *AIRootInventoryScan, pages map[string][]byte) error {
	if scan == nil {
		return nil
	}
	var chain []aiRosterPage
	seen := map[string]bool{}
	for key := scan.PageHead; key != ""; {
		if err := ctx.Err(); err != nil {
			return err
		}
		if seen[key] || len(seen) >= 100000 {
			return ErrAIRootRosterIntegrity
		}
		seen[key] = true
		raw, ok := pages[key]
		var page aiRosterPage
		if !ok || historyRootDigest(raw) != key || json.Unmarshal(raw, &page) != nil || page.Schema != 1 || page.Previous != "" && !aiRosterHash(page.Previous) || !ai.ValidRepositoryInventory(page.Request, page.Page) || aiRootDigest(page.Request.Bootstrap) != aiRootDigest(scan.Request) || aiRootDigest(page.Request.Snapshot) != aiRootDigest(scan.Snapshot) {
			return ErrAIRootRosterIntegrity
		}
		chain = append(chain, page)
		key = page.Previous
	}
	digest := aiRootDigest("original_ai_inventory_v1")
	var rows uint64
	var next *ai.RepositoryInventoryPosition
	exhausted := false
	for i := len(chain) - 1; i >= 0; i-- {
		page := chain[i]
		if exhausted || aiRootDigest(page.Request.After) != aiRootDigest(next) {
			return ErrAIRootRosterIntegrity
		}
		for _, row := range page.Page.Rows {
			digest = aiRosterRowDigest(digest, row)
			rows++
		}
		next, exhausted = page.Page.Next, page.Page.Exhausted
	}
	if rows != scan.Rows || digest != scan.Digest || exhausted != scan.Exhausted || aiRootDigest(next) != aiRootDigest(scan.Next) {
		return ErrAIRootRosterIntegrity
	}
	return nil
}

func (m *Manager) loadAIRootJournal(ctx context.Context) (aiRosterJournal, error) {
	j := aiRosterJournal{Records: map[string][]byte{}, Pages: map[string][]byte{}, Owners: map[string]aiRosterOwner{}}
	files := map[string][]byte{}
	directories := map[string][]string{}
	checkGeneration := func() error {
		for path, before := range files {
			after, err := os.ReadFile(path)
			if before == nil {
				if !os.IsNotExist(err) {
					return ErrInstanceChanged
				}
			} else if err != nil || !bytes.Equal(before, after) {
				return ErrInstanceChanged
			}
		}
		for dir, before := range directories {
			entries, err := os.ReadDir(dir)
			if err != nil && !os.IsNotExist(err) {
				return err
			}
			var after []string
			for _, entry := range entries {
				if !strings.HasPrefix(entry.Name(), ".state-") {
					after = append(after, entry.Name())
				}
			}
			if aiRootDigest(before) != aiRootDigest(after) {
				return ErrInstanceChanged
			}
		}
		return nil
	}
	read := func(path string, out any) ([]byte, error) {
		raw, err := readHistoryRootJSON(path, out)
		if os.IsNotExist(err) {
			files[path] = nil
			return nil, err
		}
		if err != nil {
			return nil, errors.Join(ErrAIRootRosterIntegrity, err)
		}
		files[path] = raw
		return raw, nil
	}
	add := func(target map[string][]byte, key string, raw []byte) error {
		if !aiRosterHash(key) || historyRootDigest(raw) != key {
			return ErrAIRootRosterIntegrity
		}
		if old, ok := target[key]; ok && !bytes.Equal(old, raw) {
			return ErrAIRootRosterIntegrity
		}
		target[key] = raw
		return nil
	}
	var witnesses []aiRosterWitness
	for _, base := range m.aiRosterPaths() {
		for suffix, target := range map[string]map[string][]byte{"records": j.Records, "pages": j.Pages} {
			dir := filepath.Join(base, suffix)
			if err := platform.CheckNoSymlinks(dir); err != nil {
				return j, err
			}
			entries, err := os.ReadDir(dir)
			if err != nil && !os.IsNotExist(err) {
				return j, err
			}
			if len(entries) > 100000 {
				return j, ErrAIRootRosterIntegrity
			}
			directories[dir] = nil
			for _, e := range entries {
				if strings.HasPrefix(e.Name(), ".state-") {
					continue
				}
				directories[dir] = append(directories[dir], e.Name())
				if err := ctx.Err(); err != nil {
					return j, err
				}
				if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
					return j, ErrAIRootRosterIntegrity
				}
				var value any
				path := filepath.Join(dir, e.Name())
				raw, err := read(path, &value)
				if err != nil {
					return j, err
				}
				if err = add(target, strings.TrimSuffix(e.Name(), ".json"), raw); err != nil {
					return j, err
				}
			}
		}
		var w aiRosterWitness
		if _, err := read(filepath.Join(base, "head.json"), &w); err == nil {
			witnesses = append(witnesses, w)
		} else if !os.IsNotExist(err) {
			return j, err
		}
	}
	owners, err := os.ReadDir(m.aiRosterOwners())
	if err != nil && !os.IsNotExist(err) {
		return j, err
	}
	directories[m.aiRosterOwners()] = nil
	for _, e := range owners {
		if strings.HasPrefix(e.Name(), ".state-") {
			continue
		}
		directories[m.aiRosterOwners()] = append(directories[m.aiRosterOwners()], e.Name())
		if e.IsDir() {
			return j, ErrAIRootRosterIntegrity
		}
		path := filepath.Join(m.aiRosterOwners(), e.Name())
		if strings.HasSuffix(e.Name(), ".owner.json") {
			var owner aiRosterOwner
			if _, err := read(path, &owner); err != nil {
				return j, err
			}
			if owner.Schema != 1 || !aiRosterHash(owner.Key) || e.Name() != owner.Key+".owner.json" || !validID(owner.Instance) || owner.Record.Instance != owner.Instance {
				return j, ErrAIRootRosterIntegrity
			}
			j.Owners[owner.Key] = owner
			raw, _ := json.Marshal(owner.Record)
			if err = add(j.Records, historyRootDigest(raw), raw); err != nil {
				return j, err
			}
			if owner.Page != nil {
				raw, _ := json.Marshal(owner.Page)
				if err = add(j.Pages, historyRootDigest(raw), raw); err != nil {
					return j, err
				}
			}
		} else if strings.HasSuffix(e.Name(), ".witness.json") {
			var w aiRosterWitness
			if _, err := read(path, &w); err != nil {
				return j, err
			}
			witnesses = append(witnesses, w)
		} else {
			return j, ErrAIRootRosterIntegrity
		}
	}
	marker := filepath.Join(m.domain, "ai-root-installation.json")
	var origin aiRosterWitness
	if _, err := read(marker, &origin); err == nil {
		witnesses = append(witnesses, origin)
	} else if !os.IsNotExist(err) {
		return j, err
	}
	if len(j.Records) == 0 {
		if len(witnesses) > 0 || len(j.Pages) > 0 || len(j.Owners) > 0 {
			return j, ErrAIRootRosterIntegrity
		}
		return j, checkGeneration()
	}
	decoded := map[string]aiRosterRecord{}
	children := map[string]string{}
	genesis := ""
	for hash, raw := range j.Records {
		var record aiRosterRecord
		if json.Unmarshal(raw, &record) != nil || record.Schema != 1 || !validID(record.Instance) || record.Revision == 0 || len(record.Roots) == 0 {
			return j, ErrAIRootRosterIntegrity
		}
		keys := map[string]bool{}
		for _, member := range record.Roots {
			key := aiRosterRootKey(member.ConfigFile, member.Root)
			if keys[key] || !validAIRosterMember(member, record.Instance) {
				return j, ErrAIRootRosterIntegrity
			}
			keys[key] = true
			if _, ok := j.Owners[key]; !ok {
				return j, ErrAIRootRosterIntegrity
			}
			if err = validateAIRosterScan(ctx, member.Scan, j.Pages); err != nil {
				return j, err
			}
			if err = validateAIRosterScan(ctx, member.Seal, j.Pages); err != nil {
				return j, err
			}
		}
		if record.Previous == "" {
			if genesis != "" || record.Revision != 1 {
				return j, ErrAIRootRosterIntegrity
			}
			genesis = hash
		} else {
			if !aiRosterHash(record.Previous) || children[record.Previous] != "" {
				return j, ErrAIRootRosterIntegrity
			}
			children[record.Previous] = hash
		}
		decoded[hash] = record
	}
	if genesis == "" {
		return j, ErrAIRootRosterIntegrity
	}
	visited := map[string]bool{}
	tip := genesis
	for {
		visited[tip] = true
		next := children[tip]
		if next == "" {
			break
		}
		if !validAIRosterSuccessor(decoded[tip], decoded[next]) {
			return j, ErrAIRootRosterIntegrity
		}
		tip = next
	}
	if len(visited) != len(decoded) {
		return j, ErrAIRootRosterIntegrity
	}
	for _, w := range witnesses {
		r, ok := decoded[w.Head]
		if w.Schema != 1 || !ok || w.Instance != r.Instance || w.Revision != r.Revision {
			return j, ErrAIRootRosterIntegrity
		}
	}
	latest := decoded[tip]
	if len(latest.Roots) != len(j.Owners) {
		return j, ErrAIRootRosterIntegrity
	}
	for _, owner := range j.Owners {
		if owner.Instance != latest.Instance {
			return j, ErrAIRootRosterIntegrity
		}
	}
	// Recheck every observed file and both object listings. Read-only callers
	// cannot silently join different publication generations.
	if err = checkGeneration(); err != nil {
		return j, err
	}
	j.Roster = AIRootRoster{Present: true, Instance: latest.Instance, Revision: latest.Revision, Head: tip, Roots: latest.Roots}
	j.Token = tip
	return j, ctx.Err()
}

func (m *Manager) publishAIRootJournal(ctx context.Context, j aiRosterJournal, record aiRosterRecord, page *aiRosterPage, newKey string) error {
	raw, err := json.Marshal(record)
	if err != nil {
		return err
	}
	head := historyRootDigest(raw)
	if newKey != "" {
		owner := aiRosterOwner{Schema: 1, Key: newKey, Instance: record.Instance, Record: record, Page: page}
		body, _ := json.Marshal(owner)
		if _, err = immutableHistoryRootBytes(filepath.Join(m.aiRosterOwners(), newKey+".owner.json"), body); err != nil {
			return err
		}
	}
	// Interrupted enrollment or a missing receipt may be restored only from
	// the original retained member/owner fact. Foreign bytes are never replaced.
	for _, member := range record.Roots {
		key := aiRosterRootKey(member.ConfigFile, member.Root)
		if key != newKey && (page == nil || member.Root != page.Request.Bootstrap.Root) {
			continue
		}
		receipt := struct {
			Schema       int    `json:"schema"`
			Instance     string `json:"instance"`
			Key          string `json:"key"`
			FileIdentity string `json:"file_identity"`
		}{1, record.Instance, key, member.FileIdentity}
		body, _ := json.Marshal(receipt)
		if _, err = immutableHistoryRootBytes(aiRosterReceipt(member.Root), body); err != nil {
			return err
		}
	}
	if page != nil {
		body, _ := json.Marshal(page)
		j.Pages[historyRootDigest(body)] = body
	}
	j.Records[head] = raw
	// Mirror immutable evidence before exposing either mutable head. Prepared
	// successors are conservative source/high-water facts after a crash.
	paths := m.aiRosterPaths()
	for i := len(paths) - 1; i >= 0; i-- {
		for suffix, objects := range map[string]map[string][]byte{"pages": j.Pages, "records": j.Records} {
			keys := make([]string, 0, len(objects))
			for key := range objects {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			for _, key := range keys {
				if err := ctx.Err(); err != nil {
					return err
				}
				if _, err = immutableHistoryRootBytes(filepath.Join(paths[i], suffix, key+".json"), objects[key]); err != nil {
					return err
				}
			}
		}
	}
	w := aiRosterWitness{Schema: 1, Instance: record.Instance, Head: head, Revision: record.Revision}
	body, _ := json.Marshal(w)
	if err = atomicHistoryRootBytes(filepath.Join(m.aiRosterOwners(), "catalogue.witness.json"), body); err != nil {
		return err
	}
	marker := filepath.Join(m.domain, "ai-root-installation.json")
	// An owner/mirror-only crash may resume at revision2 before the original
	// marker was published. Recover its exact genesis, never a fresh instance.
	for hash, raw := range j.Records {
		var first aiRosterRecord
		if json.Unmarshal(raw, &first) != nil {
			return ErrAIRootRosterIntegrity
		}
		if first.Previous == "" {
			genesis, _ := json.Marshal(aiRosterWitness{Schema: 1, Instance: first.Instance, Head: hash, Revision: first.Revision})
			if _, err = immutableHistoryRootBytes(marker, genesis); err != nil {
				return err
			}
		}
	}
	for i := len(paths) - 1; i >= 0; i-- {
		if err = atomicHistoryRootBytes(filepath.Join(paths[i], "head.json"), body); err != nil {
			return err
		}
	}
	return nil
}
