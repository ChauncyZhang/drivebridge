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
	"sort"

	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/auth"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
)

type AIRootWitness struct {
	Kind   string `json:"kind"`
	SHA256 string `json:"sha256"`
}

type AIAccountHint struct {
	AIRootWitness
	ProfileID    model.ProfileID `json:"profile_id"`
	IdentityHash string          `json:"identity_hash"`
}

// A candidate is observed metadata, never repository/source ownership or a
// complete historical account roster. Conflicting epochs are retained, not
// resolved by trusting the current config. A live database is only stat'ed.
type AIRootCandidate struct {
	ConfigFile        string          `json:"config_file"`
	Root              string          `json:"root"`
	State             string          `json:"state"`
	Witnesses         []AIRootWitness `json:"witnesses"`
	AccountHints      []AIAccountHint `json:"account_hints"`
	AmbiguousAccounts bool            `json:"ambiguous_accounts,omitempty"`
}

type AIConfigObservation struct {
	ConfigFile string `json:"config_file"`
	SHA256     string `json:"sha256"`
	State      string `json:"state,omitempty"`
}

type AIRootDiscovery struct {
	References   auth.ReferenceInventory  `json:"references"`
	Configs      []AIConfigObservation    `json:"configs"`
	Roots        []AIRootCandidate        `json:"roots"`
	HistoryRoots []HistoryRootObservation `json:"history_roots,omitempty"`
}

func aiRootDigest(value any) string {
	raw, _ := json.Marshal(value)
	h := sha256.Sum256(raw)
	return hex.EncodeToString(h[:])
}

func aiRootState(root string) (string, error) {
	if err := platform.CheckNoSymlinks(root); err != nil {
		return "", err
	}
	info, err := os.Lstat(root)
	if os.IsNotExist(err) {
		return "missing", nil
	}
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", ErrConfig
	}
	path := filepath.Join(root, "ai.db")
	info, err = os.Lstat(path)
	if err == nil {
		if !info.Mode().IsRegular() || info.Size() == 0 {
			return "", ErrHistoryProtectionSnapshot
		}
		return "unverified_database", nil
	}
	if !os.IsNotExist(err) {
		return "", err
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return "", err
	}
	if len(entries) != 0 {
		return "orphaned_metadata", nil
	}
	return "empty", nil
}

