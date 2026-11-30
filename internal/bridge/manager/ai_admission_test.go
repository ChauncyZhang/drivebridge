package manager

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
)

func TestAIRunnerPublicationRejectsRevokedPolicy(t *testing.T) {
	for _, scenario := range []string{"off", "scope_revoked", "policy_changed", "worker_stopped", "worker_replaced"} {
		t.Run(scenario, func(t *testing.T) {
			m, mount, _, stop := fixture(t, nil)
			defer stop()
			ctx := context.Background()
			if scenario == "worker_replaced" {
				spawn := m.spawn
				m.spawn = func(ctx context.Context, args []string, log string) (int, error) {
					if slices.Contains(args, "_ai_runner") {
						return 0, ErrUnavailable
					}
					return spawn(ctx, args, log)
				}
			}
			if scenario == "worker_stopped" || scenario == "worker_replaced" {
				if _, err := m.Start(ctx, mount, true); err != nil {
					t.Fatal(err)
				}
			}
			s := config.DefaultAISettings()
			s.Mode, s.Endpoint, s.Model, s.AllowedMounts = "auto", "https://example.invalid/responses", "controlled", []model.MountID{mount}
			path := config.AISettingsPath(m.ConfigFile())
			s, err := config.SaveAISettings(ctx, path, s.Revision, s)
			if err != nil {
				t.Fatal(err)
			}
			root, err := m.aiRoot(ctx)
			if err != nil {
				t.Fatal(err)
			}
			repo, err := ai.OpenRepository(root)
			if err != nil {
				t.Fatal(err)
			}
			defer repo.Close()
			task, err := repo.EnqueueWithLimit(ctx, model.AITarget{MountID: mount, EntryID: "original"}, "original", "content", s.Budgets.QueueSize)
			if err != nil {
				t.Fatal(err)
			}
			task.State, task.ResumeState = "waiting_worker", "diagnosing"
			task.Capture = &model.AICapture{Expected: model.AIExpected{Target: task.Target, PolicyRevision: s.PolicyRevision}}
			task, err = repo.SaveTask(ctx, task)
			if err != nil {
				t.Fatal(err)
			}
			runner := &ai.Runner{Repository: repo, WithQueueAdmission: m.aiRunnerQueueAdmission(repo), BindQueueObservation: m.bindAIWorkerObservation}
			runner.Process = func(ctx context.Context, current ai.Task) (ai.Task, error) {
				switch scenario {
				case "off":
					s.Mode = "off"
				case "scope_revoked":
					s.AllowedMounts = []model.MountID{model.MountID(uuid.NewString())}
				case "policy_changed":
					s.UseLearnedRules = !s.UseLearnedRules
				case "worker_stopped", "worker_replaced":
					if err := m.call(ctx, mount, "/status", nil, nil); err != nil {
						t.Fatal("original worker did not answer:", err)
					}
					if err := m.Stop(context.Background(), mount, time.Second); err != nil {
						t.Fatal(err)
					}
					if scenario == "worker_replaced" {
						if _, err := m.Start(context.Background(), mount, true); err != nil {
							t.Fatal(err)
						}
					}
				}
				if scenario != "worker_stopped" && scenario != "worker_replaced" {
					if _, err := config.SaveAISettings(ctx, path, s.Revision, s); err != nil {
						t.Fatal(err)
					}
				}
				current.State, current.ResumeState = "diagnosing", ""
				return current, nil
			}
			if err := runner.Tick(ctx); err != nil {
				t.Fatal(err)
			}
			got, err := repo.Task(ctx, task.ID)
			if err != nil || got.State != task.State || got.ResumeState != task.ResumeState || got.CycleID != task.CycleID || !got.NextAt.After(time.Now()) {
				t.Fatalf("old policy published active work: state=%s resume=%s, %v", got.State, got.ResumeState, err)
			}
		})
	}
}

