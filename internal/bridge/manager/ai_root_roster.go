package manager

import (
	"context"
	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/platform"
	"os"
	"sort"
)

type AIRootInventoryScan struct {
	Request   ai.RepositoryBootstrapRequest   `json:"request"`
	Snapshot  ai.RepositoryBootstrap          `json:"snapshot"`
	Next      *ai.RepositoryInventoryPosition `json:"next,omitempty"`
	PageHead  string                          `json:"page_head,omitempty"`
	Digest    string                          `json:"digest"`
	Rows      uint64                          `json:"rows"`
	Exhausted bool                            `json:"exhausted"`
}
type AIRootInventoryState struct {
	ConfigFile   string                              `json:"config_file"`
	Root         string                              `json:"root"`
	FileIdentity string                              `json:"file_identity"`
	Source       string                              `json:"source,omitempty"`
	HighRevision uint64                              `json:"high_revision"`
	Header       ai.RepositoryBootstrap              `json:"header"`
	State        string                              `json:"state"`
	LastError    string                              `json:"last_error,omitempty"`
	AliasOf      string                              `json:"alias_of,omitempty"`
	Scan         *AIRootInventoryScan                `json:"scan,omitempty"`
	Seal         *AIRootInventoryScan                `json:"seal,omitempty"`
	DailyCharges map[string]originalDailyChargeFloor `json:"daily_charges,omitempty"`
	CycleCharges map[string]originalCycleChargeFloor `json:"cycle_charges,omitempty"`
	EntryCycles  map[string]originalEntryCycleFloor  `json:"entry_cycles,omitempty"`
}
type AIRootRoster struct {
	Present  bool                   `json:"present"`
	Instance string                 `json:"instance,omitempty"`
	Revision uint64                 `json:"revision"`
	Head     string                 `json:"head,omitempty"`
	Roots    []AIRootInventoryState `json:"roots"`
}

func (m *Manager) readAIRootRoster(ctx context.Context) (AIRootRoster, error) {
	j, err := m.loadAIRootJournal(ctx)
	return j.Roster, err
}

func (m *Manager) writeAIRootObservation(ctx context.Context, j aiRosterJournal, state AIRootInventoryState, page *aiRosterPage) error {
	if m.startLease == nil {
		return ErrConfig
	}
	release, err := m.startLease(ctx)
	if err != nil {
		return err
	}
	defer release()
	ids := map[string]bool{}
	for _, scope := range []*ai.RepositoryScope{state.Header.Scope, state.Header.Membership} {
		if scope != nil {
			for _, a := range scope.Accounts {
				ids[a.IdentityHash] = true
			}
		}
	}
	ordered := make([]string, 0, len(ids))
	for id := range ids {
		ordered = append(ordered, id)
	}
	sort.Strings(ordered)
	for _, id := range ordered {
		var done func()
		ctx, done, err = platform.AdmitHistoryProtection(ctx, m.domain, id, true)
		if err != nil {
			return err
		}
		defer done()
	}
	ctx, done, err := platform.AdmitAIRepositoryProtection(ctx, m.domain, hashConfig(state.ConfigFile), true)
	if err != nil {
		return err
	}
	defer done()
	done, err = platform.AcquireAIRootRosterProtection(ctx, m.domain, false)
	if err != nil {
		return err
	}
	defer done()
	current, err := m.loadAIRootJournal(ctx)
	if err != nil {
		return err
	}
	if current.Roster.Head != j.Roster.Head {
		return ErrInstanceChanged
	}
	return m.publishAIRootObservationLocked(ctx, current, state, page)
}

// The caller holds the root-roster publication lock.
func (m *Manager) publishAIRootObservationLocked(ctx context.Context, current aiRosterJournal, state AIRootInventoryState, page *aiRosterPage) error {
	key := aiRosterRootKey(state.ConfigFile, state.Root)
	found := false
	record := aiRosterRecord{Schema: 1, Instance: current.Roster.Instance, Revision: current.Roster.Revision + 1, Previous: current.Roster.Head, Roots: append([]AIRootInventoryState(nil), current.Roster.Roots...)}
	if record.Instance == "" {
		record.Instance = uuid.NewString()
	}
	for i, old := range record.Roots {
		if aiRosterRootKey(old.ConfigFile, old.Root) == key {
			record.Roots[i] = state
			found = true
		}
	}
	newKey := ""
	if !found {
		record.Roots = append(record.Roots, state)
		newKey = key
		if _, err := os.Lstat(aiRosterReceipt(state.Root)); err == nil {
			return ErrAIRootRosterIntegrity
		} else if !os.IsNotExist(err) {
			return err
		}
	}
	sort.Slice(record.Roots, func(i, k int) bool {
		return aiRosterRootKey(record.Roots[i].ConfigFile, record.Roots[i].Root) < aiRosterRootKey(record.Roots[k].ConfigFile, record.Roots[k].Root)
	})
	if !validAIRosterMember(state, record.Instance) {
		return ErrAIRootRosterIntegrity
	}
	return m.publishAIRootJournal(ctx, current, record, page, newKey)
}