// knownAIRootCandidates joins known config/reference and original worker
// metadata without opening any AI/Store database or creating missing state.
// The caller supplies the outer lifecycle ownership if it needs stability.
// It deliberately makes no Complete claim: historic AI-only StateDir moves,
// source-only/probe roots and missing root-catalogue provenance still need the
// durable global roster and original-source handshake before protected startup.
func (m *Manager) knownAIRootCandidates(ctx context.Context) (AIRootDiscovery, error) {
	roster, err := m.readAIRootRoster(ctx)
	if err != nil {
		return AIRootDiscovery{}, err
	}
	refs, err := auth.ReadReferenceInventory(ctx, m.domain)
	if err != nil {
		return AIRootDiscovery{}, err
	}
	files, err := m.installationConfigsFromReferences(ctx, refs)
	if err != nil {
		return AIRootDiscovery{}, err
	}
	catalogues, err := m.observeHistoryRootCatalogues(ctx)
	if err != nil {
		return AIRootDiscovery{}, err
	}
	originalFiles := append([]string(nil), files...)
	originalSet := map[string]bool{}
	allFiles := map[string]bool{}
	for _, file := range files {
		originalSet[file] = true
		allFiles[file] = true
	}
	for _, catalogue := range catalogues.Catalogues {
		for _, root := range catalogue.Catalogue.Roots {
			allFiles[root.Owner.ConfigFile] = true
		}
	}
	for _, root := range roster.Roots {
		allFiles[root.ConfigFile] = true
	}
	files = nil
	for file := range allFiles {
		files = append(files, file)
	}
	sort.Strings(files)
	out := AIRootDiscovery{References: refs}
	roots := map[string]*AIRootCandidate{}
	configs := map[string][]byte{}
	owners := map[string]string{}
	add := func(file, state string, witness AIRootWitness, hint *AIAccountHint) {
		root := filepath.Join(state, "ai", hashConfig(file))
		key := file + "\x00" + root
		candidate := roots[key]
		if candidate == nil {
			candidate = &AIRootCandidate{ConfigFile: file, Root: root}
			roots[key] = candidate
		}
		found := false
		for _, old := range candidate.Witnesses {
			found = found || old == witness
		}
		if !found {
			candidate.Witnesses = append(candidate.Witnesses, witness)
		}
		if hint != nil {
			for _, old := range candidate.AccountHints {
				if old == *hint {
					return
				}
				if old.ProfileID == hint.ProfileID && old.IdentityHash != hint.IdentityHash {
					candidate.AmbiguousAccounts = true
				}
			}
			candidate.AccountHints = append(candidate.AccountHints, *hint)
		}
	}
	for _, catalogue := range catalogues.Catalogues {
		out.HistoryRoots = append(out.HistoryRoots, catalogue.Observation)
		w := AIRootWitness{Kind: "history_root_catalogue", SHA256: catalogue.Observation.SHA256}
		for _, root := range catalogue.Catalogue.Roots {
			owner := root.Owner
			add(owner.ConfigFile, filepath.Dir(filepath.Dir(owner.Root)), w, &AIAccountHint{AIRootWitness: w, ProfileID: owner.Scope.ProfileID, IdentityHash: owner.Scope.IdentityHash})
		}
	}
	for _, root := range roster.Roots {
		w := AIRootWitness{Kind: "ai_root_roster", SHA256: roster.Head}
		state := filepath.Dir(filepath.Dir(root.Root))
		add(root.ConfigFile, state, w, nil)
		for _, scope := range []*ai.RepositoryScope{root.Header.Scope, root.Header.Membership} {
			if scope != nil {
				for _, account := range scope.Accounts {
					add(root.ConfigFile, state, w, &AIAccountHint{AIRootWitness: w, ProfileID: account.ProfileID, IdentityHash: account.IdentityHash})
				}
			}
		}
	}
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return AIRootDiscovery{}, err
		}
		if err := installationRegular(file); err != nil {
			if !originalSet[file] && errors.Is(err, os.ErrNotExist) {
				configs[file] = nil
				out.Configs = append(out.Configs, AIConfigObservation{ConfigFile: file, State: "missing_historical"})
				continue
			}
			return AIRootDiscovery{}, err
		}
		raw, err := os.ReadFile(file)
		if err != nil {
			return AIRootDiscovery{}, err
		}
		paths, err := config.DefaultPaths()
		if err != nil {
			return AIRootDiscovery{}, err
		}
		paths.ConfigFile = file
		c, err := config.DecodeWithPaths(paths, raw)
		if err != nil {
			return AIRootDiscovery{}, err
		}
		if c.StateDir != "" {
			paths.StateDir = c.StateDir
		}
		configs[file] = raw
		h := sha256.Sum256(raw)
		witness := AIRootWitness{Kind: "config", SHA256: hex.EncodeToString(h[:])}
		out.Configs = append(out.Configs, AIConfigObservation{ConfigFile: file, SHA256: witness.SHA256, State: "present"})
		add(file, paths.StateDir, witness, nil)
		for _, ref := range refs.References {
			if filepath.Clean(ref.ConfigFile) == file {
				w := AIRootWitness{Kind: "verified_reference", SHA256: refs.SHA256}
				add(file, paths.StateDir, w, &AIAccountHint{AIRootWitness: w, ProfileID: ref.ProfileID, IdentityHash: ref.IdentityHash})
			}
		}
		other := &Manager{domain: m.domain, options: Options{ConfigFile: file}}
		recorded, err := other.owners(ctx)
		if err != nil {
			return AIRootDiscovery{}, err
		}
		owners[file] = aiRootDigest(recorded)
		for _, owner := range recorded {
			if err := validateInstallationOwner(owner); err != nil {
				return AIRootDiscovery{}, err
			}
			w := AIRootWitness{Kind: "recorded_worker", SHA256: aiRootDigest(owner)}
			add(file, filepath.Dir(filepath.Dir(owner.Root)), w, &AIAccountHint{AIRootWitness: w, ProfileID: owner.Scope.ProfileID, IdentityHash: owner.Scope.IdentityHash})
		}
	}
	for _, candidate := range roots {
		if err := ctx.Err(); err != nil {
			return AIRootDiscovery{}, err
		}
		candidate.State, err = aiRootState(candidate.Root)
		if err != nil {
			return AIRootDiscovery{}, err
		}
		sort.Slice(candidate.Witnesses, func(i, j int) bool {
			return aiRootDigest(candidate.Witnesses[i]) < aiRootDigest(candidate.Witnesses[j])
		})
		sort.Slice(candidate.AccountHints, func(i, j int) bool {
			return aiRootDigest(candidate.AccountHints[i]) < aiRootDigest(candidate.AccountHints[j])
		})
		out.Roots = append(out.Roots, *candidate)
	}
	sort.Slice(out.Roots, func(i, j int) bool {
		return out.Roots[i].ConfigFile+"\x00"+out.Roots[i].Root < out.Roots[j].ConfigFile+"\x00"+out.Roots[j].Root
	})
	// Join only observations from the same actual metadata generations. The
	// later protected-source handshake must still revalidate them under its
	// original owner/fence rather than treating these hints as authorization.
	for file, before := range configs {
		if before == nil {
			if _, err := os.Lstat(file); !os.IsNotExist(err) {
				return AIRootDiscovery{}, ErrInstanceChanged
			}
			continue
		}
		after, err := os.ReadFile(file)
		if err != nil {
			return AIRootDiscovery{}, err
		}
		other := &Manager{domain: m.domain, options: Options{ConfigFile: file}}
		current, err := other.owners(ctx)
		if err != nil {
			return AIRootDiscovery{}, err
		}
		if !bytes.Equal(before, after) || owners[file] != aiRootDigest(current) {
			return AIRootDiscovery{}, ErrInstanceChanged
		}
	}
	current, err := auth.ReadReferenceInventory(ctx, m.domain)
	if err != nil {
		return AIRootDiscovery{}, err
	}
	if refs.Present != current.Present || refs.SHA256 != current.SHA256 {
		return AIRootDiscovery{}, ErrInstanceChanged
	}
	currentFiles, err := m.installationConfigsFromReferences(ctx, current)
	if err != nil {
		return AIRootDiscovery{}, err
	}
	if aiRootDigest(originalFiles) != aiRootDigest(currentFiles) {
		return AIRootDiscovery{}, ErrInstanceChanged
	}
	if err = m.recheckHistoryRootObservation(ctx, catalogues); err != nil {
		return AIRootDiscovery{}, err
	}
	afterRoster, err := m.readAIRootRoster(ctx)
	if err != nil {
		return AIRootDiscovery{}, err
	}
	if afterRoster.Head != roster.Head {
		return AIRootDiscovery{}, ErrInstanceChanged
	}
	return out, nil
}