func TestAIFailureAdmissionUsesCurrentWorkerBeforeSlowHistory(t *testing.T) {
	for _, scenario := range []string{"stopped", "slow_history"} {
		t.Run(scenario, func(t *testing.T) {
			m, mount, _, stop := fixture(t, nil)
			defer stop()
			ctx := context.Background()
			if _, err := m.Start(ctx, mount, true); err != nil {
				t.Fatal(err)
			}
			spec, err := m.spec(ctx, mount)
			if err != nil {
				t.Fatal(err)
			}
			ep, _, err := m.readEndpoint(mount)
			if err != nil {
				t.Fatal(err)
			}
			s := config.DefaultAISettings()
			s.Mode, s.Endpoint, s.Model, s.AllowedMounts = "auto", "https://example.invalid/responses", "controlled", []model.MountID{mount}
			if _, err = config.SaveAISettings(ctx, config.AISettingsPath(m.ConfigFile()), s.Revision, s); err != nil {
				t.Fatal(err)
			}
			repo, err := ai.OpenRepository(filepath.Join(spec.Paths.Root, "test-queue"))
			if err != nil {
				t.Fatal(err)
			}
			defer repo.Close()
			scope := ai.FailureScope{ConfigID: hashConfig(m.ConfigFile()), MountID: mount, ProfileID: spec.Profile.ID, IdentityHash: spec.Profile.IdentityHash}
			page := model.AIFailurePage{SchemaVersion: 1, MountID: mount, ProfileID: spec.Profile.ID, IdentityHash: spec.Profile.IdentityHash, Done: true, Next: 1, Through: 1}
			page.Items = []model.AIFailure{{SchemaVersion: 1, Seq: 1, EpisodeID: "original", Domain: "directory", EvidenceHash: "original-evidence", Target: model.AITarget{Type: "directory_entry", MountID: mount, ProfileID: spec.Profile.ID, EntryID: model.EntryID(uuid.NewString())}, Failure: model.OnlineFailure{Cause: "api_error_unknown"}}}
			want := "queued"
			if scenario == "stopped" {
				if _, err := repo.AcceptFailurePage(ctx, scope, page, 0); err != nil {
					t.Fatal(err)
				}
				if err := m.Stop(ctx, mount, time.Second); err != nil {
					t.Fatal(err)
				}
				// Even a scan that just completed before Stop holds an
				// obsolete worker descriptor at publication time.
				if err := m.promoteScannedAIFailures(ctx, repo, []aiFailureMountScan{{scope: scope, worker: ep, enabled: true}}); err != nil {
					t.Fatal(err)
				}
				want = "waiting_slot"
			} else {
				historyRead := make(chan struct{}, 1)
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					out := envelope{InstanceID: ep.InstanceID, PID: ep.PID, MountID: mount, ConfigFile: ep.ConfigFile, Ready: true, Data: json.RawMessage(`[]`)}
					switch r.URL.Path {
					case "/ai/failures":
						out.Data, _ = json.Marshal(page)
					case "/history/status":
						historyRead <- struct{}{}
						<-r.Context().Done()
						return
					}
					_ = json.NewEncoder(w).Encode(out)
				}))
				defer server.Close()
				fake := ep
				fake.Address = server.URL
				if err := m.writeEndpoint(mount, fake); err != nil {
					t.Fatal(err)
				}
				defer func() { _ = m.writeEndpoint(mount, ep) }()
				poll, cancel := context.WithTimeout(ctx, 3*time.Second)
				defer cancel()
				err := m.pollAIFailures(poll, repo)
				if err != nil && !errors.Is(err, context.DeadlineExceeded) {
					t.Fatal(err)
				}
				select {
				case <-historyRead:
				default:
					t.Fatal("history dependency was not exercised")
				}
			}
			if scenario == "stopped" {
				if err := m.pollAIFailures(ctx, repo); err != nil {
					t.Fatal(err)
				}
			}
			tasks, err := repo.Tasks(ctx)
			if err != nil || len(tasks) != 1 || tasks[0].State != want {
				var got string
				if len(tasks) == 1 {
					got = tasks[0].State
				}
				t.Fatalf("queue disposition got %s (%d tasks), want %s: %v", got, len(tasks), want, err)
			}
		})
	}
}

