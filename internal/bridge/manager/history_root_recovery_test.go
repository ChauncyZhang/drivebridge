package manager

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
)

func TestHistoryRootRecoveryRetainsExistingWitnessBytes(t *testing.T) {
	m, owner, want, _, _ := checkpointFixture(t)
	name := m.historyRootCataloguePath(owner.Scope.IdentityHash)
	raw, err := os.ReadFile(name + ".anchor")
	if err != nil {
		t.Fatal(err)
	}
	raw = append([]byte("  \n"), raw...)
	if err = os.WriteFile(name+".anchor", raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(name + ".head"); err != nil {
		t.Fatal(err)
	}
	got, err := m.historyRootSnapshot(context.Background(), owner.Scope.IdentityHash)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("valid original witness prevented recovery: %+v %v", got, err)
	}
	after, err := os.ReadFile(name + ".anchor")
	if err != nil || !bytes.Equal(raw, after) {
		t.Fatal("existing valid witness bytes rewritten", err)
	}
}

func TestHistoryRootRecoveryMissingOrDamagedObjectUsesVerifiedOriginal(t *testing.T) {
	for _, damage := range []string{"missing", "invalid_json", "wrong_hash"} {
		t.Run(damage, func(t *testing.T) {
			ctx := context.Background()
			m, owner := historyStoreOwner(t)
			s, err := m.openHistoryStore(ctx, owner, store.Options{}, true)
			if err != nil {
				t.Fatal(err)
			}
			e, err := s.EnsureEntry(ctx, "accepted.txt", model.KindFile)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err = s.Stage(ctx, e.ID, nil, strings.NewReader("original retained body")); err != nil {
				t.Fatal(err)
			}
			if err = s.Close(); err != nil {
				t.Fatal(err)
			}
			want, err := m.historyRootSnapshot(ctx, owner.Scope.IdentityHash)
			if err != nil {
				t.Fatal(err)
			}
			name := m.historyRootCataloguePath(owner.Scope.IdentityHash)
			j, err := loadHistoryRootJournal(ctx, name, owner.Scope.IdentityHash)
			if err != nil {
				t.Fatal(err)
			}
			var genesis string
			for hash, r := range j.Records {
				if r.Previous == "" {
					genesis = hash
				}
			}
			path := rootRecoveryObject(name, genesis)
			original, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			db, err := os.ReadFile(filepath.Join(owner.Root, "store.db"))
			if err != nil {
				t.Fatal(err)
			}
			var bad []byte
			if damage == "missing" {
				err = os.Remove(path)
			} else {
				bad = []byte("{")
				if damage == "wrong_hash" {
					bad = []byte("{}\n")
				}
				err = os.WriteFile(path, bad, 0600)
			}
			if err != nil {
				t.Fatal(err)
			}
			if err = os.Remove(name + ".head"); err != nil {
				t.Fatal(err)
			}
			got, err := m.historyRootSnapshot(ctx, owner.Scope.IdentityHash)
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("verified committed original did not restore recovery object: %+v %v", got, err)
			}
			restored, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(restored, original) {
				t.Fatal("recovery object bytes differ from original", err)
			}
			after, err := os.ReadFile(filepath.Join(owner.Root, "store.db"))
			if err != nil || !bytes.Equal(db, after) {
				t.Fatal("optional metadata repair changed producer data", err)
			}
			if len(bad) > 0 {
				files, err := os.ReadDir(filepath.Join(name+".recovery", "quarantine"))
				if err != nil {
					t.Fatal(err)
				}
				preserved := false
				for _, file := range files {
					var archive struct{ Raw []byte }
					if _, e := readHistoryRootJSON(filepath.Join(name+".recovery", "quarantine", file.Name()), &archive); e == nil && bytes.Equal(archive.Raw, bad) {
						preserved = true
					}
				}
				if !preserved {
					t.Fatal("original damaged object bytes not durably preserved")
				}
			}
		})
	}
}

func TestHistoryRootRecoveryRejectsForeignOrUnknownPlans(t *testing.T) {
	for _, damage := range []string{"schema", "journal", "identity", "instance", "tip", "genesis", "duplicate", "order"} {
		t.Run(damage, func(t *testing.T) {
			ctx := context.Background()
			m, owner, _, _, _ := checkpointFixture(t)
			name := m.historyRootCataloguePath(owner.Scope.IdentityHash)
			files, err := os.ReadDir(rootRecoveryPlans(name))
			if err != nil {
				t.Fatal(err)
			}
			var plan historyRootRecoveryPlan
			var path string
			for _, file := range files {
				p := filepath.Join(rootRecoveryPlans(name), file.Name())
				var candidate historyRootRecoveryPlan
				if _, e := readHistoryRootJSON(p, &candidate); e != nil {
					t.Fatal(e)
				}
				if len(candidate.Records) > 1 {
					plan, path = candidate, p
					break
				}
			}
			if path == "" {
				t.Fatal("missing actual publisher recovery plan")
			}
			switch damage {
			case "schema":
				plan.Schema = 91
			case "journal":
				plan.Journal = m.historyRootLineagePath(owner.Scope.IdentityHash)
			case "identity":
				plan.IdentityHash = strings.Repeat("b", 64)
			case "instance":
				plan.Instance = uuid.NewString()
			case "tip":
				plan.Tip = strings.Repeat("c", 64)
			case "genesis":
				plan.Genesis = strings.Repeat("c", 64)
			case "duplicate":
				plan.Records = append(plan.Records, plan.Records[0])
			case "order":
				plan.Records[0], plan.Records[1] = plan.Records[1], plan.Records[0]
			}
			if err = os.Remove(path); err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(plan)
			if err != nil {
				t.Fatal(err)
			}
			raw = append(raw, '\n')
			path = filepath.Join(rootRecoveryPlans(name), historyRootDigest(raw)+".json")
			if err = os.WriteFile(path, raw, 0600); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(name)
			if err != nil {
				t.Fatal(err)
			}
			if err = os.Remove(name + ".head"); err != nil {
				t.Fatal(err)
			}
			if _, err = m.historyRootSnapshot(ctx, owner.Scope.IdentityHash); !errors.Is(err, ErrHistoryProtectionSnapshot) {
				t.Fatalf("unknown recovery evidence became healthy: %v", err)
			}
			after, err := os.ReadFile(name)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatal("unknown plan rewrote original catalogue", err)
			}
			if _, err = os.Stat(name + ".head"); !os.IsNotExist(err) {
				t.Fatal("unknown plan published healthy head", err)
			}
		})
	}
}

