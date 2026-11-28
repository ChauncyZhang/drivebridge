package store

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

func TestProtectedStoreActualOldWriterOwnershipAndRestart(t *testing.T) {
	for _, oldFloor := range []int{2, 3, 4, 5} {
		t.Run(strconv.Itoa(oldFloor), func(t *testing.T) {
			binary := os.Getenv("DRIVEBRIDGE_TEST_OLD_STORE_BINARY")
			if binary == "" {
				t.Skip("actual compatibility acceptance requires exact old-source binary")
			}
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(root, "legacy-mount")
			sc := testScope()
			domain := filepath.Join(root, "global")
			input := struct {
				Root   string
				Floor  int
				Scope  Scope
				Result string
			}{Root: dir, Floor: oldFloor, Scope: sc, Result: filepath.Join(root, "old-result.json")}
			raw, _ := json.Marshal(input)
			name := filepath.Join(root, "old-case.json")
			if err = os.WriteFile(name, raw, 0600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			command := func(mode string) *exec.Cmd {
				c := exec.CommandContext(ctx, binary, "-test.run=^TestDriveBridgeOldStoreProcess$")
				c.Env = append(os.Environ(), "DRIVEBRIDGE_TEST_OLD_STORE_CASE="+name, "DRIVEBRIDGE_TEST_OLD_STORE_MODE="+mode)
				return c
			}
			if out, err := command("seed").CombinedOutput(); err != nil {
				t.Fatal("actual old producer seed", err, string(out))
			}
			var seeded struct {
				Entry      model.Entry
				Job        model.Job
				ManagedKey string
				Bundle     model.AIBundleRef
			}
			raw, err = os.ReadFile(input.Result)
			if err != nil || json.Unmarshal(raw, &seeded) != nil || seeded.Job.ID == "" {
				t.Fatal("invalid old producer input", err)
			}
			holder := command("hold")
			out, err := holder.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			in, err := holder.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			holder.Stderr = os.Stderr
			if err = holder.Start(); err != nil {
				t.Fatal(err)
			}
			waited := false
			defer func() {
				in.Close()
				if !waited {
					_ = holder.Process.Kill()
					_ = holder.Wait()
				}
			}()
			scan := bufio.NewScanner(out)
			if !scan.Scan() || scan.Text() != "OLD_STORE_READY" {
				t.Fatal("old writer did not acquire original ownership", scan.Text(), scan.Err())
			}
			// No direct bbolt read of the live old worker. Upgrade may only proceed once
			// its original exclusive mount ownership has actually been released.
			if s, err := OpenProtected(ctx, dir, sc, domain, Options{}); !errors.Is(err, ErrLocked) {
				if s != nil {
					s.Close()
				}
				t.Fatal("upgraded live old worker", err)
			}
			created, err := filepath.Glob(filepath.Join(dir, "upgrades", "protection-*"))
			if err != nil || len(created) != 0 {
				t.Fatal("protocol upgrade backup started without ownership", created, err)
			}
			if _, err = in.Write([]byte("x")); err != nil {
				t.Fatal(err)
			}
			if err = holder.Wait(); err != nil {
				t.Fatal(err)
			}
			waited = true
			if protectionSchema(t, dir) != strconv.Itoa(oldFloor) {
				t.Fatal("live old writer rejection modified original floor")
			}
			s, err := OpenProtected(ctx, dir, sc, domain, Options{})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			pending, err := s.Pending(ctx)
			if err != nil || len(pending) != 1 || pending[0].ID != seeded.Job.ID || read(t, s, seeded.Entry.Local) != "legacy store original" {
				t.Fatal("upgrade changed original accepted job/body", pending, err)
			}
			// The ownership fact must come from the exact old producer's actual
			// entry/job, without filling fields in any old task or request.
			owner := protectionRequest(dir, sc)
			snapshot, err := s.HistoryProtectionSnapshot(ctx, owner)
			if err != nil {
				t.Fatal(err)
			}
			owner.ExpectedSource = snapshot.Protection.Source
			originalTarget := model.AITarget{MountID: sc.MountID, EntryID: seeded.Entry.ID, JobID: seeded.Job.ID}
			fact, err := s.AITargetOwnership(ctx, model.AITargetOwnershipRequest{Owner: owner, Target: originalTarget})
			if err != nil || fact.OriginalTarget != originalTarget || fact.Target.Type != "file_entry" || fact.Target.ProfileID != sc.ProfileID || fact.IdentityHash != sc.IdentityHash || fact.Revision != snapshot.Revision {
				t.Fatal("actual old entry/job ownership was not preserved as read-only evidence", fact, err)
			}

			if oldFloor == 3 || oldFloor == 4 {
				if err := s.view(ctx, func(tx *bolt.Tx) error {
					refs, err := managedBasesTx(tx)
					if err != nil {
						return err
					}
					if refs[seeded.ManagedKey] != seeded.Entry.Local {
						return ErrIntegrity
					}
					return nil
				}); err != nil {
					t.Fatal("old managed base/identity reference lost", err)
				}
			}
			if oldFloor == 5 {
				ref, err := s.AIBundle(ctx, "task:legacy")
				if err != nil || ref != seeded.Bundle || read(t, s, model.BlobID(ref.ID)) != "legacy pinned codec artifact" {
					t.Fatal("actual old AI pin/artifact lost", ref, err)
				}
			}
			record := upgradeRecord(t, s)
			if record.BeforeSchema != oldFloor || record.OriginalAbsent {
				t.Fatal("did not back up actual old data", record)
			}
			if err = s.Close(); err != nil {
				t.Fatal(err)
			}
			if out, err := command("probe").CombinedOutput(); err != nil {
				t.Fatal("new old process accepted protocol store", err, string(out))
			}
			s, err = OpenProtected(ctx, dir, sc, domain, Options{})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if _, _, err = s.Stage(ctx, seeded.Entry.ID, nil, strings.NewReader("new protected reference")); err != nil {
				t.Fatal(err)
			}
			s.Close()
			if out, err := command("probe").CombinedOutput(); err != nil {
				t.Fatal("old restart after new reference commit accepted protocol store", err, string(out))
			}
			if protectionSchema(t, dir) != "6" {
				t.Fatal("ordinary commits lowered reader floor")
			}
		})
	}
}