func TestAISettingsLegacyFolderUsesAccountDriveWithoutResave(t *testing.T) {
	m, account, _, stop := fixture(t, nil)
	defer stop()
	ctx := context.Background()
	folder := model.MountID(uuid.NewString())
	if err := m.admittedConfigUpdate(ctx, func(c *config.Config) error {
		remote := &c.Remotes[0]
		remote.AccountRoot, remote.FolderToken = true, accountToken(remote.ProfileID)
		manual := model.Remote{ID: model.RemoteID(uuid.NewString()), Name: "existing folder", ProfileID: remote.ProfileID, FolderToken: "existing_folder", NewMDPolicy: "docx"}
		c.Remotes = append(c.Remotes, manual)
		mount := c.Mounts[0]
		mount.ID, mount.RemoteID, mount.Name = folder, manual.ID, "existing folder"
		mount.Mountpoint += "-folder"
		c.Mounts = append(c.Mounts, mount)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s := config.DefaultAISettings()
	s.Mode, s.Endpoint, s.Model, s.AllowedMounts = "auto", "https://example.invalid/responses", "controlled", []model.MountID{folder}
	s, err := config.SaveAISettings(ctx, config.AISettingsPath(m.ConfigFile()), s.Revision, s)
	if err != nil {
		t.Fatal(err)
	}
	root, err := m.aiRoot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	repo, err := ai.OpenRepository(root)
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	closeServer, err := m.serveAI(ctx, root, repo, nil, &ai.Runner{Repository: repo})
	if err != nil {
		t.Fatal(err)
	}
	defer closeServer()
	view, err := m.AISettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var task ai.Task
	for _, id := range []model.MountID{account, folder} {
		target := model.AITarget{MountID: id, EntryID: "original"}
		err = m.callAI(ctx, "/enqueue", aiEnqueueRequest{target, "original", "hash"}, &task)
		if (err == nil) != (id == account) {
			t.Errorf("runtime scope disagrees with sole account %s for mount %s: %v", account, id, err)
		}
	}
	if view.AutomaticMount != account || len(view.Settings.AllowedMounts) != 1 || view.Settings.AllowedMounts[0] != account || view.Settings.Revision != s.Revision {
		t.Fatalf("effective settings did not report the current single drive at original revision: %+v", view.Settings)
	}
	if err := m.admittedConfigUpdate(ctx, func(c *config.Config) error {
		other := model.Profile{ID: model.ProfileID(uuid.NewString()), Name: "another profile", Brand: "feishu"}
		c.Profiles = append(c.Profiles, other)
		c.Remotes[1].ProfileID = other.ID
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	view, err = m.AISettings(ctx)
	if err != nil || view.AutomaticMount != "" || len(view.Settings.AllowedMounts) != 1 || view.Settings.AllowedMounts[0] != folder {
		t.Fatalf("the same mount ID on a separate profile cross-authorized the account drive: %+v %v", view.Settings, err)
	}
}

func discoverAndObserveTestFailures(ctx context.Context, m *Manager, repo *ai.Repository, scope ai.FailureScope) error {
	spec, err := m.spec(ctx, scope.MountID)
	if err != nil {
		return err
	}
	observed, err := m.discoverAIMountFailures(ctx, repo, spec, scope, nil)
	if err != nil || observed.InstanceID == "" {
		return err
	}
	return m.observeAIMountFailures(ctx, repo, scope, observed, nil)
}

func TestAIQueuePublicationWaitsForCoreConfigWriter(t *testing.T) {
	m, mount, _, stop := fixture(t, nil)
	defer stop()
	ctx := context.Background()
	s := config.DefaultAISettings()
	s.Mode, s.Endpoint, s.Model, s.AllowedMounts = "auto", "https://example.invalid/responses", "controlled", []model.MountID{mount}
	if _, err := config.SaveAISettings(ctx, config.AISettingsPath(m.ConfigFile()), s.Revision, s); err != nil {
		t.Fatal(err)
	}
	root, err := m.aiRoot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	repo, err := ai.OpenRepository(root)
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	writer, err := privateLock(m.ConfigFile() + ".manager.lock")
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.Lock(); err != nil {
		t.Fatal(err)
	}
	defer writer.Unlock()
	req, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	body, err := json.Marshal(aiEnqueueRequest{model.AITarget{MountID: mount, EntryID: "original"}, "original", "hash"})
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/enqueue", strings.NewReader(string(body))).WithContext(req)
	if _, err := m.aiDispatch(request, repo, nil, &ai.Runner{Repository: repo}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("queue published through a core settings transaction: %v", err)
	}
	rows, err := repo.Tasks(ctx)
	if err != nil || len(rows) != 0 {
		t.Fatalf("wrote %d rows during settings change: %v", len(rows), err)
	}
}

func TestAIWorkerPublicationRejectsDescriptorWithoutRuntimeOwner(t *testing.T) {
	m, mount, _, stop := fixture(t, nil)
	defer stop()
	ctx := context.Background()
	if _, err := m.Start(ctx, mount, true); err != nil {
		t.Fatal(err)
	}
	spec, err := m.spec(ctx, mount)
	if err != nil {
		t.Fatal(err)
	}
	worker, key, err := m.readEndpoint(mount)
	if err != nil {
		t.Fatal(err)
	}
	scope := ai.FailureScope{ConfigID: hashConfig(m.ConfigFile()), MountID: mount, ProfileID: spec.Profile.ID, IdentityHash: spec.Profile.IdentityHash}
	if !m.currentAIWorker(ctx, scope, worker) {
		t.Fatal("fixture failed to identify the live runtime owner")
	}
	if err := m.Stop(ctx, mount, time.Second); err != nil {
		t.Fatal(err)
	}
	// A process that dies cannot remove its IPC files. Restore the exact
	// descriptor and local control key while leaving the kernel lock free.
	if err := os.WriteFile(filepath.Join(spec.Paths.Root, worker.KeyRef), []byte(key), 0600); err != nil {
		t.Fatal(err)
	}
	if err := m.writeEndpoint(mount, worker); err != nil {
		t.Fatal(err)
	}
	if _, _, err := m.readEndpoint(mount); err != nil {
		t.Fatal("stale descriptor must still be locally readable:", err)
	}
	if m.currentAIWorker(ctx, scope, worker) {
		t.Fatal("stale descriptor replaced the need for a live runtime owner")
	}

	retiredPath := workerInstanceLockPath(spec.Paths.Root, worker.InstanceID)
	if err := os.WriteFile(retiredPath, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if m.currentAIWorker(ctx, scope, worker) {
		t.Fatal("unlocked instance file proved a live worker")
	}
	// A direct restart owns the mount runtime lock before it has created
	// a new endpoint. The old descriptor must never borrow its ownership.
	replacement, err := privateLock(m.runtimeLockPath(mount))
	if err != nil {
		t.Fatal(err)
	}
	if err := replacement.Lock(); err != nil {
		t.Fatal(err)
	}
	defer replacement.Close()
	if m.currentAIWorker(ctx, scope, worker) {
		t.Fatal("stale endpoint borrowed the replacement's mount runtime lock")
	}
	if err := replacement.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Start(ctx, mount, true); err != nil {
		t.Fatal(err)
	}
	fresh, _, err := m.readEndpoint(mount)
	if err != nil || fresh.InstanceID == worker.InstanceID || !m.currentAIWorker(ctx, scope, fresh) {
		t.Fatalf("replacement did not prove its own worker instance: %v", err)
	}
	if _, err := os.Lstat(retiredPath); !os.IsNotExist(err) {
		t.Fatalf("replacement kept the retired worker instance file: %v", err)
	}
}
