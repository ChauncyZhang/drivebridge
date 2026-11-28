package manager

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
)

func checkpointFixture(t *testing.T) (*Manager, ownership, historyRootCatalogue, []byte, []byte) {
	t.Helper()
	m, o := historyStoreOwner(t)
	if _, err := m.registerHistoryRoot(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	name := m.historyRootCataloguePath(o.Scope.IdentityHash)
	old, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	origin, err := os.ReadFile(name + ".origin")
	if err != nil {
		t.Fatal(err)
	}
	c, err := m.bindHistoryRoot(context.Background(), o, uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	return m, o, c, old, origin
}

func TestHistoryRootCheckpointsRecoverMixedPublication(t *testing.T) {
	for _, stale := range []string{"catalogue", "origin"} {
		t.Run(stale, func(t *testing.T) {
			m, o, want, old, origin := checkpointFixture(t)
			name := m.historyRootCataloguePath(o.Scope.IdentityHash)
			path, raw := name, old
			if stale == "origin" {
				path, raw = name+".origin", origin
			}
			if err := os.WriteFile(path, raw, 0600); err != nil {
				t.Fatal(err)
			}
			got, err := m.historyRootSnapshot(context.Background(), o.Scope.IdentityHash)
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("interrupted pair cannot recover complete committed chain: %+v %v", got, err)
			}
		})
	}
}

func TestHistoryRootCheckpointsReadDoesNotRepublishStablePair(t *testing.T) {
	m, o, _, _, _ := checkpointFixture(t)
	name := m.historyRootCataloguePath(o.Scope.IdentityHash)
	stamp := time.Unix(123456789, 0)
	for _, suffix := range []string{"", ".origin", ".head"} {
		if err := os.Chtimes(name+suffix, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.historyRootSnapshot(context.Background(), o.Scope.IdentityHash); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"", ".origin", ".head"} {
		info, err := os.Stat(name + suffix)
		if err != nil || !info.ModTime().Equal(stamp) {
			t.Fatalf("stable readonly snapshot republished %s: %v", suffix, err)
		}
	}
}

func TestHistoryRootCheckpointsRejectIncompleteOrConflictingWitnesses(t *testing.T) {
	for _, damage := range []string{"head_missing", "anchor_missing", "genesis_missing", "tail_missing", "changed_bytes", "foreign_record", "fork", "member_removed", "source_rebound"} {
		t.Run(damage, func(t *testing.T) {
			ctx := context.Background()
			m, o, _, _, _ := checkpointFixture(t)
			alias := o
			alias.ConfigFile = filepath.Join(filepath.Dir(o.ConfigFile), "other.json")
			c, err := m.registerHistoryRoot(ctx, alias)
			if err != nil {
				t.Fatal(err)
			}
			name := m.historyRootCataloguePath(o.Scope.IdentityHash)
			journal, err := loadHistoryRootJournal(ctx, name, o.Scope.IdentityHash)
			if err != nil {
				t.Fatal(err)
			}
			var genesis string
			for hash, record := range journal.Records {
				if record.Previous == "" {
					genesis = hash
				}
			}
			switch damage {
			case "head_missing", "anchor_missing":
				suffix := ".head"
				if damage == "anchor_missing" {
					suffix = ".anchor"
				}
				err = os.Remove(name + suffix)
			case "genesis_missing", "tail_missing":
				hash := genesis
				if damage == "tail_missing" {
					hash = journal.Tip
				}
				err = os.Remove(filepath.Join(name+".checkpoints", hash+".json"))
			case "changed_bytes":
				err = os.WriteFile(filepath.Join(name+".checkpoints", journal.Tip+".json"), []byte("{}"), 0600)
			case "foreign_record":
				err = os.WriteFile(filepath.Join(name+".checkpoints", "unexpected.json"), []byte("{}"), 0600)
			case "fork":
				c = journal.Records[genesis].Catalogue
				c.Revision++
				c.Roots[0].Source, c.Roots[0].State = uuid.NewString(), "ready"
				err = writeUncheckedRootCheckpoint(t, name, c, genesis)
			case "member_removed", "source_rebound":
				c.Revision++
				if damage == "member_removed" {
					c.Roots = c.Roots[1:]
				} else {
					c.Roots[0].Source = uuid.NewString()
				}
				err = writeUncheckedRootCheckpoint(t, name, c, journal.Tip)
			}
			if err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(name)
			if err != nil {
				t.Fatal(err)
			}
			got, snapshotErr := m.historyRootSnapshot(ctx, o.Scope.IdentityHash)
			recoverable := damage == "head_missing" || damage == "anchor_missing" || damage == "genesis_missing" || damage == "tail_missing"
			if recoverable {
				if snapshotErr != nil || !reflect.DeepEqual(got, c) {
					t.Fatalf("verified absent evidence did not recover original chain: %+v %v", got, snapshotErr)
				}
			} else if !errors.Is(snapshotErr, ErrHistoryProtectionSnapshot) {
				t.Fatalf("unproven chain accepted: %v", snapshotErr)
			}
			after, err := os.ReadFile(name)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatal("damaged witness caused mutable overwrite", err)
			}
		})
	}
}

func TestHistoryRootCheckpointsPreserveOriginalSchemaOneBytes(t *testing.T) {
	m, o, want, _, _ := checkpointFixture(t)
	name := m.historyRootCataloguePath(o.Scope.IdentityHash)
	for _, suffix := range []string{".anchor", ".head", ".checkpoints", ".recovery"} {
		if err := os.RemoveAll(name + suffix); err != nil {
			t.Fatal(err)
		}
	}
	for _, suffix := range []string{"", ".origin", ".anchor", ".head", ".checkpoints", ".recovery"} {
		if err := os.RemoveAll(m.historyRootLineagePath(o.Scope.IdentityHash) + suffix); err != nil {
			t.Fatal(err)
		}
	}
	want.Schema = 1
	raw, err := json.MarshalIndent(want, "", "   ")
	if err != nil {
		t.Fatal(err)
	}
	raw = append(raw, '\n', '\n')
	origin := []byte(" {\"schema\":1,\"identity_hash\":\"" + o.Scope.IdentityHash + "\",\"instance\":\"" + want.Instance + "\"}\n")
	if err = os.WriteFile(name, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(name+".origin", origin, 0600); err != nil {
		t.Fatal(err)
	}
	got, err := m.historyRootSnapshot(context.Background(), o.Scope.IdentityHash)
	want.Schema = 3
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatal("schema1 source/members/revision changed", got, err)
	}
	j, err := loadHistoryRootJournal(context.Background(), name, o.Scope.IdentityHash)
	if err != nil {
		t.Fatal(err)
	}
	if len(j.Records) != 1 || !bytes.Equal(j.Records[j.Tip].LegacyCatalogue, raw) || !bytes.Equal(j.Records[j.Tip].LegacyOrigin, origin) {
		t.Fatal("exact original schema1 bytes not preserved")
	}
}

func TestHistoryRootCheckpointsRejectInPlaceProducerRewrite(t *testing.T) {
	for _, field := range []string{"source", "initial_absence"} {
		t.Run(field, func(t *testing.T) {
			m, o, _, _, _ := checkpointFixture(t)
			name := m.historyRootCataloguePath(o.Scope.IdentityHash)
			before, err := os.ReadFile(name)
			if err != nil {
				t.Fatal(err)
			}
			_, err = m.withHistoryRoots(context.Background(), o.Scope.IdentityHash, false, func(c *historyRootCatalogue) (bool, error) {
				if field == "source" {
					c.Roots[0].Source = uuid.NewString()
				} else {
					c.Roots[0].InitialAbsent = !c.Roots[0].InitialAbsent
				}
				return true, nil
			})
			if !errors.Is(err, ErrHistoryProtectionSnapshot) {
				t.Fatalf("original producer %s rewritten in place: %v", field, err)
			}
			after, err := os.ReadFile(name)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatal("rejected rewrite published mutable bytes", err)
			}
		})
	}
}

// Deliberately bypass the real publisher, which now refuses invalid plans.
func writeUncheckedRootCheckpoint(t *testing.T, name string, c historyRootCatalogue, previous string) error {
	t.Helper()
	r := historyRootCheckpoint{Schema: 1, Previous: previous, Catalogue: c}
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	hash := historyRootDigest(append(raw, '\n'))
	if _, err = immutableHistoryRootJSON(filepath.Join(name+".checkpoints", hash+".json"), r); err != nil {
		return err
	}
	return atomicJSON(name+".head", historyRootWitness{Schema: 1, IdentityHash: c.IdentityHash, Instance: c.Instance, Revision: c.Revision, Checkpoint: hash})
}
