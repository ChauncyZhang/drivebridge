package manager

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
)

func (m *Manager) registerAIChargingRoot(ctx context.Context, root string, repo *ai.Repository) (AIRootInventoryState, error) {
	req := ai.RepositoryBootstrapRequest{Root: root, ConfigID: hashConfig(m.ConfigFile()), Fence: uuid.NewString()}
	header, err := repo.RepositoryBootstrap(ctx, req)
	if err != nil {
		return AIRootInventoryState{}, err
	}
	return m.registerAIChargeMember(ctx, AIRootCandidate{ConfigFile: m.ConfigFile(), Root: root}, header)
}

func (m *Manager) registerAIChargeMember(ctx context.Context, candidate AIRootCandidate, header ai.RepositoryBootstrap) (AIRootInventoryState, error) {
	for {
		j, err := m.loadAIRootJournal(ctx)
		if err != nil {
			return AIRootInventoryState{}, err
		}
		if header.ChargeInstallation != "" && header.ChargeInstallation != j.Roster.Instance {
			return AIRootInventoryState{}, ErrAIRootRosterIntegrity
		}
		for _, known := range j.Roster.Roots {
			if sameAIPath(known.ConfigFile, candidate.ConfigFile) && sameAIPath(known.Root, candidate.Root) {
				if known.AliasOf != "" || known.State == "waiting_integrity" || !known.bindsOriginal(header) {
					return AIRootInventoryState{}, ErrAIRootRosterIntegrity
				}
				if known.Source == header.Source && known.Header.Floor == header.Floor && known.Header.MembershipHash == header.MembershipHash {
					return known, nil
				}
				known.Source, known.HighRevision, known.Header = header.Source, header.Revision, header
				err = m.writeAIRootObservation(ctx, j, known, nil)
				if !errors.Is(err, ErrInstanceChanged) {
					return known, err
				}
				break
			}
			if known.FileIdentity == header.FileIdentity || header.Source != "" && known.Source == header.Source {
				return AIRootInventoryState{}, ErrAIRootRosterIntegrity
			}
		}
		if errors.Is(err, ErrInstanceChanged) {
			continue
		}
		member := AIRootInventoryState{ConfigFile: candidate.ConfigFile, Root: candidate.Root, FileIdentity: header.FileIdentity, Source: header.Source,
			HighRevision: header.Revision, Header: header, State: "scanning"}
		err = m.writeAIRootObservation(ctx, j, member, nil)
		if errors.Is(err, ErrInstanceChanged) {
			continue
		}
		return member, err
	}
}

func (m *Manager) admitOriginalBudgets(ctx context.Context, owner AIRootInventoryState, repo *ai.Repository, selection ai.CoordinatedBudgetRequest) (ai.CoordinatedBudgetUsage, func(context.Context, string) error, func(), error) {
	// Other original writers provide readonly evidence while the publication
	// gate is held. No model or cloud request is made here.
	readCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	release, err := platform.AcquireAIRootRosterProtection(readCtx, m.domain, false)
	if err != nil {
		return ai.CoordinatedBudgetUsage{}, nil, nil, err
	}
	day := selection.At.UTC().Format(time.DateOnly)
	total, err := m.originalBudgets(readCtx, owner, repo, day, selection)
	if err != nil {
		release()
		return ai.CoordinatedBudgetUsage{}, nil, nil, err
	}
	return total, func(ctx context.Context, id string) error {
		return m.sealOriginalBudgetsLocked(ctx, owner, repo, day, selection, id)
	}, release, nil
}

func originalChargeRequest(snapshot ai.RepositoryBootstrap, request ai.RepositoryBootstrapRequest, original AIRootInventoryState, day string, selection ai.CoordinatedBudgetRequest) ai.RepositoryDailyChargeRequest {
	floor, recorded := original.DailyCharges[day]
	query := ai.RepositoryDailyChargeRequest{Bootstrap: request, Snapshot: snapshot, DayUTC: day, ExpectedAttempts: floor.Attempts,
		IncludeOriginalAttempts: selection.Adopt && !recorded}
	if len(selection.Cycles) != 0 || len(selection.Entries) != 0 {
		query.Cycles, query.Entries, query.At = selection.Cycles, selection.Entries, selection.At
	}
	return query
}

