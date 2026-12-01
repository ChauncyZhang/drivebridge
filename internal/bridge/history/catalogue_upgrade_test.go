package history_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gofrs/flock"
	"github.com/rclone/rclone/internal/bridge/history"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
)

func seedEmptyLegacyCatalogue(t *testing.T, o history.Options, active []byte) {
	t.Helper()
	if err := platform.EnsurePrivateDir(o.Dir); err != nil {
		t.Fatal(err)
	}
	account, _ := json.Marshal(map[string]any{"schema": 1, "profile": o.ProfileID, "identity": o.IdentityHash})
	if err := os.WriteFile(filepath.Join(o.Dir, "account.json"), account, 0600); err != nil {
		t.Fatal(err)
	}
	if active != nil {
		if err := os.WriteFile(filepath.Join(o.Dir, "active.json"), active, 0600); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("git", "init", "--bare", "--initial-branch=history", filepath.Join(o.Dir, "history.git"))
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatal(err, string(output))
	}
}

func readCatalogueSchema(t *testing.T, dir string) int {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "active.json"))
	if err != nil {
		t.Fatal("missing committed catalogue", err)
	}
	var c struct{ Schema int }
	if json.Unmarshal(raw, &c) != nil {
		t.Fatal("invalid catalogue")
	}
	return c.Schema
}

func TestCatalogueMigrationRequiresIdentityAndKeepsExactBeforeImage(t *testing.T) {
	for _, scenario := range []string{"absent", "explicit_v1", "wrong_identity", "unknown_schema", "malformed"} {
		t.Run(scenario, func(t *testing.T) {
			_, o, _ := fixture(t)
			before := []byte("{\n  \"schema\": 1, \"active\": \"history.git\"\n}\n")
			switch scenario {
			case "absent":
				before = nil
			case "unknown_schema":
				before = []byte(`{"schema":99,"active":"history.git"}`)
			case "malformed":
				before = []byte(`{"schema":1,`)
			}
			seedEmptyLegacyCatalogue(t, o, before)
			if scenario == "wrong_identity" {
				o.IdentityHash = "different-account"
			}
			_, err := history.Open(context.Background(), o)
			if scenario == "wrong_identity" || scenario == "unknown_schema" || scenario == "malformed" {
				if err == nil || scenario == "wrong_identity" && !errors.Is(err, model.ErrIdentityChanged) {
					t.Fatal("invalid account or catalogue migrated", err)
				}
				after, readErr := os.ReadFile(filepath.Join(o.Dir, "active.json"))
				if readErr != nil || string(after) != string(before) {
					t.Fatal("failed open changed original catalogue", readErr)
				}
				if _, err = os.Stat(filepath.Join(o.Dir, "catalogue-v1-backup.json")); !os.IsNotExist(err) {
					t.Fatal("unvalidated account created an upgrade backup", err)
				}
				return
			}
			if err != nil || readCatalogueSchema(t, o.Dir) != 2 {
				t.Fatal("reader floor was not migrated", err)
			}
			raw, err := os.ReadFile(filepath.Join(o.Dir, "catalogue-v1-backup.json"))
			var backup struct {
				Profile  model.ProfileID
				Identity string
				Before   []byte
				Absent   bool
				SHA256   string
			}
			if err != nil || json.Unmarshal(raw, &backup) != nil || backup.Profile != o.ProfileID || backup.Identity != o.IdentityHash || string(backup.Before) != string(before) || backup.Absent != (before == nil) {
				t.Fatal("exact identity-bound v1 before-image missing", err)
			}
			h := sha256.Sum256(before)
			if backup.SHA256 != hex.EncodeToString(h[:]) {
				t.Fatal("backup is not bound to original bytes")
			}
			if _, err = history.Open(context.Background(), o); err != nil {
				t.Fatal("migration not restart-safe", err)
			}
			after, _ := os.ReadFile(filepath.Join(o.Dir, "catalogue-v1-backup.json"))
			if string(after) != string(raw) {
				t.Fatal("reopen replaced the original upgrade backup")
			}
		})
	}
}

