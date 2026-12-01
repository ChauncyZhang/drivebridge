package manager

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
)

// These are two original protected producers, including accepted bodies/jobs,
// rather than invented source IDs in catalogue-only fixtures.
func TestHistoryRootsRecoverCompleteOriginalProducers(t *testing.T) {
	for _, damage := range []string{"both_missing", "rewound_pair", "entire_catalogue_missing"} {
		t.Run(damage, func(t *testing.T) {
			ctx := context.Background()
			m, first := historyStoreOwner(t)
			second := first
			second.Root = filepath.Join(filepath.Dir(filepath.Dir(first.Root)), "other-state", "mounts", string(first.Scope.MountID))
			second.VFSRoot = filepath.Join(second.Root, "vfs")
			owners := []ownership{first, second}
			entries := make([]model.Entry, 2)
			jobs := make([]model.Job, 2)
			sources := make([]string, 2)
			var oldCatalogue, oldOrigin []byte
			name := m.historyRootCataloguePath(first.Scope.IdentityHash)
			for i, owner := range owners {
				s, err := m.openHistoryStore(ctx, owner, store.Options{}, true)
				if err != nil {
					t.Fatal(err)
				}
				e, err := s.EnsureEntry(ctx, "accepted.txt", model.KindFile)
				if err != nil {
					t.Fatal(err)
				}
				e, job, err := s.Stage(ctx, e.ID, nil, strings.NewReader(owner.Root))
				if err != nil {
					t.Fatal(err)
				}
				p, err := s.HistoryProtection(ctx)
				if err != nil {
					t.Fatal(err)
				}
				entries[i], jobs[i], sources[i] = e, job, p.Source
				if err = s.Close(); err != nil {
					t.Fatal(err)
				}
				if i == 0 {
					oldCatalogue, err = os.ReadFile(name)
					if err != nil {
						t.Fatal(err)
					}
					oldOrigin, err = os.ReadFile(name + ".origin")
					if err != nil {
						t.Fatal(err)
					}
				}
			}
			want, err := m.historyRootSnapshot(ctx, first.Scope.IdentityHash)
			if err != nil || len(want.Roots) != 2 {
				t.Fatal(want, err)
			}
			if damage == "entire_catalogue_missing" {
				for _, suffix := range []string{"", ".origin", ".anchor", ".head", ".checkpoints", ".recovery"} {
					if err = os.RemoveAll(name + suffix); err != nil {
						t.Fatal(err)
					}
				}
			} else if damage == "both_missing" {
				if err = os.Remove(name); err != nil {
					t.Fatal(err)
				}
				if err = os.Remove(name + ".origin"); err != nil {
					t.Fatal(err)
				}
			} else {
				if err = os.WriteFile(name, oldCatalogue, 0600); err != nil {
					t.Fatal(err)
				}
				if err = os.WriteFile(name+".origin", oldOrigin, 0600); err != nil {
					t.Fatal(err)
				}
			}
			// Reopening ONE root must restore the entire original roster first.
			for i, owner := range owners {
				s, err := m.openHistoryStore(ctx, owner, store.Options{}, false)
				if err != nil {
					t.Fatal(err)
				}
				got, err := m.historyRootSnapshot(ctx, first.Scope.IdentityHash)
				if err != nil || !reflect.DeepEqual(got, want) {
					s.Close()
					t.Fatalf("complete original membership lost after reopening one producer: got=%+v want=%+v err=%v", got, want, err)
				}
				p, err := s.HistoryProtection(ctx)
				if err != nil || p.Source != sources[i] {
					t.Fatal("source changed", p, err)
				}
				pending, err := s.Pending(ctx)
				if err != nil || len(pending) != 1 || pending[0].ID != jobs[i].ID {
					t.Fatal("accepted job changed", pending, err)
				}
				body, err := s.ReadBlob(ctx, entries[i].Local)
				if err != nil {
					t.Fatal(err)
				}
				raw, err := io.ReadAll(body)
				body.Close()
				if err != nil || string(raw) != owner.Root {
					t.Fatal("accepted body changed", err)
				}
				if err = s.Close(); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