func readLocalOriginalBudgets(ctx context.Context, original AIRootInventoryState, repo *ai.Repository, day string, selection ai.CoordinatedBudgetRequest, id string) (ai.RepositoryDailyCharge, ai.RepositoryBootstrap, error) {
	request := ai.RepositoryBootstrapRequest{Root: original.Root, ConfigID: hashConfig(original.ConfigFile), Fence: uuid.NewString(), ExpectedSource: original.Source}
	header, err := repo.RepositoryBootstrap(ctx, request)
	if err != nil || !original.bindsOriginal(header) {
		return ai.RepositoryDailyCharge{}, ai.RepositoryBootstrap{}, errors.Join(ErrAIRootRosterIntegrity, err)
	}
	query := originalChargeRequest(header, request, original, day, selection)
	query.SealAttempt = id
	charge, err := repo.RepositoryDailyCharge(ctx, query)
	if err != nil || !acceptsOriginalBudgets(original, charge, selection.At) {
		return ai.RepositoryDailyCharge{}, ai.RepositoryBootstrap{}, errors.Join(ErrAIRootRosterIntegrity, err)
	}
	return charge, header, nil
}

func (m *Manager) sealOriginalBudgetsLocked(ctx context.Context, owner AIRootInventoryState, repo *ai.Repository, day string, selection ai.CoordinatedBudgetRequest, id string) error {
	j, err := m.loadAIRootJournal(ctx)
	if err != nil {
		return err
	}
	for _, current := range j.Roster.Roots {
		if current.ConfigFile != owner.ConfigFile || current.Root != owner.Root {
			continue
		}
		if current.AliasOf != "" || current.State == "waiting_integrity" {
			return ErrAIRootRosterIntegrity
		}
		charge, header, err := readLocalOriginalBudgets(ctx, current, repo, day, selection, id)
		if err != nil {
			return err
		}
		current.HighRevision, current.Header = header.Revision, header
		if id != "" {
			floor := current.DailyCharges[day]
			if charge.Calls <= floor.Calls || !aiRosterHash(charge.SealedAttemptSHA256) {
				return ErrAIRootRosterIntegrity
			}
			if current.DailyCharges == nil {
				current.DailyCharges = map[string]originalDailyChargeFloor{}
			}
			if floor.Attempts == nil {
				floor.Attempts = map[string]string{}
			}
			floor.Calls, floor.CounterSHA256, floor.Revision = charge.Calls, charge.CounterSHA256, charge.OriginalRevision
			floor.Attempts[id] = charge.SealedAttemptSHA256
			current.DailyCharges[day] = floor
		}
		saveOriginalCycleFloors(&current, charge)
		saveOriginalEntryCycleFloors(&current, charge)
		return m.publishAIRootObservationLocked(ctx, j, current, nil)
	}
	return ErrAIRootRosterIntegrity
}

