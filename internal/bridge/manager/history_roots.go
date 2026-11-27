package manager

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
)

type historyRoot struct {
	InitialAbsent bool      `json:"initial_absent"`
	Owner         ownership `json:"owner"`
	Source        string    `json:"source,omitempty"`
	State         string    `json:"state"`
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
}

func (m *Manager) historyRootCataloguePath(identity string) string {
	h := sha256.Sum256([]byte("drivebridge/history-roots/v1\x00" + identity))
	return filepath.Join(m.domain, "history", "roots", hex.EncodeToString(h[:])+".json")
}
func historyRootKey(o ownership) string { return o.ConfigFile + "\x00" + o.Root }

func validateHistoryRoots(c historyRootCatalogue, identity string) error {
	if c.Schema != 1 || c.IdentityHash != identity || !validID(c.Instance) || c.Revision == 0 || len(c.Roots) == 0 {
		return ErrConfig
	}
	keys := map[string]bool{}
	physical := map[string]ownership{}
	sources := map[string]string{}
	rootSources := map[string]string{}
	for _, root := range c.Roots {
		if err := validateInstallationOwner(root.Owner); err != nil {
			return err
		}
		if root.Owner.Scope.IdentityHash != identity || keys[historyRootKey(root.Owner)] || root.State != "pending" && root.State != "ready" || root.State == "pending" && root.Source != "" || root.State == "ready" && !validID(root.Source) {
			return ErrConfig
		}
		keys[historyRootKey(root.Owner)] = true
		if old, ok := physical[root.Owner.Root]; ok && old.Scope != root.Owner.Scope {
			return model.ErrIdentityChanged
		}
		physical[root.Owner.Root] = root.Owner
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
	read := func(path string, v any) error {
		if err := platform.CheckNoSymlinks(path); err != nil {
			return err
		}
		info, err := os.Stat(path)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Size() > 32<<20 {
			return ErrConfig
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if json.Unmarshal(raw, v) != nil {
			return ErrConfig
		}
		return nil
	}
	var origin historyRootOrigin
	originErr := read(name+".origin", &origin)
	loadErr := read(name, &out)
	fresh := os.IsNotExist(originErr) && os.IsNotExist(loadErr)
	if fresh {
		if !initialize {
			return out, ErrHistoryProtectionSnapshot
		}
		out = historyRootCatalogue{Schema: 1, IdentityHash: identity, Instance: uuid.NewString()}
	} else {
		if originErr != nil || loadErr != nil {
			return historyRootCatalogue{}, errors.Join(ErrHistoryProtectionSnapshot, originErr, loadErr)
		}
		if origin.Schema != 1 || origin.IdentityHash != identity || origin.Instance != out.Instance {
			return historyRootCatalogue{}, errors.Join(ErrHistoryProtectionSnapshot, ErrConfig)
		}
		if err = validateHistoryRoots(out, identity); err != nil {
			return historyRootCatalogue{}, errors.Join(ErrHistoryProtectionSnapshot, err)
		}
	}
	changed := false
	if change != nil {
		changed, err = change(&out)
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
	if err = validateHistoryRoots(out, identity); err != nil {
		return historyRootCatalogue{}, err
	}
	raw, err := json.Marshal(out)
	if err != nil || len(raw) >= 32<<20 {
		return historyRootCatalogue{}, errors.Join(ErrConfig, err)
	}
	if err = ctx.Err(); err != nil {
		return historyRootCatalogue{}, err
	}
	if fresh {
		// Persist an immutable identity before the first catalogue. A missing or
		// replaced known catalogue cannot be reinitialized as an empty inventory.
		origin = historyRootOrigin{Schema: 1, IdentityHash: identity, Instance: out.Instance}
		if err = atomicJSON(name+".origin", origin); err != nil {
			return historyRootCatalogue{}, err
		}
	}
	if err = atomicJSON(name, out); err != nil {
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
		for _, root := range c.Roots {
			if root.Owner.Root == owner.Root && root.Owner.Scope != owner.Scope {
				return false, model.ErrIdentityChanged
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
		if c.Roots[index].State == "ready" {
			return false, nil
		}
		c.Roots[index].Source, c.Roots[index].State = source, "ready"
		return true, nil
	})
}

func (m *Manager) historyRootSnapshot(ctx context.Context, identity string) (historyRootCatalogue, error) {
	return m.withHistoryRoots(ctx, identity, false, nil)
}
