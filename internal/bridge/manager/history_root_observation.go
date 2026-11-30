package manager

import (
	"context"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"

	"github.com/rclone/rclone/internal/bridge/platform"
)

// This is historical path/account provenance, not original repository ownership,
// a fresh protection snapshot, or proof that all global sources were discovered.
type HistoryRootObservation struct {
	IdentityHash string `json:"identity_hash"`
	Instance     string `json:"instance"`
	Revision     uint64 `json:"revision"`
	State        string `json:"state"`
	SHA256       string `json:"sha256"`
}

type historyRootObservedCatalogue struct {
	Observation HistoryRootObservation
	Catalogue   historyRootCatalogue
}
type historyRootObservationInventory struct {
	Catalogues  []historyRootObservedCatalogue
	Directories []string
}

func historyRootNamespace(name string) (key, suffix string, ok bool) {
	if len(name) < 69 || name[64:69] != ".json" {
		return "", "", false
	}
	key, suffix = name[:69], name[69:]
	raw, err := hex.DecodeString(name[:64])
	if err != nil || len(raw) != 32 || strings.ToLower(name[:64]) != name[:64] {
		return "", "", false
	}
	switch suffix {
	case "", ".origin", ".anchor", ".head", ".lock", ".checkpoints", ".recovery":
		return key, suffix, true
	}
	return "", "", false
}

func rootObservationMatchesCatalogue(c historyRootCatalogue, raw []byte, j historyRootJournal) bool {
	for _, r := range j.Records {
		if reflect.DeepEqual(c, r.Catalogue) || string(raw) == string(r.LegacyCatalogue) {
			return true
		}
	}
	return false
}
func rootObservationMatchesOrigin(o historyRootOrigin, raw []byte, j historyRootJournal) bool {
	for hash, r := range j.Records {
		if o.Schema == r.Catalogue.Schema && o.IdentityHash == r.Catalogue.IdentityHash && o.Instance == r.Catalogue.Instance && o.Revision == r.Catalogue.Revision && o.Checkpoint == hash || string(raw) == string(r.LegacyOrigin) {
			return true
		}
	}
	return false
}