func (m *Manager) originalBudgets(ctx context.Context, owner AIRootInventoryState, repo *ai.Repository, day string, selection ai.CoordinatedBudgetRequest) (total ai.CoordinatedBudgetUsage, err error) {
	roster, err := m.readAIRootRoster(ctx)
	if err != nil {
		return total, err
	}
	knownOwner := false
	seen := map[string]bool{}
	plans := map[string]bool{}
	var combined ai.CoordinatedCycleBudgetUsage
	if selection.SeparateCycles {
		total.ByCycle = make(map[string]ai.CoordinatedCycleBudgetUsage, len(selection.Cycles))
		for _, id := range selection.Cycles {
			total.ByCycle[id] = ai.CoordinatedCycleBudgetUsage{}
		}
	}
	for _, original := range roster.Roots {
		if original.Header.ChargeInstallation != roster.Instance || original.AliasOf != "" || seen[original.FileIdentity] {
			return total, ErrAIRootRosterIntegrity
		}
		seen[original.FileIdentity] = true
		local := sameAIPath(original.ConfigFile, owner.ConfigFile) && sameAIPath(original.Root, owner.Root)
		var charge ai.RepositoryDailyCharge
		if local {
			if original.FileIdentity != owner.FileIdentity || original.Source != owner.Source || original.State == "waiting_integrity" {
				return total, ErrAIRootRosterIntegrity
			}
			if err := ai.VerifyRepositoryFileIdentity(original.Root, owner.FileIdentity); err != nil {
				return total, err
			}
			knownOwner = true
			if _, recorded := original.DailyCharges[day]; !recorded && !selection.Adopt && len(selection.Cycles) == 0 && len(selection.Entries) == 0 {
				continue
			}
			charge, _, err = readLocalOriginalBudgets(ctx, original, repo, day, selection, "")
		} else {
			charge, err = m.readRetainedDailyCharge(ctx, original, day, selection)
		}
		if err != nil {
			return total, err
		}
		if selection.Adopt {
			if err := m.adoptOriginalBudgetsLocked(ctx, original, charge, selection.At); err != nil {
				return total, err
			}
		}
		if local {
			continue
		}
		if charge.Calls > math.MaxInt-total.DailyCalls {
			return total, ai.ErrEvidenceIntegrity
		}
		total.DailyCalls += charge.Calls
		for _, row := range charge.Entries {
			for id, at := range row.Reservations {
				if selection.At.Sub(at) >= ai.EntryCycleWindow || !at.After(total.EntryCycles[id]) {
					continue
				}
				if total.EntryCycles == nil {
					total.EntryCycles = map[string]time.Time{}
				}
				total.EntryCycles[id] = at
			}
		}
		for id, cycle := range charge.Cycles {
			used := combined
			if selection.SeparateCycles {
				used = total.ByCycle[id]
			}
			if cycle.Calls > math.MaxInt-used.Calls || cycle.Learning > math.MaxInt-used.LearningCalls ||
				cycle.Active > time.Duration(math.MaxInt64)-used.Active {
				return total, ai.ErrEvidenceIntegrity
			}
			used.Calls += cycle.Calls
			used.LearningCalls += cycle.Learning
			used.Active += cycle.Active
			if selection.SeparateCycles {
				total.ByCycle[id] = used
				continue
			}
			combined = used
			for _, id := range cycle.Plans {
				if !plans[id] {
					total.CyclePlans = append(total.CyclePlans, id)
					plans[id] = true
				}
			}
		}
	}
	if !knownOwner {
		return total, ErrAIRootRosterIntegrity
	}
	total.CycleCalls, total.LearningCalls, total.CycleActive = combined.Calls, combined.LearningCalls, combined.Active
	return total, nil
}

func (m *Manager) readRetainedDailyCharge(ctx context.Context, original AIRootInventoryState, day string, selection ai.CoordinatedBudgetRequest) (ai.RepositoryDailyCharge, error) {
	var err error
	for range 3 {
		var charge ai.RepositoryDailyCharge
		charge, err = m.readRetainedDailyChargeOnce(ctx, original, day, selection)
		if err == nil {
			return charge, nil
		}
		var response *Error
		if ctx.Err() != nil || !errors.Is(err, model.ErrVersionChanged) && !(errors.As(err, &response) && response.Code == "version_changed") {
			break
		}
	}
	return ai.RepositoryDailyCharge{}, err
}