func (m *Manager) scanAIRepositoryRoot(ctx context.Context, candidate AIRootCandidate, limit int) (AIRootInventoryState, error) {
	if limit < 1 || limit > 500 {
		return AIRootInventoryState{}, ErrConfig
	}
	j, err := m.loadAIRootJournal(ctx)
	if err != nil {
		return AIRootInventoryState{}, err
	}
	key := aiRosterRootKey(candidate.ConfigFile, candidate.Root)
	var prior *AIRootInventoryState
	for _, s := range j.Roster.Roots {
		if aiRosterRootKey(s.ConfigFile, s.Root) == key {
			copy := s
			prior = &copy
		}
	}
	request := ai.RepositoryBootstrapRequest{Root: candidate.Root, ConfigID: hashConfig(candidate.ConfigFile), Fence: uuid.NewString()}
	if prior != nil {
		request.ExpectedSource = prior.Source
		if prior.Scan != nil && !prior.Scan.Exhausted {
			request = prior.Scan.Request
		}
	}
	original, err := m.resolveAIRepositoryBootstrap(ctx, candidate, request)
	if err != nil {
		return AIRootInventoryState{}, err
	}
	header := original.Header
	if !aiRosterHash(header.FileIdentity) {
		return AIRootInventoryState{}, ErrAIRootRosterIntegrity
	}
	state := AIRootInventoryState{ConfigFile: candidate.ConfigFile, Root: candidate.Root, FileIdentity: header.FileIdentity, Source: header.Source, HighRevision: header.Revision, Header: header, State: "scanning"}
	if prior != nil {
		if !prior.bindsOriginal(header) {
			return AIRootInventoryState{}, ErrAIRootRosterIntegrity
		}
		state.Seal = prior.Seal
		state.DailyCharges = prior.DailyCharges
		state.CycleCharges = prior.CycleCharges
		state.EntryCycles = prior.EntryCycles
		state.AliasOf = prior.AliasOf
	}
	for _, other := range j.Roster.Roots {
		otherKey := aiRosterRootKey(other.ConfigFile, other.Root)
		if other.AliasOf != "" {
			continue
		}
		if otherKey != key && (other.FileIdentity == header.FileIdentity || header.Source != "" && other.Source == header.Source) {
			state.AliasOf = otherKey
			state.State = "waiting_alias"
			state.LastError = "original_source_alias"
			if err = m.writeAIRootObservation(ctx, j, state, nil); err != nil {
				return AIRootInventoryState{}, err
			}
			return AIRootInventoryState{}, ErrAIRootRosterIntegrity
		}
	}
	scan := &AIRootInventoryScan{Request: request, Snapshot: header, Digest: aiRootDigest("original_ai_inventory_v1")}
	if prior != nil && prior.Scan != nil && !prior.Scan.Exhausted && aiRootDigest(prior.Scan.Snapshot) == aiRootDigest(header) {
		copy := *prior.Scan
		scan = &copy
	}
	pageRequest := ai.RepositoryInventoryRequest{Bootstrap: scan.Request, Snapshot: scan.Snapshot, After: scan.Next, Limit: limit}
	page, err := m.resolveAIRepositoryInventory(ctx, candidate, original, pageRequest)
	if err != nil {
		return AIRootInventoryState{}, err
	}
	pageRecord := &aiRosterPage{Schema: 1, Previous: scan.PageHead, Request: pageRequest, Page: page}
	scan.PageHead = aiRootDigest(pageRecord)
	scan.Next = page.Next
	scan.Exhausted = page.Exhausted
	for _, row := range page.Rows {
		scan.Digest = aiRosterRowDigest(scan.Digest, row)
		scan.Rows++
	}
	state.Scan = scan
	var conflict error
	if scan.Exhausted {
		if state.Seal != nil && state.Seal.Snapshot.Revision == scan.Snapshot.Revision && state.Seal.Digest != scan.Digest {
			state.State = "waiting_integrity"
			state.LastError = "inventory_digest_mismatch"
			conflict = ErrAIRootRosterIntegrity
		} else {
			state.Seal = scan
			state.State = "observed"
		}
	}
	if err = m.writeAIRootObservation(ctx, j, state, pageRecord); err != nil {
		return AIRootInventoryState{}, err
	}
	if conflict != nil {
		return AIRootInventoryState{}, conflict
	}
	return state, nil
}

func (prior AIRootInventoryState) bindsOriginal(header ai.RepositoryBootstrap) bool {
	boundSource := prior.Source == header.Source || prior.Source == "" && header.Source != "" &&
		prior.Seal != nil && header.OriginObservationSHA256 == aiRootDigest(prior.Seal.Snapshot)
	return boundSource && header.FileIdentity == prior.FileIdentity && header.Revision >= prior.HighRevision &&
		(prior.Source == "" || header.ScopeHash == prior.Header.ScopeHash) && retainsAIChargeMembership(prior.Header, header) &&
		(prior.Header.ChargeInstallation == "" || prior.Header.ChargeInstallation == header.ChargeInstallation) &&
		(header.Revision > prior.HighRevision || header.HeaderSHA256 == prior.Header.HeaderSHA256)
}
