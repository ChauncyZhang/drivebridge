package integration

import (
	"context"
	"github.com/google/uuid"
	"github.com/rclone/rclone/cmd/mountlib"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestNativeAIAutonomy(t *testing.T) {
	optIn(t, "DRIVEBRIDGE_NATIVE", "DRIVEBRIDGE_REQUIRE_NATIVE")
	if os.Getenv("DRIVEBRIDGE_NATIVE_ALLOW_MOUNT") != "1" || os.Getenv("DRIVEBRIDGE_NATIVE_ALLOW_KEYCHAIN") != "1" {
		t.Fatal("explicit native mount and temporary keychain acceptance flags are required")
	}
	if runtime.GOOS != "darwin" && runtime.GOOS != "windows" {
		t.Fatal("AI native acceptance requires macOS or Windows")
	}
	method := os.Getenv("DRIVEBRIDGE_NATIVE_ENGINE")
	if method == "" {
		method = "cmount"
	}
	_, mount := mountlib.ResolveMountMethod(method)
	if mount == nil {
		t.Fatal("required native mount method/driver is unavailable")
	}
	h := newHarness(t)
	_ = h.read("document.md")
	settings := config.DefaultAISettings()
	settings.Mode = "auto"
	settings.PolicyRevision = 1
	settings.AllowedMounts = []model.MountID{h.scope.MountID}
	h.aiSettings = &settings
	h.restart()
	ref := "ai/native-acceptance/" + uuid.NewString()
	secret := []byte("sk-native-synthetic-not-a-real-key")
	if err := platform.SaveAISecret(h.ctx, ref, secret); err != nil {
		t.Fatal("native secure store write failed")
	}
	defer platform.DeleteAISecret(context.Background(), ref)
	secrets := platform.NewAISecrets()
	got, err := secrets.Load(h.ctx, ref)
	secrets.Close()
	if err != nil || string(got) != string(secret) {
		t.Fatal("native secure store round trip failed")
	}
	clear(got)
	clear(secret)
	point := filepath.Join(h.root, "native-ai")
	if runtime.GOOS == "darwin" {
		home, er := os.UserHomeDir()
		if er != nil {
			t.Fatal(er)
		}
		point = filepath.Join(home, "Shared", "DriveBridge-AI-Acceptance-"+uuid.NewString())
	}
	if err = os.Mkdir(point, 0700); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(point)
	options := mountlib.Opt
	options.Daemon = false
	options.AllowOther = false
	options.AllowRoot = false
	options.DeviceName = "DriveBridge AI acceptance"
	if runtime.GOOS == "darwin" {
		options.NoAppleXattr = true
		options.ExtraOptions = append(options.ExtraOptions, "local")
	}
	mountErrors, unmount, actual, err := mount(h.vfs, point, &options)
	if err != nil {
		t.Fatal("native mount failed")
	}
	if actual != "" {
		point = actual
	}
	defer func() {
		if er := unmount(); er != nil {
			t.Error(er)
		}
		h.vfs = nil
	}()
	file := filepath.Join(point, "document.md")
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err = os.Stat(file); err == nil {
			break
		}
		select {
		case er := <-mountErrors:
			t.Fatal(er)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("native file not visible")
		}
		time.Sleep(20 * time.Millisecond)
	}
	local := "alpha <mark>native repair</mark> gamma\n\nstable anchor 中文😀\n\ntail\n"
	f, err := os.OpenFile(file, os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.Write([]byte(local))
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		t.Fatal("native local save failed")
	}
	entry := h.entry("document.md")
	var calls atomic.Int32
	client := syntheticAIClient(t, &calls)
	repo, err := ai.OpenRepository(filepath.Join(h.root, "ai"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	pipeline := ai.Pipeline{Repository: repo, Worker: aiEnginePort{h}, Model: client, Settings: func(context.Context) (config.AISettings, error) { return settings, nil }}
	task, err := repo.Enqueue(h.ctx, model.AITarget{MountID: entry.MountID, EntryID: entry.ID, DiagnosticCycle: uuid.NewString()}, "unsupported_content", string(entry.Local))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 20; i++ {
		next, er := pipeline.Process(h.ctx, task)
		if er != nil {
			t.Fatal(er)
		}
		task, er = repo.SaveTask(h.ctx, next)
		if er != nil {
			t.Fatal(er)
		}
		if task.State == "verifying" {
			if er = h.engine.SyncEntry(h.ctx, entry.ID); er != nil {
				t.Fatal(er)
			}
		}
		if task.State == "completed" {
			break
		}
		if task.State == "stopped" || task.State == "stale" {
			t.Fatal("native AI pipeline stopped", task.LastError)
		}
	}
	if task.State != "completed" || task.Completed == nil || len(task.Rules) != 1 {
		t.Fatal("native first repair/learning was not confirmed")
	}
	body, err := os.ReadFile(file)
	if err != nil || !strings.Contains(string(body), "native repair") || strings.Contains(string(body), "<mark>") {
		t.Fatal("native publication/readback mismatch")
	}
	writeEvidence(t, "DRIVEBRIDGE_NATIVE_EVIDENCE_DIR", "ai-native-"+runtime.GOOS+"-"+uuid.NewString()+".json", map[string]any{"platform": runtime.GOOS, "model": "synthetic-stateful", "native_secure_store": true, "native_mount": true, "confirmed": task.Completed, "rule_count": len(task.Rules), "model_calls": calls.Load()})
}