func (m *Manager) readRetainedDailyChargeOnce(ctx context.Context, original AIRootInventoryState, day string, selection ai.CoordinatedBudgetRequest) (ai.RepositoryDailyCharge, error) {
	observed, err := m.observeRetainedAIRoot(ctx, original)
	if err != nil {
		return ai.RepositoryDailyCharge{}, err
	}
	request := ai.RepositoryBootstrapRequest{Root: original.Root, ConfigID: hashConfig(original.ConfigFile), Fence: observed.Header.Fence, ExpectedSource: original.Source}
	req := originalChargeRequest(observed.Header, request, original, day, selection)
	if observed.Offline {
		charge, err := ai.ReadRepositoryDailyCharge(ctx, req)
		if err != nil || !acceptsOriginalBudgets(original, charge, selection.At) {
			return ai.RepositoryDailyCharge{}, errors.Join(ErrAIRootRosterIntegrity, err)
		}
		return charge, nil
	}
	ep, key, err := readAIEndpointAt(original.Root, original.ConfigFile)
	if err != nil || ep.InstanceID != observed.RunnerInstance {
		return ai.RepositoryDailyCharge{}, errors.Join(ErrInstanceChanged, err)
	}
	var charge ai.RepositoryDailyCharge
	if err := callEndpoint(ctx, ep, key, "/daily-charge", req, &charge); err != nil {
		return ai.RepositoryDailyCharge{}, err
	}
	after, afterKey, err := readAIEndpointAt(original.Root, original.ConfigFile)
	if err != nil || after != ep || afterKey != key || !ai.ValidRepositoryDailyCharge(req, charge) {
		return ai.RepositoryDailyCharge{}, errors.Join(ErrInstanceChanged, err)
	}
	if !acceptsOriginalBudgets(original, charge, selection.At) {
		return ai.RepositoryDailyCharge{}, ErrAIRootRosterIntegrity
	}
	if err := ai.VerifyRepositoryFileIdentity(original.Root, original.FileIdentity); err != nil {
		return ai.RepositoryDailyCharge{}, errors.Join(ErrAIRootRosterIntegrity, err)
	}
	return charge, nil
}

// Existing repositories are enrolled from the authenticated original header
// before any writer opens the database. Fresh repositories start without
// inventing an account binding.
func (m *Manager) enrollCurrentAIChargeRoot(ctx context.Context, root string) error {
	candidate := AIRootCandidate{ConfigFile: m.ConfigFile(), Root: root}
	_, err := os.Lstat(filepath.Join(root, "ai.db"))
	if !os.IsNotExist(err) {
		if err != nil {
			return err
		}
		request := ai.RepositoryBootstrapRequest{Root: root, ConfigID: hashConfig(candidate.ConfigFile), Fence: uuid.NewString()}
		current, err := m.resolveAIRepositoryBootstrap(ctx, candidate, request)
		if err != nil {
			return err
		}
		if !current.Offline {
			return ErrUnavailable
		}
		_, err = m.registerAIChargeMember(ctx, candidate, current.Header)
		return err
	}
	scope, err := m.verifiedAIChargeScope(ctx, ai.RepositoryScope{ConfigID: hashConfig(candidate.ConfigFile)})
	if err != nil {
		return err
	}
	repo, err := ai.OpenProtectedRepository(ctx, root, scope, m.domain, ai.RepositoryOptions{})
	if err != nil {
		return err
	}
	_, err = m.registerAIChargingRoot(ctx, root, repo)
	return errors.Join(err, repo.Close())
}

// The roster independently preserves the lowest possible accepted count and
// the immutable identity of every reservation it allowed to reach a model.
type originalDailyChargeFloor struct {
	Calls         int               `json:"calls"`
	CounterSHA256 string            `json:"counter_sha256"`
	Revision      uint64            `json:"revision"`
	Attempts      map[string]string `json:"attempts"`
}

func (f originalDailyChargeFloor) accepts(charge ai.RepositoryDailyCharge) bool {
	return charge.OriginalRevision >= f.Revision && charge.Calls >= f.Calls && (charge.Calls > f.Calls || f.CounterSHA256 == "" || charge.CounterSHA256 == f.CounterSHA256)
}

