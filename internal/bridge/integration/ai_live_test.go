package integration

import (
	"context"
	"encoding/json"
	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/cloud"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/manager"
	"github.com/rclone/rclone/internal/bridge/markdown"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/overlay"
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/rclone/rclone/internal/bridge/store"
	syncer "github.com/rclone/rclone/internal/bridge/sync"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLiveAIAutonomy(t *testing.T) {
	optIn(t, "DRIVEBRIDGE_LIVE", "DRIVEBRIDGE_REQUIRE_LIVE")
	if os.Getenv("DRIVEBRIDGE_LIVE_ALLOW_MUTATIONS") != "1" || os.Getenv("DRIVEBRIDGE_LIVE_CONFIRM_ISOLATED") != "1" {
		t.Fatal("explicit live mutations and isolated test folder confirmations required")
	}
	cfg, exe, profileName, parent, aiPath := os.Getenv("DRIVEBRIDGE_LIVE_CONFIG"), os.Getenv("DRIVEBRIDGE_LIVE_CLI"), os.Getenv("DRIVEBRIDGE_LIVE_PROFILE"), os.Getenv("DRIVEBRIDGE_LIVE_FOLDER_TOKEN"), os.Getenv("DRIVEBRIDGE_AI_TEST_SETTINGS")
	if !filepath.IsAbs(cfg) || !filepath.IsAbs(exe) || !filepath.IsAbs(aiPath) || profileName == "" || parent == "" {
		t.Fatal("absolute isolated config/CLI/AI settings, profile and disposable folder required")
	}
	settings, err := config.LoadAISettings(aiPath)
	if err != nil || settings.SecretRef == "" || strings.HasPrefix(settings.SecretRef, "session:") {
		t.Fatal("live AI test requires valid settings with a persistent local or OS credential reference; never put SK in env/argv")
	}
	grants, artifact, err := manager.VerifiedCLICapabilities(exe)
	if err != nil || len(grants) == 0 {
		t.Fatal("installed CLI has no independently pinned mutation capability")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	m, err := manager.New(manager.Options{ConfigFile: cfg, CLIExecutable: exe})
	if err != nil {
		t.Fatal("live manager unavailable")
	}
	defer m.Close()
	profile, err := m.ResolveProfile(ctx, profileName)
	if err != nil {
		t.Fatal("live profile unavailable")
	}
	auth, err := m.Auth(ctx)
	if err != nil {
		t.Fatal(err)
	}
	binding, err := auth.Resolve(ctx, profile.ID)
	if err != nil {
		t.Fatal("verified profile identity unavailable")
	}
	runner, err := auth.ManagedRunner(ctx, profile.ID)
	if err != nil {
		t.Fatal("managed CLI runner unavailable")
	}
	check := func(ctx context.Context) error {
		current, er := auth.Resolve(ctx, profile.ID)
		if er != nil {
			return er
		}
		if current.IdentityHash != binding.IdentityHash {
			return model.ErrIdentityChanged
		}
		return nil
	}
	client, err := cloud.New(runner, cloud.Options{TempDir: t.TempDir(), CheckIdentity: check, Capabilities: grants})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = client.List(ctx, parent); err != nil {
		t.Fatal("isolated parent is not readable")
	}
	secrets := platform.NewAISecretsWithLocalDir(config.AILocalKeyDir(aiPath))
	defer secrets.Close()
	modelClient, err := ai.NewClient(ai.ClientOptions{Endpoint: settings.Endpoint, Model: settings.Model, SecretRef: settings.SecretRef, Secrets: secrets})
	if err != nil {
		t.Fatal(err)
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo, err := ai.OpenRepository(filepath.Join(root, "ai"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	probe, err := repo.EnsureProbe(ctx, modelClient, settings, uuid.NewString())
	if err != nil {
		t.Fatal("real Responses protocol/capability probe failed")
	}
	nonce := uuid.NewString()
	name := "DriveBridge-AI-acceptance-" + nonce
	created, err := client.CreateDoc(ctx, parent, name, []byte("<p>AI acceptance "+nonce+"</p>"))
	if err != nil {
		t.Fatal("creation requires independent reconciliation; not retried; retained name: " + name)
	}
	rows, err := client.List(ctx, parent)
	if err != nil {
		t.Fatal("cannot verify newly created resource location")
	}
	owned := false
	for _, row := range rows {
		if row.Token == created.Token && row.Name == name && row.Type == "docx" {
			owned = true
		}
	}
	if !owned {
		t.Fatal("created resource ownership/location unconfirmed; resource retained")
	}
	defer func() {
		rows, er := client.List(context.Background(), parent)
		if er != nil {
			return
		}
		for _, row := range rows {
			if row.Token == created.Token && row.Name == name && row.Type == "docx" {
				_ = client.Delete(context.Background(), created.Token, model.KindDocx)
			}
		}
	}()
	sc := store.Scope{MountID: model.MountID(uuid.NewString()), ProfileID: profile.ID, RemoteID: model.RemoteID(uuid.NewString()), IdentityHash: binding.IdentityHash, FolderToken: parent}
	s, err := store.Open(filepath.Join(root, "mount"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err = s.BindScope(ctx, sc); err != nil {
		t.Fatal(err)
	}
	raw, err := overlay.New(overlay.Dependencies{Store: s, Cloud: client, ProfileID: profile.ID, MountID: sc.MountID})
	if err != nil {
		t.Fatal(err)
	}
	ofs := raw.(*overlay.Fs)
	defer ofs.Shutdown(ctx)
	if _, err = ofs.List(ctx, ""); err != nil {
		t.Fatal(err)
	}
	obj, err := ofs.NewObject(ctx, name+".md")
	if err != nil {
		t.Fatal(err)
	}
	reader, err := obj.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	body, readErr := io.ReadAll(reader)
	closeErr := reader.Close()
	if readErr != nil || closeErr != nil || !strings.Contains(string(body), nonce) {
		t.Fatal("initial independent document observation failed")
	}
	settings.Mode = "auto"
	settings.AllowedMounts = []model.MountID{sc.MountID}
	settings.LearnRules = true
	settings.UseLearnedRules = true
	engine, err := syncer.New(syncer.Dependencies{Store: s, Cloud: client, CheckIdentity: check, AISettings: func(context.Context) (config.AISettings, error) { return settings, nil }, Publisher: syncer.PublisherFunc(func(ctx context.Context, c model.PublishCandidate) error { _, er := ofs.Publish(ctx, c); return er })}, syncer.Options{})
	if err != nil {
		t.Fatal(err)
	}
	entry, err := s.EntryByRemote(ctx, name+".md")
	if err != nil {
		t.Fatal(err)
	}
	entry, _, err = s.Stage(ctx, entry.ID, nil, strings.NewReader("AI acceptance changed <mark>"+nonce+"</mark>\n"))
	if err != nil {
		t.Fatal(err)
	}
	port := aiEnginePort{&harness{engine: engine}}
	pipeline := ai.Pipeline{Repository: repo, Worker: port, Model: modelClient, Settings: func(context.Context) (config.AISettings, error) { return settings, nil }}
	task, err := repo.Enqueue(ctx, model.AITarget{MountID: sc.MountID, EntryID: entry.ID, DiagnosticCycle: nonce}, "unsupported_content", string(entry.Local))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 20; i++ {
		next, er := pipeline.Process(ctx, task)
		if er != nil {
			t.Fatal("real autonomous processing failed")
		}
		task, er = repo.SaveTask(ctx, next)
		if er != nil {
			t.Fatal(er)
		}
		if task.State == "verifying" {
			if er = engine.SyncEntry(ctx, entry.ID); er != nil {
				t.Fatal("real cloud mutation/readback failed")
			}
		}
		if task.State == "completed" {
			break
		}
		if task.State == "stopped" || task.State == "stale" {
			t.Fatal("real AI stopped: " + task.LastError)
		}
	}
	actual, err := client.FetchDoc(ctx, created.Token, "")
	if err != nil {
		t.Fatal(err)
	}
	view, err := markdown.Decode(actual.XML, actual.Revision)
	if err != nil || !strings.Contains(string(view.Markdown), "changed "+nonce) || task.Completed == nil || len(task.Rules) != 1 {
		t.Fatal("real readback/learning did not confirm desired content")
	}
	entry, _, err = s.Stage(ctx, entry.ID, nil, strings.NewReader("AI acceptance second <mark>"+nonce+"</mark>\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err = engine.SyncEntry(ctx, entry.ID); err != nil {
		t.Fatal("real learned rule reuse failed")
	}
	evidence := map[string]any{"platform": "live-upstream", "cli_artifact_sha256": artifact, "model": settings.Model, "probe": probe, "confirmed": task.Completed, "rules": len(task.Rules), "learning_reuse": "no model call in second save"}
	rawEvidence, _ := json.Marshal(evidence)
	_ = rawEvidence
	writeEvidence(t, "DRIVEBRIDGE_LIVE_EVIDENCE_DIR", "ai-live-"+nonce+".json", evidence)
}
