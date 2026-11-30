package manager

import (
	"context"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/rclone/rclone/internal/bridge/store"
)

func (m *Manager) historyRootLineagePath(identity string) string {
	return filepath.Join(m.domain, "history-root-lineage", filepath.Base(m.historyRootCataloguePath(identity)))
}

// Both journals use the original account admission and primary fixed local
// lock. A prepared mirror successor is conservative membership, not completion
// of any provider operation. Never pick the shorter of two valid histories.
func historyRootJournalContains(full, prefix historyRootJournal) bool {
	for hash := range prefix.Records {
		if _, ok := full.Records[hash]; !ok {
			return false
		}
	}
	return true
}

func copyHistoryRootJournal(ctx context.Context, source, target string, j historyRootJournal) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var anchor, head historyRootWitness
	anchorRaw, err := readHistoryRootJSON(source+".anchor", &anchor)
	if err != nil {
		return err
	}
	if _, err = readHistoryRootJSON(source+".head", &head); err != nil {
		return err
	}
	genesis, ok := j.Records[anchor.Checkpoint]
	if !ok || genesis.Previous != "" || !validRootWitness(anchor, genesis.Catalogue, anchor.Checkpoint) {
		return ErrHistoryProtectionSnapshot
	}
	committed, ok := j.Records[head.Checkpoint]
	if !ok || !validRootWitness(head, committed.Catalogue, head.Checkpoint) {
		return ErrHistoryProtectionSnapshot
	}
	proofRaw, err := readRootRecoveryRecords(ctx, source, j.Records[j.Tip].Catalogue.IdentityHash)
	if err != nil {
		return err
	}
	if len(proofRaw) != len(j.Records) {
		return ErrHistoryProtectionSnapshot
	}
	for hash := range j.Records {
		if _, ok := proofRaw[hash]; !ok {
			return ErrHistoryProtectionSnapshot
		}
	}
	if err = persistRootRecoveryPlan(ctx, target, j.Records[j.Tip].Catalogue.IdentityHash, proofRaw); err != nil {
		return err
	}
	targetRaw, err := readRootRecoveryRecords(ctx, target, j.Records[j.Tip].Catalogue.IdentityHash)
	if err != nil {
		return err
	}
	for hash := range targetRaw {
		if _, ok := proofRaw[hash]; !ok {
			return ErrHistoryProtectionSnapshot
		}
	}
	for hash := range j.Records {
		if err := ctx.Err(); err != nil {
			return err
		}
		path := filepath.Join(source+".checkpoints", hash+".json")
		var record historyRootCheckpoint
		raw, err := readHistoryRootJSON(path, &record)
		if err != nil || historyRootDigest(raw) != hash {
			return errors.Join(ErrHistoryProtectionSnapshot, err)
		}
		if _, err = immutableHistoryRootBytes(filepath.Join(target+".checkpoints", hash+".json"), raw); err != nil {
			return err
		}
	}
	if _, err = immutableHistoryRootBytes(target+".anchor", anchorRaw); err != nil {
		return err
	}
	c := j.Records[j.Tip].Catalogue
	return atomicJSON(target+".head", historyRootWitness{Schema: 1, IdentityHash: c.IdentityHash, Instance: c.Instance, Revision: c.Revision, Checkpoint: j.Tip})
}

func (m *Manager) loadHistoryRootLineage(ctx context.Context, identity string) (historyRootJournal, error) {
	name, mirror := m.historyRootCataloguePath(identity), m.historyRootLineagePath(identity)
	if err := m.recoverHistoryRootJournal(ctx, name, mirror, identity); err != nil {
		return historyRootJournal{}, err
	}
	if err := m.recoverHistoryRootJournal(ctx, mirror, name, identity); err != nil {
		return historyRootJournal{}, err
	}
	primary, err := loadHistoryRootJournal(ctx, name, identity)
	if err != nil {
		return primary, err
	}
	independent, err := loadHistoryRootJournal(ctx, mirror, identity)
	if err != nil {
		return primary, err
	}
	if independent.Tip == "" {
		if primary.Tip == "" {
			return primary, nil
		}
		if primary.Records[primary.Tip].Catalogue.Schema >= 3 {
			return primary, ErrHistoryProtectionSnapshot
		}
		// Only a complete original old-floor chain may bootstrap the new
		// independent witness. Its exact original records remain unchanged.
		if err = copyHistoryRootJournal(ctx, name, mirror, primary); err != nil {
			return primary, err
		}
		return primary, nil
	}
	if !historyRootJournalContains(independent, primary) {
		if primary.Tip == "" || primary.Records[primary.Tip].Catalogue.Schema >= 3 || !historyRootJournalContains(primary, independent) {
			return primary, ErrHistoryProtectionSnapshot
		}
		if err = copyHistoryRootJournal(ctx, name, mirror, primary); err != nil {
			return primary, err
		}
		return primary, nil
	}
	if primary.Tip != independent.Tip {
		if _, err = m.pendingHistoryRootOwners(ctx, independent.Records[independent.Tip].Catalogue, independent); err != nil {
			return primary, errors.Join(ErrHistoryProtectionSnapshot, err)
		}
		if err = copyHistoryRootJournal(ctx, mirror, name, independent); err != nil {
			return primary, err
		}
		return independent, nil
	}
	return primary, nil
}

