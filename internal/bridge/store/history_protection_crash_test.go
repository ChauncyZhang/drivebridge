package store

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

type protectionCrashIO struct{ nativeIO }

func (protectionCrashIO) SyncDir(path string) error {
	if err := (nativeIO{}).SyncDir(path); err != nil {
		return err
	}
	if strings.HasPrefix(filepath.Base(path), "protection-") {
		if _, err := os.Stat(filepath.Join(path, "manifest.json")); err == nil {
			os.Exit(77)
		}
	}
	return nil
}
func TestProtectedStoreCrashAfterBackupBeforeFloor(t *testing.T) {
	old, dir, sc := openTest(t)
	e := entry(t, old, "data.txt")
	e, _ = stage(t, old, e, "before crash")
	old.Close()
	domain := filepath.Join(filepath.Dir(dir), filepath.Base(dir)+"-domain")
	input := struct {
		Root, Domain string
		Scope        Scope
	}{dir, domain, sc}
	raw, _ := json.Marshal(input)
	name := filepath.Join(dir, "owned-crash-case.json")
	if err := os.WriteFile(name, raw, 0600); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := exec.Command(exe, "-test.run=^TestProtectedStoreCrashHelper$")
	child.Env = append(os.Environ(), "DRIVEBRIDGE_TEST_STORE_PROTECTION_CRASH="+name)
	output, err := child.CombinedOutput()
	exit, ok := err.(*exec.ExitError)
	if !ok || exit.ExitCode() != 77 {
		t.Fatal("did not stop after durable backup before reader floor", err, string(output))
	}
	if protectionSchema(t, dir) != "2" {
		t.Fatal("crash committed unready protocol")
	}
	completed, err := filepath.Glob(filepath.Join(dir, "upgrades", "protection-*", "manifest.json"))
	if err != nil || len(completed) != 1 {
		t.Fatal("completed backup lost on crash", completed, err)
	}
	original, err := os.ReadFile(completed[0])
	if err != nil {
		t.Fatal(err)
	}
	// The original legacy writer may still accept work before a floor commits.
	// A retry must back up that newer transaction, not reuse the stale baseline.
	old, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err = old.BindScope(ctx, sc); err != nil {
		t.Fatal(err)
	}
	if _, _, err = old.Stage(ctx, e.ID, nil, strings.NewReader("after crash")); err != nil {
		t.Fatal(err)
	}
	old.Close()
	next, err := OpenProtected(ctx, dir, sc, domain, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	r := upgradeRecord(t, next)
	if filepath.Join(dir, filepath.FromSlash(r.Manifest)) == completed[0] {
		t.Fatal("stale pre-crash backup adopted after newer accepted work")
	}
	again, err := os.ReadFile(completed[0])
	if err != nil || string(again) != string(original) {
		t.Fatal("durable interrupted-attempt backup overwritten", err)
	}
	current, err := next.Entry(ctx, e.ID)
	if err != nil || read(t, next, current.Local) != "after crash" {
		t.Fatal("new accepted work lost", err)
	}
	backup := filepath.Dir(filepath.Join(dir, filepath.FromSlash(r.Manifest)))
	body, err := os.ReadFile(filepath.Join(backup, "blobs", string(current.Local)))
	if err != nil || string(body) != "after crash" {
		t.Fatal("retry did not back up latest accepted bytes", err)
	}
}
func TestProtectedStoreCrashHelper(t *testing.T) {
	name := os.Getenv("DRIVEBRIDGE_TEST_STORE_PROTECTION_CRASH")
	if name == "" {
		t.Skip("controlled crash helper")
	}
	raw, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	var input struct {
		Root, Domain string
		Scope        Scope
	}
	if err = json.Unmarshal(raw, &input); err != nil {
		t.Fatal(err)
	}
	s, err := OpenProtected(ctx, input.Root, input.Scope, input.Domain, Options{IO: protectionCrashIO{}})
	if s != nil {
		s.Close()
	}
	t.Fatal("crash point not reached", err)
}