func TestHistoryRootRecoveryQuarantineFailureRetainsDamagedBytes(t *testing.T) {
	ctx := context.Background()
	m, owner, _, _, _ := checkpointFixture(t)
	name := m.historyRootCataloguePath(owner.Scope.IdentityHash)
	j, err := loadHistoryRootJournal(ctx, name, owner.Scope.IdentityHash)
	if err != nil {
		t.Fatal(err)
	}
	path := rootRecoveryObject(name, j.Tip)
	bad := []byte("{")
	if err = os.WriteFile(path, bad, 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(name+".recovery", "quarantine"), []byte("owned injected quarantine fault"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(name + ".head"); err != nil {
		t.Fatal(err)
	}
	if _, err = m.historyRootSnapshot(ctx, owner.Scope.IdentityHash); !errors.Is(err, ErrHistoryProtectionSnapshot) {
		t.Fatalf("unpreserved damaged evidence became healthy: %v", err)
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(after, bad) {
		t.Fatal("failed backup overwrote original damaged bytes", err)
	}
	if _, err = os.Stat(name + ".head"); !os.IsNotExist(err) {
		t.Fatal("failed backup published healthy journal", err)
	}
}

func TestHistoryRootRecoveryRetainsCompatibleWriterExtensions(t *testing.T) {
	binary := os.Getenv("DRIVEBRIDGE_TEST_COMPATIBLE_ROOT_BINARY")
	if binary == "" {
		t.Skip("exact compatible root3 writer binary required")
	}
	for _, mode := range []string{"other_complete", "both_heads_missing"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			m, first := historyStoreOwner(t)
			s, err := m.openHistoryStore(ctx, first, store.Options{}, true)
			if err != nil {
				t.Fatal(err)
			}
			if err = s.Close(); err != nil {
				t.Fatal(err)
			}
			name := m.historyRootCataloguePath(first.Scope.IdentityHash)
			original, err := loadHistoryRootJournal(ctx, name, first.Scope.IdentityHash)
			if err != nil {
				t.Fatal(err)
			}
			second := first
			second.Root = filepath.Join(filepath.Dir(filepath.Dir(first.Root)), "compatible-old-writer", "mounts", string(first.Scope.MountID))
			second.VFSRoot = filepath.Join(second.Root, "vfs")
			dir, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			request := filepath.Join(dir, "request.json")
			if err = atomicJSON(request, oldRootRequest{Domain: m.domain, Owner: second, Mode: "produce"}); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(binary, "-test.run=^TestOldRootProtocolProcess$")
			cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "TMPDIR=" + t.TempDir(), "DRIVEBRIDGE_OLD_ROOT_REQUEST=" + request}
			if output, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("compatible old writer failed: %v %s", err, output)
			}
			var result oldRootResult
			if _, err = readHistoryRootJSON(request+".result", &result); err != nil {
				t.Fatal(err)
			}
			want, err := m.historyRootSnapshot(ctx, first.Scope.IdentityHash)
			if err != nil || len(want.Roots) != 2 {
				t.Fatal(want, err)
			}
			current, err := loadHistoryRootJournal(ctx, name, first.Scope.IdentityHash)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "other_complete" {
				for hash := range current.Records {
					if _, old := original.Records[hash]; !old {
						if err = os.Remove(filepath.Join(name+".checkpoints", hash+".json")); err != nil {
							t.Fatal(err)
						}
					}
				}
			} else if err = os.Remove(m.historyRootLineagePath(first.Scope.IdentityHash) + ".head"); err != nil {
				t.Fatal(err)
			}
			if err = os.Remove(name + ".head"); err != nil {
				t.Fatal(err)
			}
			got, err := m.historyRootSnapshot(ctx, first.Scope.IdentityHash)
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("recovery rolled back compatible writer's new producer: %+v %v", got, err)
			}
			s, err = m.openHistoryStore(ctx, second, store.Options{}, false)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			p, err := s.HistoryProtection(ctx)
			if err != nil || p.Source != result.Source {
				t.Fatal("compatible original source changed", p, err)
			}
			jobs, err := s.Pending(ctx)
			if err != nil || len(jobs) != 1 || jobs[0].ID != result.Job.ID {
				t.Fatal("compatible writer's accepted job lost", jobs, err)
			}
		})
	}
}
