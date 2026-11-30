package manager

import (
	"slices"
	"time"

	"github.com/rclone/rclone/internal/bridge/ai"
)

type originalCycleChargeFloor struct {
	CounterSHA256 string        `json:"counter_sha256"`
	Calls         int           `json:"calls"`
	Learning      int           `json:"learning"`
	Spent         time.Duration `json:"spent"`
	Plans         []string      `json:"plans,omitempty"`
	Revision      uint64        `json:"revision"`
}

func (f originalCycleChargeFloor) accepts(c ai.RepositoryCycleCharge, revision uint64) bool {
	if revision < f.Revision || !aiRosterHash(c.CounterSHA256) || c.Calls < f.Calls || c.Learning < f.Learning || c.Spent < f.Spent {
		return false
	}
	for _, plan := range f.Plans {
		if !slices.Contains(c.Plans, plan) {
			return false
		}
	}
	return c.Calls != f.Calls || c.Learning != f.Learning || c.Spent != f.Spent ||
		len(c.Plans) != len(f.Plans) || c.CounterSHA256 == f.CounterSHA256
}

func acceptsOriginalBudgets(original AIRootInventoryState, charge ai.RepositoryDailyCharge, at time.Time) bool {
	if !original.DailyCharges[charge.DayUTC].accepts(charge) {
		return false
	}
	for id, counter := range charge.Cycles {
		if prior, known := original.CycleCharges[id]; known && !prior.accepts(counter, charge.OriginalRevision) {
			return false
		}
	}
	for key, counter := range charge.Entries {
		if prior, known := original.EntryCycles[key]; known && !prior.accepts(counter, charge.OriginalRevision, at) {
			return false
		}
	}
	return true
}

func saveOriginalCycleFloors(state *AIRootInventoryState, charge ai.RepositoryDailyCharge) (changed bool) {
	for id, counter := range charge.Cycles {
		if counter.CounterSHA256 == "" || state.CycleCharges[id].CounterSHA256 == counter.CounterSHA256 {
			continue
		}
		if state.CycleCharges == nil {
			state.CycleCharges = make(map[string]originalCycleChargeFloor)
		}
		state.CycleCharges[id] = originalCycleChargeFloor{CounterSHA256: counter.CounterSHA256, Calls: counter.Calls,
			Learning: counter.Learning, Spent: counter.Spent, Plans: counter.Plans, Revision: charge.OriginalRevision}
		changed = true
	}
	return changed
}

func validOriginalCycleChargeFloors(floors map[string]originalCycleChargeFloor) bool {
	for id, floor := range floors {
		if id == "" || floor.Revision == 0 || !aiRosterHash(floor.CounterSHA256) ||
			floor.Calls < 0 || floor.Learning < 0 || floor.Spent < 0 {
			return false
		}
		seen := map[string]bool{}
		for _, plan := range floor.Plans {
			if plan == "" || seen[plan] {
				return false
			}
			seen[plan] = true
		}
	}
	return true
}

func extendsOriginalCycleChargeFloors(before, after map[string]originalCycleChargeFloor) bool {
	for id, old := range before {
		next, ok := after[id]
		if !ok || !old.accepts(ai.RepositoryCycleCharge{CounterSHA256: next.CounterSHA256, Calls: next.Calls,
			Learning: next.Learning, Spent: next.Spent, Plans: next.Plans}, next.Revision) {
			return false
		}
	}
	return true
}