func (m *Manager) publishHistoryRootCheckpoint(ctx context.Context, name string, c historyRootCatalogue, previous string, legacy, origin []byte) (string, error) {
	hash, err := publishHistoryRootCheckpoint(ctx, m.historyRootLineagePath(c.IdentityHash), c, previous, legacy, origin)
	if err != nil {
		return "", err
	}
	primary, err := publishHistoryRootCheckpoint(ctx, name, c, previous, legacy, origin)
	if err != nil {
		return "", err
	}
	if primary != hash {
		return "", ErrHistoryProtectionSnapshot
	}
	return hash, nil
}

type historyRootSourceReceipt struct {
	Schema   int         `json:"schema"`
	Root     string      `json:"root"`
	Scope    store.Scope `json:"scope"`
	Source   string      `json:"source"`
	Instance string      `json:"instance"`
	Genesis  string      `json:"genesis"`
}

func historyRootSourceReceiptPath(root string) string {
	return filepath.Join(root, "history-root-source.json")
}

func readHistoryRootSourceReceipt(owner ownership) (historyRootSourceReceipt, bool, error) {
	var receipt historyRootSourceReceipt
	_, err := readHistoryRootJSON(historyRootSourceReceiptPath(owner.Root), &receipt)
	if os.IsNotExist(err) {
		return receipt, false, nil
	}
	if err != nil {
		return receipt, true, err
	}
	hash, hashErr := hex.DecodeString(receipt.Genesis)
	if receipt.Schema != 1 || receipt.Root != owner.Root || receipt.Scope != owner.Scope || !validID(receipt.Source) || !validID(receipt.Instance) || hashErr != nil || len(hash) != 32 || strings.ToLower(receipt.Genesis) != receipt.Genesis {
		return receipt, true, ErrHistoryProtectionSnapshot
	}
	return receipt, true, nil
}

// This is counterevidence to first initialization, not a complete global source
// roster. Read original owner facts without opening any config, DB or key.
func (m *Manager) recordedHistoryRootOwners(ctx context.Context, identity string) ([]ownership, error) {
	root := filepath.Join(m.domain, "worker-state")
	if err := platform.CheckNoSymlinks(root); err != nil {
		return nil, err
	}
	dirs, err := os.ReadDir(root)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []ownership
	total := 0
	for _, dir := range dirs {
		if err = ctx.Err(); err != nil {
			return nil, err
		}
		decoded, e := hex.DecodeString(dir.Name())
		if e != nil || len(decoded) != 32 || dir.Name() != strings.ToLower(dir.Name()) || !dir.IsDir() || dir.Type()&os.ModeSymlink != 0 {
			return nil, ErrConfig
		}
		path := filepath.Join(root, dir.Name())
		entries, e := os.ReadDir(path)
		if e != nil {
			return nil, e
		}
		for _, entry := range entries {
			if !strings.HasSuffix(entry.Name(), ".json") {
				continue
			}
			var owner ownership
			raw, e := readHistoryRootJSON(filepath.Join(path, entry.Name()), &owner)
			if e != nil {
				return nil, e
			}
			total += len(raw)
			if len(raw) > 64<<10 || total > 32<<20 || validateInstallationOwner(owner) != nil || hashPath(owner.ConfigFile) != dir.Name() || entry.Name() != string(owner.Scope.MountID)+"-"+hashPath(owner.Root)+".json" {
				return nil, ErrConfig
			}
			if owner.Scope.IdentityHash == identity {
				out = append(out, owner)
			}
		}
	}
	return out, nil
}

