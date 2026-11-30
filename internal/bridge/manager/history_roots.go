package manager

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
)

type historyRoot struct {
	InitialAbsent bool                             `json:"initial_absent"`
	Owner         ownership                        `json:"owner"`
	Source        string                           `json:"source,omitempty"`
	State         string                           `json:"state"`
	Retirement    *model.HistoryProtectionSnapshot `json:"retirement,omitempty"`
}
type historyRootCatalogue struct {
	Schema       int           `json:"schema"`
	IdentityHash string        `json:"identity_hash"`
	Instance     string        `json:"instance"`
	Revision     uint64        `json:"revision"`
	Roots        []historyRoot `json:"roots"`
}
type historyRootOrigin struct {
	Schema       int    `json:"schema"`
	IdentityHash string `json:"identity_hash"`
	Instance     string `json:"instance"`
	Revision     uint64 `json:"revision,omitempty"`
	Checkpoint   string `json:"checkpoint,omitempty"`
}

func (m *Manager) historyRootCataloguePath(identity string) string {
	h := sha256.Sum256([]byte("drivebridge/history-roots/v1\x00" + identity))
	return filepath.Join(m.domain, "history", "roots", hex.EncodeToString(h[:])+".json")
}
func historyRootKey(o ownership) string { return o.ConfigFile + "\x00" + o.Root }

func validateHistoryRoots(c historyRootCatalogue, identity string) error {
	if (c.Schema < 1 || c.Schema > 3) || c.IdentityHash != identity || !validID(c.Instance) || c.Revision == 0 || len(c.Roots) == 0 {
		return ErrConfig
	}
	keys := map[string]bool{}
	physical := map[string]historyRoot{}
	sources := map[string]string{}
	rootSources := map[string]string{}
	for _, root := range c.Roots {
		if err := validateInstallationOwner(root.Owner); err != nil {
			return err
		}
		if root.Owner.Scope.IdentityHash != identity || keys[historyRootKey(root.Owner)] {
			return ErrConfig
		}
		switch root.State {
		case "pending":
			if root.Source != "" || root.Retirement != nil {
				return ErrConfig
			}
		case "ready":
			if !validID(root.Source) || root.Retirement != nil {
				return ErrConfig
			}
		case "retired":
			if c.Schema != 3 || !validHistoryRootRetirement(root) {
				return ErrConfig
			}
		default:
			return ErrConfig
		}
		keys[historyRootKey(root.Owner)] = true
		if old, ok := physical[root.Owner.Root]; ok {
			if old.Owner.Scope != root.Owner.Scope {
				return model.ErrIdentityChanged
			}
			if old.State == "retired" || root.State == "retired" {
				return ErrConfig
			}
		}
		physical[root.Owner.Root] = root
		if root.Source != "" {
			if source, ok := rootSources[root.Owner.Root]; ok && source != root.Source {
				return model.ErrIdentityChanged
			}
			rootSources[root.Owner.Root] = root.Source
			if path, ok := sources[root.Source]; ok && path != root.Owner.Root {
				return model.ErrIdentityChanged
			}
			sources[root.Source] = root.Owner.Root
		}
	}
	return nil
}

