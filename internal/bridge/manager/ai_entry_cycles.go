package manager

import (
	"maps"
	"time"

	"github.com/rclone/rclone/internal/bridge/ai"
)

type originalEntryCycleFloor struct {
	CounterSHA256 string               `json:"counter_sha256,omitempty"`
	Reservations  map[string]time.Time `json:"reservations,omitempty"`
	PrunedThrough time.Time            `json:"pruned_through,omitempty"`
	Revision      uint64               `json:"revision"`
}

func (floor originalEntryCycleFloor) accepts(row ai.RepositoryEntryCycles, revision uint64, at time.Time) bool {
	if revision < floor.Revision || at.Before(floor.PrunedThrough) {
		return false
	}
	for id, prior := range floor.Reservations {
		if current, ok := row.Reservations[id]; ok {
			if current.Before(prior) {
				return false
			}
		} else if at.Before(prior.Add(ai.EntryCycleWindow)) {
			return false
		}
	}
	return !maps.EqualFunc(floor.Reservations, row.Reservations, time.Time.Equal) || row.CounterSHA256 == floor.CounterSHA256
}

func saveOriginalEntryCycleFloors(state *AIRootInventoryState, charge ai.RepositoryDailyCharge) (changed bool) {
	for key, row := range charge.Entries {
		old := state.EntryCycles[key]
		if row.CounterSHA256 == old.CounterSHA256 {
			continue
		}
		pruned := old.PrunedThrough
		for id, prior := range old.Reservations {
			if _, retained := row.Reservations[id]; !retained && prior.Add(ai.EntryCycleWindow).After(pruned) {
				pruned = prior.Add(ai.EntryCycleWindow)
			}
		}
		if state.EntryCycles == nil {
			state.EntryCycles = map[string]originalEntryCycleFloor{}
		}
		state.EntryCycles[key] = originalEntryCycleFloor{CounterSHA256: row.CounterSHA256, Reservations: row.Reservations,
			PrunedThrough: pruned, Revision: charge.OriginalRevision}
		changed = true
	}
	return changed
}

func validOriginalEntryCycleFloors(floors map[string]originalEntryCycleFloor) bool {
	for key, floor := range floors {
		if key == "" || floor.Revision == 0 ||
			!aiRosterHash(floor.CounterSHA256) && (floor.CounterSHA256 != "" || len(floor.Reservations) != 0 || floor.PrunedThrough.IsZero()) {
			return false
		}
		for id, ts := range floor.Reservations {
			if id == "" || ts.IsZero() {
				return false
			}
		}
	}
	return true
}

func extendsOriginalEntryCycleFloors(before, after map[string]originalEntryCycleFloor) bool {
	for key, prior := range before {
		next, ok := after[key]
		if !ok || !prior.accepts(ai.RepositoryEntryCycles{CounterSHA256: next.CounterSHA256, Reservations: next.Reservations}, next.Revision, next.PrunedThrough) {
			return false
		}
	}
	return true
}