func validOriginalDailyChargeFloors(floors map[string]originalDailyChargeFloor) bool {
	for day, floor := range floors {
		parsed, err := time.Parse(time.DateOnly, day)
		if err != nil || parsed.Format(time.DateOnly) != day || floor.Revision == 0 || len(floor.Attempts) > 10000 || floor.Calls < 1 ||
			floor.Calls < len(floor.Attempts) || !aiRosterHash(floor.CounterSHA256) {
			return false
		}
		for id, digest := range floor.Attempts {
			if !validID(id) || !aiRosterHash(digest) {
				return false
			}
		}
	}
	return true
}

func extendsOriginalDailyChargeFloors(before, after map[string]originalDailyChargeFloor) bool {
	for day, prior := range before {
		next, ok := after[day]
		if !ok || !prior.accepts(ai.RepositoryDailyCharge{Calls: next.Calls, CounterSHA256: next.CounterSHA256, OriginalRevision: next.Revision}) {
			return false
		}
		for id, digest := range prior.Attempts {
			if next.Attempts[id] != digest {
				return false
			}
		}
	}
	return true
}

func (m *Manager) enrollHistoricalAIChargeRoots(ctx context.Context) error {
	discovery, err := m.knownAIRootCandidates(ctx)
	if err != nil {
		return err
	}
	roster, err := m.readAIRootRoster(ctx)
	if err != nil {
		return err
	}
	for _, candidate := range discovery.Roots {
		if slices.ContainsFunc(roster.Roots, func(r AIRootInventoryState) bool {
			return sameAIPath(r.ConfigFile, candidate.ConfigFile) && sameAIPath(r.Root, candidate.Root)
		}) {
			continue
		}
		switch candidate.State {
		case "missing", "empty":
			continue
		case "unverified_database":
			// Use the recorded root, never regenerate it from current StateDir.
		default:
			return ErrAIRootRosterIntegrity
		}
		request := ai.RepositoryBootstrapRequest{Root: candidate.Root, ConfigID: hashConfig(candidate.ConfigFile), Fence: uuid.NewString()}
		observed, err := m.resolveAIRepositoryBootstrap(ctx, candidate, request)
		if err != nil {
			return err
		}
		if err := ai.VerifyRepositoryFileIdentity(candidate.Root, observed.Header.FileIdentity); err != nil {
			return err
		}
		if _, err := m.registerAIChargeMember(ctx, candidate, observed.Header); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manager) adoptOriginalBudgetsLocked(ctx context.Context, known AIRootInventoryState, charge ai.RepositoryDailyCharge, at time.Time) error {
	j, err := m.loadAIRootJournal(ctx)
	if err != nil {
		return err
	}
	for _, current := range j.Roster.Roots {
		if current.ConfigFile != known.ConfigFile || current.Root != known.Root {
			continue
		}
		if current.FileIdentity != charge.OriginalFileIdentity || current.Source != known.Source ||
			charge.OriginalRevision < current.HighRevision || current.AliasOf != "" || current.State == "waiting_integrity" {
			return ErrAIRootRosterIntegrity
		}
		if !acceptsOriginalBudgets(current, charge, at) {
			return ErrAIRootRosterIntegrity
		}
		changed := saveOriginalCycleFloors(&current, charge)
		if saveOriginalEntryCycleFloors(&current, charge) {
			changed = true
		}
		if _, known := current.DailyCharges[charge.DayUTC]; !known && charge.Calls > 0 {
			if current.DailyCharges == nil {
				current.DailyCharges = map[string]originalDailyChargeFloor{}
			}
			current.DailyCharges[charge.DayUTC] = originalDailyChargeFloor{Calls: charge.Calls, CounterSHA256: charge.CounterSHA256,
				Revision: charge.OriginalRevision, Attempts: charge.OriginalAttempts}
			changed = true
		}
		if !changed {
			return nil
		}
		return m.publishAIRootObservationLocked(ctx, j, current, nil)
	}
	return ErrAIRootRosterIntegrity
}