// A fixed account admission precedes the catalogue's local lock. A final
// coordinator's existing exclusive ownership is reused; waiting writers never
// hold this local lock and cannot block its read-only final inventory.
func (m *Manager) withHistoryRoots(ctx context.Context, identity string, initialize bool, change func(*historyRootCatalogue) (bool, error)) (out historyRootCatalogue, err error) {
	if !filepath.IsAbs(m.domain) {
		return out, ErrConfig
	}
	ctx, release, err := platform.AdmitHistoryProtection(ctx, m.domain, identity, true)
	if err != nil {
		return out, err
	}
	defer release()
	name := m.historyRootCataloguePath(identity)
	lock, err := privateLock(name + ".lock")
	if err != nil {
		return out, err
	}
	defer lock.Close()
	ok, err := lock.TryLockContext(ctx, 5*time.Millisecond)
	if err != nil {
		return out, err
	}
	if !ok {
		return out, ErrPending
	}
	journal, err := m.loadHistoryRootLineage(ctx, identity)
	if err != nil {
		return historyRootCatalogue{}, errors.Join(ErrHistoryProtectionSnapshot, err)
	}
	var origin historyRootOrigin
	originRaw, originErr := readHistoryRootJSON(name+".origin", &origin)
	catalogueRaw, loadErr := readHistoryRootJSON(name, &out)
	bothAbsent := os.IsNotExist(originErr) && os.IsNotExist(loadErr)
	fresh := bothAbsent && journal.Tip == "" && historyRootMetadataAbsent(name)
	if fresh {
		if !initialize {
			return out, ErrHistoryProtectionSnapshot
		}
		if err = m.historyRootFirstUse(ctx, identity); err != nil {
			return historyRootCatalogue{}, errors.Join(ErrHistoryProtectionSnapshot, err)
		}
		out = historyRootCatalogue{Schema: 3, IdentityHash: identity, Instance: uuid.NewString()}
	} else if bothAbsent && journal.Tip != "" {
		out = journal.Records[journal.Tip].Catalogue
		if err = publishHistoryRootPair(name, out, journal.Tip); err != nil {
			return historyRootCatalogue{}, err
		}
	} else {
		if originErr != nil || loadErr != nil {
			return historyRootCatalogue{}, errors.Join(ErrHistoryProtectionSnapshot, originErr, loadErr)
		}
		if origin.IdentityHash != identity || origin.Instance != out.Instance || validateHistoryRoots(out, identity) != nil {
			return historyRootCatalogue{}, errors.Join(ErrHistoryProtectionSnapshot, ErrConfig)
		}
		if journal.Tip == "" {
			// Upgrade only a complete original v1 pair. Preserve its exact bytes
			// in the genesis record before publishing the new reader floor.
			if out.Schema != 1 || origin.Schema != 1 || origin.Revision != 0 || origin.Checkpoint != "" {
				return historyRootCatalogue{}, ErrHistoryProtectionSnapshot
			}
			out.Schema = 3
			journal.Tip, err = m.publishHistoryRootCheckpoint(ctx, name, out, "", catalogueRaw, originRaw)
			if err != nil {
				return historyRootCatalogue{}, err
			}
			if err = publishHistoryRootPair(name, out, journal.Tip); err != nil {
				return historyRootCatalogue{}, err
			}
		} else {
			catalogueKnown, originKnown := false, false
			for hash, record := range journal.Records {
				if out.Schema >= 2 && reflect.DeepEqual(record.Catalogue, out) || out.Schema == 1 && string(record.LegacyCatalogue) == string(catalogueRaw) {
					catalogueKnown = true
				}
				if origin.Schema >= 2 && origin.Schema == record.Catalogue.Schema && origin.Revision == record.Catalogue.Revision && origin.Checkpoint == hash || origin.Schema == 1 && string(record.LegacyOrigin) == string(originRaw) {
					originKnown = true
				}
			}
			if !catalogueKnown || !originKnown {
				return historyRootCatalogue{}, ErrHistoryProtectionSnapshot
			}
			latest := journal.Records[journal.Tip].Catalogue
			needsPublication := !reflect.DeepEqual(out, latest) || origin.Schema != latest.Schema || origin.Checkpoint != journal.Tip || journal.Head != journal.Tip
			out = latest
			// Each half must independently match original durable evidence.
			// This also resumes a crash between the two mutable replacements.
			if needsPublication {
				if err = publishHistoryRootPair(name, out, journal.Tip); err != nil {
					return historyRootCatalogue{}, err
				}
			}
		}
	}
	if out.Schema == 2 {
		// Earlier recovery may have restored a newer original v2 head than
		// the initially read mutable pair. Archive that exact restored pair.
		catalogueRaw, err = readHistoryRootJSON(name, new(historyRootCatalogue))
		if err != nil {
			return historyRootCatalogue{}, err
		}
		originRaw, err = readHistoryRootJSON(name+".origin", new(historyRootOrigin))
		if err != nil {
			return historyRootCatalogue{}, err
		}
		// The complete original chain is already mirrored. Preserve the exact
		// old pair before raising the writer floor for mirror-first publication.
		if out.Revision == ^uint64(0) {
			return historyRootCatalogue{}, ErrConfig
		}
		out.Schema = 3
		out.Revision++
		journal.Tip, err = m.publishHistoryRootCheckpoint(ctx, name, out, journal.Tip, catalogueRaw, originRaw)
		if err != nil {
			return historyRootCatalogue{}, err
		}
		if err = publishHistoryRootPair(name, out, journal.Tip); err != nil {
			return historyRootCatalogue{}, err
		}
	}
	// Keep the committed predecessor independent of the callback's mutable
	// slice; otherwise an in-place change also rewrites the validation input.
	previous := out
	previous.Roots = append([]historyRoot(nil), out.Roots...)
	pendingOwners, err := m.pendingHistoryRootOwners(ctx, out, journal)
	if err != nil {
		return historyRootCatalogue{}, errors.Join(ErrHistoryProtectionSnapshot, err)
	}
	out.Roots = append(out.Roots, pendingOwners...)
	changed := len(pendingOwners) > 0
	if change != nil {
		var callbackChanged bool
		callbackChanged, err = change(&out)
		changed = changed || callbackChanged
		if err != nil {
			return historyRootCatalogue{}, err
		}
	}
	if !changed {
		return out, ctx.Err()
	}
	if out.Revision == ^uint64(0) {
		return historyRootCatalogue{}, ErrConfig
	}
	out.Revision++
	sort.Slice(out.Roots, func(i, j int) bool { return historyRootKey(out.Roots[i].Owner) < historyRootKey(out.Roots[j].Owner) })
	if err = validateHistoryRoots(out, identity); err != nil || out.Schema != 3 {
		if err == nil {
			err = ErrConfig
		}
		return historyRootCatalogue{}, err
	}
	if !fresh && !validHistoryRootSuccessor(previous, out) {
		return historyRootCatalogue{}, ErrHistoryProtectionSnapshot
	}
	checkpoint, err := m.publishHistoryRootCheckpoint(ctx, name, out, journal.Tip, nil, nil)
	if err != nil {
		return historyRootCatalogue{}, err
	}
	if err = publishHistoryRootPair(name, out, checkpoint); err != nil {
		return historyRootCatalogue{}, err
	}
	return out, nil
}