// No locks, directory creation, recovery, migration, auth/CLI/key access or DB
// opens. The caller rechecks the entire observation before using any hints.
func (m *Manager) observeHistoryRootCatalogues(ctx context.Context) (historyRootObservationInventory, error) {
	var out historyRootObservationInventory
	dirs := []string{filepath.Dir(m.historyRootCataloguePath("")), filepath.Dir(m.historyRootLineagePath(""))}
	names := map[string]bool{}
	for _, dir := range dirs {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		if err := platform.CheckNoSymlinks(dir); err != nil {
			return out, err
		}
		entries, err := os.ReadDir(dir)
		if os.IsNotExist(err) {
			out.Directories = append(out.Directories, dir+"\x00absent")
			continue
		}
		if err != nil {
			return out, err
		}
		if len(entries) > 100000 {
			return out, ErrHistoryProtectionSnapshot
		}
		var stable []string
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), ".state-") && entry.Type().IsRegular() {
				continue
			}
			key, suffix, ok := historyRootNamespace(entry.Name())
			if !ok {
				return out, ErrHistoryProtectionSnapshot
			}
			if entry.Type()&os.ModeSymlink != 0 {
				return out, ErrHistoryProtectionSnapshot
			}
			if suffix == ".lock" {
				if !entry.Type().IsRegular() {
					return out, ErrConfig
				}
				continue
			}
			if (suffix == ".checkpoints" || suffix == ".recovery") != entry.IsDir() {
				return out, ErrHistoryProtectionSnapshot
			}
			names[key] = true
			stable = append(stable, entry.Name())
		}
		out.Directories = append(out.Directories, dir+"\x00"+aiRootDigest(stable))
	}
	keys := make([]string, 0, len(names))
	for key := range names {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		primary, mirror := filepath.Join(dirs[0], key), filepath.Join(dirs[1], key)
		witnesses := map[string]string{}
		identity := ""
		for _, name := range []string{primary, mirror} {
			for _, suffix := range []string{"", ".origin", ".anchor", ".head"} {
				var header struct {
					IdentityHash string `json:"identity_hash"`
				}
				raw, err := readHistoryRootJSON(name+suffix, &header)
				if os.IsNotExist(err) {
					witnesses[name+suffix] = "absent"
					continue
				}
				if err != nil {
					return out, errors.Join(ErrHistoryProtectionSnapshot, err)
				}
				if header.IdentityHash == "" || filepath.Base(m.historyRootCataloguePath(header.IdentityHash)) != key || identity != "" && identity != header.IdentityHash {
					return out, ErrHistoryProtectionSnapshot
				}
				identity = header.IdentityHash
				witnesses[name+suffix] = historyRootDigest(raw)
			}
		}
		if identity == "" {
			return out, ErrHistoryProtectionSnapshot
		}
		p, err := loadHistoryRootJournal(ctx, primary, identity)
		if err != nil {
			return out, errors.Join(ErrHistoryProtectionSnapshot, err)
		}
		q, err := loadHistoryRootJournal(ctx, mirror, identity)
		if err != nil {
			return out, errors.Join(ErrHistoryProtectionSnapshot, err)
		}
		selected := p
		if q.Tip != "" {
			if !historyRootJournalContains(q, p) {
				return out, ErrHistoryProtectionSnapshot
			}
			selected = q
		} else if p.Tip != "" && p.Records[p.Tip].Catalogue.Schema >= 3 {
			return out, ErrHistoryProtectionSnapshot
		}
		var c historyRootCatalogue
		var o historyRootOrigin
		raw, cErr := readHistoryRootJSON(primary, &c)
		originRaw, oErr := readHistoryRootJSON(primary+".origin", &o)
		state := "catalogue"
		if selected.Tip == "" {
			if cErr != nil || oErr != nil || c.Schema != 1 || o.Schema != 1 || c.Instance != o.Instance || o.IdentityHash != identity || validateHistoryRoots(c, identity) != nil {
				return out, ErrHistoryProtectionSnapshot
			}
		} else {
			if cErr != nil && !os.IsNotExist(cErr) || oErr != nil && !os.IsNotExist(oErr) {
				return out, ErrHistoryProtectionSnapshot
			}
			if cErr == nil && !rootObservationMatchesCatalogue(c, raw, selected) || oErr == nil && !rootObservationMatchesOrigin(o, originRaw, selected) {
				return out, ErrHistoryProtectionSnapshot
			}
			if cErr != nil || oErr != nil {
				state = "journal_only"
			}
			latest := selected.Records[selected.Tip].Catalogue
			if cErr == nil && !reflect.DeepEqual(c, latest) {
				state = "prepared_lineage"
			}
			c = latest
		}
		for _, name := range []string{primary, mirror} {
			j := p
			if name == mirror {
				j = q
			}
			hashes := make([]string, 0, len(j.Records))
			for hash := range j.Records {
				hashes = append(hashes, hash)
			}
			sort.Strings(hashes)
			witnesses[name+".verified_records"] = aiRootDigest(hashes)
		}
		observation := HistoryRootObservation{IdentityHash: identity, Instance: c.Instance, Revision: c.Revision, State: state, SHA256: aiRootDigest(witnesses)}
		out.Catalogues = append(out.Catalogues, historyRootObservedCatalogue{Observation: observation, Catalogue: c})
	}
	return out, nil
}

func (m *Manager) recheckHistoryRootObservation(ctx context.Context, before historyRootObservationInventory) error {
	after, err := m.observeHistoryRootCatalogues(ctx)
	if err != nil {
		return err
	}
	if aiRootDigest(before) != aiRootDigest(after) {
		return ErrInstanceChanged
	}
	return nil
}