func (m *Manager) historyRootFirstUse(ctx context.Context, identity string) error {
	owners, err := m.recordedHistoryRootOwners(ctx, identity)
	if err != nil {
		return err
	}
	for _, owner := range owners {
		_, present, e := readHistoryRootSourceReceipt(owner)
		if e != nil {
			return e
		}
		if present {
			return ErrHistoryProtectionSnapshot
		}
	}
	return nil
}

// Modern producer receipts are independent counterevidence to a rewound
// catalogue. Receipt-less historical owner facts are retained as pending, never
// guessed ready or used as permission to create an absent old database.
func (m *Manager) pendingHistoryRootOwners(ctx context.Context, c historyRootCatalogue, j historyRootJournal) ([]historyRoot, error) {
	owners, err := m.recordedHistoryRootOwners(ctx, c.IdentityHash)
	if err != nil {
		return nil, err
	}
	var pending []historyRoot
	for _, owner := range owners {
		_, present, err := readHistoryRootSourceReceipt(owner)
		if err != nil {
			return nil, err
		}
		found := false
		for _, root := range c.Roots {
			if root.Owner.Root == owner.Root && root.Owner.Scope != owner.Scope {
				return nil, ErrHistoryProtectionSnapshot
			}
			if historyRootKey(root.Owner) == historyRootKey(owner) {
				if root.Owner != owner {
					return nil, ErrHistoryProtectionSnapshot
				}
				found = true
			}
		}
		if present {
			if !found {
				return nil, ErrHistoryProtectionSnapshot
			}
			if err = validateHistoryRootSourceReceipt(c, owner); err != nil {
				return nil, err
			}
			if err = validateHistoryRootReceiptGenesis(owner, j); err != nil {
				return nil, err
			}
		} else if !found {
			pending = append(pending, historyRoot{Owner: owner, State: "pending", InitialAbsent: false})
		}
	}
	return pending, nil
}

func (m *Manager) ensureHistoryRootSourceReceipt(ctx context.Context, owner ownership, source string) error {
	// Keep the original producer open and account admitted; the local lock
	// makes catalogue, genesis and receipt publication one consistent handshake.
	_, err := m.withHistoryRoots(ctx, owner.Scope.IdentityHash, false, func(c *historyRootCatalogue) (bool, error) {
		bound := false
		for _, r := range c.Roots {
			if r.Owner == owner && r.State == "ready" && r.Source == source {
				bound = true
				break
			}
		}
		if !bound {
			return false, ErrHistoryProtectionSnapshot
		}
		j, err := loadHistoryRootJournal(ctx, m.historyRootLineagePath(owner.Scope.IdentityHash), owner.Scope.IdentityHash)
		if err != nil || j.Tip == "" || j.Records[j.Tip].Catalogue.Instance != c.Instance {
			return false, errors.Join(ErrHistoryProtectionSnapshot, err)
		}
		var genesis string
		for hash, record := range j.Records {
			if record.Previous == "" {
				genesis = hash
			}
		}
		receipt := historyRootSourceReceipt{Schema: 1, Root: owner.Root, Scope: owner.Scope, Source: source, Instance: c.Instance, Genesis: genesis}
		_, err = immutableHistoryRootJSON(historyRootSourceReceiptPath(owner.Root), receipt)
		return false, err
	})
	return err
}

func validateHistoryRootSourceReceipt(c historyRootCatalogue, owner ownership) error {
	r, present, err := readHistoryRootSourceReceipt(owner)
	if err != nil {
		return err
	}
	if !present {
		return nil
	}
	if c.Instance != r.Instance {
		return ErrHistoryProtectionSnapshot
	}
	for _, root := range c.Roots {
		if root.Owner.Root == owner.Root && root.Owner.Scope == owner.Scope && (root.State == "ready" || root.State == "retired") && root.Source == r.Source {
			return nil
		}
	}
	return ErrHistoryProtectionSnapshot
}

// A receipt's genesis belongs to the original independent journal, not a newly
// chosen catalogue which happens to copy an old source ID.
func validateHistoryRootReceiptGenesis(owner ownership, j historyRootJournal) error {
	r, present, err := readHistoryRootSourceReceipt(owner)
	if err != nil || !present {
		return err
	}
	record, ok := j.Records[r.Genesis]
	if !ok || record.Previous != "" || record.Catalogue.Instance != r.Instance {
		return ErrHistoryProtectionSnapshot
	}
	return nil
}