// Registration persists intent before a Store may be opened or exposed. It
// never removes a historical root or resets a ready source when files vanish.
func (m *Manager) registerHistoryRoot(ctx context.Context, owner ownership) (historyRootCatalogue, error) {
	if err := validateInstallationOwner(owner); err != nil {
		return historyRootCatalogue{}, err
	}
	return m.withHistoryRoots(ctx, owner.Scope.IdentityHash, true, func(c *historyRootCatalogue) (bool, error) {
		if err := validateHistoryRootSourceReceipt(*c, owner); err != nil {
			return false, errors.Join(ErrHistoryProtectionSnapshot, err)
		}
		if _, present, err := readHistoryRootSourceReceipt(owner); err != nil {
			return false, err
		} else if present {
			j, err := loadHistoryRootJournal(ctx, m.historyRootLineagePath(owner.Scope.IdentityHash), owner.Scope.IdentityHash)
			if err != nil {
				return false, err
			}
			if err = validateHistoryRootReceiptGenesis(owner, j); err != nil {
				return false, err
			}
		}
		for _, root := range c.Roots {
			if root.Owner.Root == owner.Root {
				if root.Owner.Scope != owner.Scope {
					return false, model.ErrIdentityChanged
				}
				if root.State == "retired" {
					return false, ErrHistoryProtectionSnapshot
				}
			}
			if historyRootKey(root.Owner) == historyRootKey(owner) {
				if root.Owner != owner {
					return false, model.ErrIdentityChanged
				}
				return false, nil
			}
		}
		info, err := os.Stat(filepath.Join(owner.Root, "store.db"))
		if err != nil && !os.IsNotExist(err) {
			return false, err
		}
		if err == nil && (!info.Mode().IsRegular() || info.Size() == 0) {
			return false, ErrHistoryProtectionSnapshot
		}
		c.Roots = append(c.Roots, historyRoot{Owner: owner, State: "pending", InitialAbsent: os.IsNotExist(err)})
		return true, nil
	})
}

// Binding is a one-time handshake with the original protected Store source.
// A source cannot move to another physical root, even via another config.
func (m *Manager) bindHistoryRoot(ctx context.Context, owner ownership, source string) (historyRootCatalogue, error) {
	if err := validateInstallationOwner(owner); err != nil {
		return historyRootCatalogue{}, err
	}
	if !validID(source) {
		return historyRootCatalogue{}, ErrConfig
	}
	return m.withHistoryRoots(ctx, owner.Scope.IdentityHash, false, func(c *historyRootCatalogue) (bool, error) {
		index := -1
		for i, root := range c.Roots {
			if root.Source == source && root.Owner.Root != owner.Root || root.Owner.Root == owner.Root && root.Source != "" && root.Source != source {
				return false, model.ErrIdentityChanged
			}
			if historyRootKey(root.Owner) == historyRootKey(owner) {
				if root.Owner != owner {
					return false, model.ErrIdentityChanged
				}
				index = i
			}
		}
		if index < 0 {
			return false, ErrConfig
		}
		switch c.Roots[index].State {
		case "ready":
			return false, nil
		case "retired":
			return false, ErrHistoryProtectionSnapshot
		}
		c.Roots[index].Source, c.Roots[index].State = source, "ready"
		return true, nil
	})
}

func (m *Manager) historyRootSnapshot(ctx context.Context, identity string) (historyRootCatalogue, error) {
	return m.withHistoryRoots(ctx, identity, false, nil)
}
