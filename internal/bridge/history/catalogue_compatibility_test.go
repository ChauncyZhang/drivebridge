package history_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/gofrs/flock"
	"github.com/rclone/rclone/internal/bridge/history"
	"github.com/rclone/rclone/internal/bridge/store"
)

type oldHistoryCase struct {
	Options                  history.Options
	Scope                    store.Scope
	StoreRoot                string
	Bodies                   []string
	LeaseID, ProbeID, Result string
}

func TestCatalogueRejectsActualOldProcessesAndPreservesExistingLease(t *testing.T) {
	binary := os.Getenv("DRIVEBRIDGE_TEST_OLD_HISTORY_BINARY")
	if binary == "" {
		t.Skip("compatibility acceptance requires an exact old-source helper binary; see T06 gate")
	}
	s, options, _ := fixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	scope, err := s.Scope(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	root := filepath.Dir(options.Dir)
	input := oldHistoryCase{Options: options, Scope: scope, StoreRoot: filepath.Join(root, "legacy-source-store"), Bodies: []string{"one", "two", "three"}, Result: filepath.Join(root, "old-result.json")}
	name := filepath.Join(root, "old-case.json")
	save := func() {
		raw, _ := json.Marshal(input)
		if err := os.WriteFile(name, raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	command := func(mode string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, binary, "-test.run=^TestDriveBridgeOldHistoryProcess$")
		cmd.Env = append(os.Environ(), "DRIVEBRIDGE_OLD_HISTORY_CASE="+name, "DRIVEBRIDGE_OLD_HISTORY_MODE="+mode)
		return cmd
	}
	save()
	if output, err := command("seed").CombinedOutput(); err != nil {
		t.Fatal("actual old source failed to seed v1 repository", err, string(output))
	}
	var seeded struct {
		Versions     []history.Version
		Source       string
		Acknowledged uint64
	}
	raw, err := os.ReadFile(input.Result)
	if err != nil || json.Unmarshal(raw, &seeded) != nil || len(seeded.Versions) != 3 {
		t.Fatal("invalid original archive fixture", err)
	}
	input.LeaseID, input.ProbeID = seeded.Versions[2].ID, seeded.Versions[1].ID
	save()
	child := command("hold")
	stdin, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	child.Stderr = &stderr
	if err = child.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	defer func() {
		if !waited {
			_ = child.Process.Kill()
			_ = child.Wait()
		}
	}()
	scanner := bufio.NewScanner(stdout)
	waitFor := func(marker string) {
		for scanner.Scan() {
			if scanner.Text() == marker {
				return
			}
		}
		t.Fatal("old process failed to reach controlled checkpoint", marker, scanner.Err(), stderr.String())
	}
	waitFor("DRIVEBRIDGE_OLD_READY")
	r, err := history.Open(ctx, options)
	if err != nil || readCatalogueSchema(t, options.Dir) != 2 {
		t.Fatal("v1 repository was not migrated", err)
	}
	if output, err := command("probe").CombinedOutput(); err != nil {
		t.Fatal("old newly started process bypassed floor", err, string(output))
	}
	if _, err = stdin.Write([]byte{'a'}); err != nil {
		t.Fatal(err)
	}
	waitFor("DRIVEBRIDGE_OLD_CHECKED")
	var checks map[string]bool
	raw, err = os.ReadFile(input.Result)
	if err != nil || json.Unmarshal(raw, &checks) != nil || !checks["version_rejected"] || !checks["lease_rejected"] || !checks["pin_rejected"] {
		t.Fatal("already-open old repository bypassed floor", checks, err)
	}
	leasePath := func(id string) string {
		h := sha256.Sum256([]byte(id))
		return filepath.Join(options.Dir, "leases", hex.EncodeToString(h[:])+".lock")
	}
	probe := flock.New(leasePath(input.ProbeID))
	ok, err := probe.TryLock()
	if err != nil || !ok {
		t.Fatal("failed old LeaseVersion leaked its read lock", err)
	}
	_ = probe.Unlock()
	existing := flock.New(leasePath(input.LeaseID))
	if ok, err := existing.TryLock(); err != nil || ok {
		if ok {
			_ = existing.Unlock()
		}
		t.Fatal("migration broke the existing old read lease", err)
	}
	policy := history.RetentionPolicy{Now: time.Now().Add(60 * 24 * time.Hour), Keep: 30 * 24 * time.Hour, MinimumVersions: 1, Acknowledged: map[string]uint64{seeded.Source: seeded.Acknowledged}}
	if _, err = r.Compact(ctx, policy); err != nil {
		t.Fatal(err)
	}
	if body, err := r.Read(ctx, input.LeaseID, "local"); err != nil || string(body) != "one" {
		t.Fatal("existing lease was not in final publication protection", string(body), err)
	}
	if readCatalogueSchema(t, options.Dir) != 2 {
		t.Fatal("publication lowered the floor")
	}
	if output, err := command("probe").CombinedOutput(); err != nil {
		t.Fatal("old process restarted after publication bypassed floor", err, string(output))
	}
	if _, err = stdin.Write([]byte{'b'}); err != nil {
		t.Fatal(err)
	}
	if err = child.Wait(); err != nil {
		t.Fatal("old held process failed", err, stderr.String())
	}
	waited = true
	if _, err = r.Compact(ctx, policy); err != nil {
		t.Fatal(err)
	}
	if _, err = r.Version(ctx, input.LeaseID); !errors.Is(err, history.ErrBodyUnavailable) {
		t.Fatal("released historical version was not expired", err)
	}
	if _, err = r.Clean(ctx, policy.Now.Add(8*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if readCatalogueSchema(t, options.Dir) != 2 {
		t.Fatal("cleanup lowered the floor")
	}
	// The upgrade backup is protected independently of retention and lease
	// expiry. Its pre-upgrade Git object remains readable after normal cleanup.
	backupGit := filepath.Join(options.Dir, "history.git")
	object := seeded.Versions[1].Bodies["local"].OID
	readBackup := exec.CommandContext(ctx, "git", "--git-dir="+backupGit, "cat-file", "blob", object)
	readBackup.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_NO_REPLACE_OBJECTS=1")
	if body, err := readBackup.Output(); err != nil || string(body) != "two" {
		t.Fatal("upgrade backup data was reclaimed", string(body), err)
	}
}

func TestCatalogueMigrationRejectsCorruptOldGitBodyBeforeCommitting(t *testing.T) {
	binary := os.Getenv("DRIVEBRIDGE_TEST_OLD_HISTORY_BINARY")
	if binary == "" {
		t.Skip("requires exact old-source compatibility helper")
	}
	s, options, _ := fixture(t)
	ctx := context.Background()
	scope, err := s.Scope(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	root := filepath.Dir(options.Dir)
	input := oldHistoryCase{Options: options, Scope: scope, StoreRoot: filepath.Join(root, "legacy-source-store"), Bodies: []string{"controlled original"}, Result: filepath.Join(root, "old-result.json")}
	name := filepath.Join(root, "old-case.json")
	raw, _ := json.Marshal(input)
	if err = os.WriteFile(name, raw, 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(binary, "-test.run=^TestDriveBridgeOldHistoryProcess$")
	cmd.Env = append(os.Environ(), "DRIVEBRIDGE_OLD_HISTORY_CASE="+name, "DRIVEBRIDGE_OLD_HISTORY_MODE=seed")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatal(err, string(output))
	}
	var seeded struct{ Versions []history.Version }
	raw, err = os.ReadFile(input.Result)
	if err != nil || json.Unmarshal(raw, &seeded) != nil || len(seeded.Versions) != 1 {
		t.Fatal("invalid controlled archive", err)
	}
	oid := seeded.Versions[0].Bodies["local"].OID
	if len(oid) != 40 {
		t.Fatal("unexpected original object ID")
	}
	before, beforeErr := os.ReadFile(filepath.Join(options.Dir, "active.json"))
	objectPath := filepath.Join(options.Dir, "history.git", "objects", oid[:2], oid[2:])
	if err = os.Chmod(objectPath, 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(objectPath, []byte("damaged actual Git object"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = history.Open(ctx, options); err == nil {
		t.Fatal("corrupt original body accepted as an upgrade backup")
	}
	after, afterErr := os.ReadFile(filepath.Join(options.Dir, "active.json"))
	if string(after) != string(before) || os.IsNotExist(beforeErr) != os.IsNotExist(afterErr) {
		t.Fatal("floor published over an unverified original body")
	}
}
