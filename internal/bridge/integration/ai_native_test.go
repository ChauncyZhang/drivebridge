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
	if os.Getenv("DRIVEBRIDGE_NATIVE_ALLOW_MOUNT") != "1" {
		t.Fatal("explicit native mount acceptance flag is required")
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
	keyDir := config.AILocalKeyDir(config.AISettingsPath(h.paths.ConfigFile))
	ref := "local:" + uuid.NewString()
	synthetic := []byte("sk-synthetic-only")
	if err := platform.SaveLocalAISecret(h.ctx, keyDir, ref, synthetic); err != nil {
		t.Fatal("native local key file write failed")
	}
	clear(synthetic)
	defer platform.DeleteLocalAISecret(context.Background(), keyDir, ref)
	secrets := platform.NewAISecretsWithLocalDir(keyDir)
	defer secrets.Close()
	point := ""
	if runtime.GOOS == "darwin" {
		home, er := os.UserHomeDir()
		if er != nil {
			t.Fatal(er)
		}
		point = filepath.Join(home, "Shared", "DriveBridge-AI-Acceptance-"+uuid.NewString())
		if err := os.Mkdir(point, 0700); err != nil {
			t.Fatal(err)
		}
		defer os.Remove(point)
	}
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
	if runtime.GOOS == "windows" {
		point = strings.TrimRight(point, `\`) + `\`
	}
	if !filepath.IsAbs(point) {
		t.Fatal("native driver did not return an absolute mount point")
	}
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
	writeNativeAIInput(t, file, local)
	entry := h.entry("document.md")
	var calls atomic.Int32
	client := syntheticAIClientWithCredential(t, &calls, strings.NewReplacer("<mark>", "", "</mark>", "").Replace, secrets, ref)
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
	firstCalls := calls.Load()
	if firstCalls != requestsPerFormatRepair {
		t.Fatal("first native repair did not use local-key-authenticated Responses", firstCalls)
	}
	const next = "alpha <mark>native rule reuse</mark> gamma\n\nstable anchor 中文😀\n\ntail\n"
	const expected = "alpha native rule reuse gamma\n\nstable anchor 中文😀\n\ntail\n"
	writeNativeAIInput(t, file, next)
	entry = h.entry("document.md")
	if err := h.engine.SyncEntry(h.ctx, entry.ID); err != nil {
		t.Fatal(err)
	}
	body, err = os.ReadFile(file)
	if err != nil || string(body) != expected || h.cloud.doc(t, h.docToken) != expected || calls.Load() != firstCalls {
		t.Fatal("native rule reuse did not finish locally and remotely without another model call", err)
	}
	writeEvidence(t, "DRIVEBRIDGE_NATIVE_EVIDENCE_DIR", "ai-native-"+runtime.GOOS+"-"+uuid.NewString()+".json", map[string]any{
		"platform": runtime.GOOS, "model": "synthetic-stateful", "local_key_file": true, "native_mount": true,
		"confirmed": task.Completed, "rule_count": len(task.Rules), "first_model_calls": firstCalls, "reuse_model_calls": calls.Load() - firstCalls,
	})
}

func writeNativeAIInput(t *testing.T, name, input string) {
	t.Helper()
	f, err := os.OpenFile(name, os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString(input)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err != nil || closeErr != nil {
		t.Fatal("native local save failed", err, closeErr)
	}
}