func TestCatalogueMigrationAndPublicationUseOriginalLockAndPreserveFloor(t *testing.T) {
	s, o, en := fixture(t)
	seedEmptyLegacyCatalogue(t, o, []byte(`{"schema":1,"active":"history.git"}`))
	lock := flock.New(filepath.Join(o.Dir, "history.lock"))
	if err := lock.Lock(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	_, err := history.Open(ctx, o)
	cancel()
	if err == nil || readCatalogueSchema(t, o.Dir) != 1 {
		t.Fatal("migration bypassed the original history.lock", err)
	}
	if err = lock.Unlock(); err != nil {
		t.Fatal(err)
	}
	ctx = context.Background()
	r, err := history.Open(ctx, o)
	if err != nil || readCatalogueSchema(t, o.Dir) != 2 {
		t.Fatal("migration failed after original lock release", err)
	}
	for _, body := range []string{"one", "two", "three"} {
		if _, _, err = s.Stage(ctx, en.ID, nil, strings.NewReader(body)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = r.Ingest(ctx, s); err != nil {
		t.Fatal(err)
	}
	source, ack, _ := s.HistoryCursor(ctx)
	policy := history.RetentionPolicy{Now: time.Now().Add(60 * 24 * time.Hour), Keep: 30 * 24 * time.Hour, MinimumVersions: 1, Acknowledged: map[string]uint64{source: ack}}
	for i := 0; i < 2; i++ {
		if _, err = r.Compact(ctx, policy); err != nil || readCatalogueSchema(t, o.Dir) != 2 {
			t.Fatal("publication lowered reader floor", err)
		}
		if _, err = r.Clean(ctx, policy.Now.Add(8*24*time.Hour)); err != nil || readCatalogueSchema(t, o.Dir) != 2 {
			t.Fatal("cleanup lowered reader floor", err)
		}
	}
}

func TestCatalogueCommittedBackupRepairsItsMirrorWithoutChangingEpoch(t *testing.T) {
	for _, scenario := range []string{"missing", "damaged"} {
		t.Run(scenario, func(t *testing.T) {
			_, o, _ := fixture(t)
			seedEmptyLegacyCatalogue(t, o, []byte(`{"schema":1,"active":"history.git"}`))
			if _, err := history.Open(context.Background(), o); err != nil {
				t.Fatal(err)
			}
			name := filepath.Join(o.Dir, "catalogue-v1-backup.json")
			before, _ := os.ReadFile(name)
			catalogue, _ := os.ReadFile(filepath.Join(o.Dir, "active.json"))
			if scenario == "missing" {
				if err := os.Remove(name); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(name, []byte("damaged mirror"), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := history.Open(context.Background(), o); err != nil {
				t.Fatal("committed backup mirror could not recover", err)
			}
			after, err := os.ReadFile(name)
			current, _ := os.ReadFile(filepath.Join(o.Dir, "active.json"))
			if err != nil || string(after) != string(before) || string(current) != string(catalogue) {
				t.Fatal("backup mirror was lost or recovery changed active epoch", err)
			}
			if scenario == "damaged" {
				hash := sha256.Sum256([]byte("damaged mirror"))
				prior, err := os.ReadFile(filepath.Join(o.Dir, "catalogue-v1-backup.previous-"+hex.EncodeToString(hash[:])+".json"))
				if err != nil || string(prior) != "damaged mirror" {
					t.Fatal("damaged mirror evidence was discarded", err)
				}
			}
		})
	}
}

func TestCatalogueMigrationRejectsBrokenOriginalGitBeforePublishingFloor(t *testing.T) {
	_, o, _ := fixture(t)
	before := []byte(`{"schema":1,"active":"history.git"}`)
	seedEmptyLegacyCatalogue(t, o, before)
	if err := os.WriteFile(filepath.Join(o.Dir, "history.git", "refs", "heads", "history"), []byte(strings.Repeat("a", 40)+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err := history.Open(context.Background(), o)
	if err == nil {
		t.Fatal("broken original Git was accepted as an upgrade backup")
	}
	after, _ := os.ReadFile(filepath.Join(o.Dir, "active.json"))
	if string(after) != string(before) {
		t.Fatal("reader floor published before verifying the original Git backup")
	}
}
