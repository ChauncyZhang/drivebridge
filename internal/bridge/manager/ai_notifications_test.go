package manager

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
)

func saveNotificationFixture(t *testing.T, ctx context.Context, repo *ai.Repository, mount model.MountID, reason ai.WaitReason, lastError string) ai.Task {
	t.Helper()
	task, err := repo.Enqueue(ctx, model.AITarget{MountID: mount}, lastError, uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	task.LastError = lastError
	task.State = "stopped"
	if reason != "" {
		task.State = "waiting_condition"
		task.Wait = &ai.WaitState{Reason: reason}
	}
	task, err = repo.SaveTask(ctx, task)
	if err != nil {
		t.Fatal(err)
	}
	return task
}

func TestAINotificationsRespectPreferenceAndCoalesceDocumentFailures(t *testing.T) {
	m, mount, _, stop := fixture(t, nil)
	defer stop()
	ctx := context.Background()
	root, err := m.aiRoot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	repo, err := ai.OpenRepository(root)
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	first := saveNotificationFixture(t, ctx, repo, mount, "", "credential_unavailable")
	claimed, err := m.claimAITaskNotification(ctx, repo, first)
	if err != nil || !claimed {
		t.Fatal("first blocker suppressed", err)
	}
	second := saveNotificationFixture(t, ctx, repo, mount, "", "credential_unavailable")
	claimed, err = m.claimAITaskNotification(ctx, repo, second)
	if err != nil || claimed {
		t.Fatal("same account/cause notified once per document", err)
	}
	core, err := config.Load(m.options.ConfigFile)
	if err != nil {
		t.Fatal(err)
	}
	core.Mounts[0].Notify = false
	if err = config.Save(m.options.ConfigFile, core); err != nil {
		t.Fatal(err)
	}
	disabled := saveNotificationFixture(t, ctx, repo, mount, "", "another_blocker")
	claimed, err = m.claimAITaskNotification(ctx, repo, disabled)
	if err != nil || claimed {
		t.Fatal("mount notification preference ignored", err)
	}
}

func TestAINotificationsRequireCommittedVersionAndOriginalAccount(t *testing.T) {
	m, mount, _, stop := fixture(t, nil)
	defer stop()
	ctx := context.Background()
	spec, err := m.spec(ctx, mount)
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
	current := ai.FailureScope{ConfigID: hashConfig(m.ConfigFile()), MountID: mount, ProfileID: spec.Profile.ID, IdentityHash: spec.Profile.IdentityHash}
	previous := current
	previous.IdentityHash = strings.Repeat("b", 64)
	for _, scope := range []ai.FailureScope{previous, current} {
		failure := model.AIFailure{SchemaVersion: 1, Seq: 1, Domain: "directory", Generation: 1, EpisodeID: uuid.NewString(), EvidenceHash: uuid.NewString(),
			Failure: model.OnlineFailure{Cause: "auth_required"}, Target: model.AITarget{Type: "directory_entry", MountID: mount, ProfileID: scope.ProfileID, EntryID: model.EntryID(uuid.NewString())}}
		page := model.AIFailurePage{SchemaVersion: 1, MountID: mount, ProfileID: scope.ProfileID, IdentityHash: scope.IdentityHash,
			Next: 1, Through: 1, Done: true, Items: []model.AIFailure{failure}}
		if _, err := repo.AcceptFailurePage(ctx, scope, page, 0); err != nil {
			t.Fatal("cannot register the original task", err)
		}
		tasks, err := repo.Tasks(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var task ai.Task
		for _, candidate := range tasks {
			if candidate.Target == failure.Target {
				task = candidate
				break
			}
		}
		if task.ID == "" {
			t.Fatal("the original failure did not produce a task")
		}
		task.State = "waiting_condition"
		task.Wait = &ai.WaitState{Reason: ai.WaitCredentials, TaskID: task.ID, CycleID: task.CycleID, OwnerKey: task.OwnerKey,
			EpisodeID: task.EpisodeID, Target: task.Target, Since: time.Now()}
		if claimed, err := m.claimAITaskNotification(ctx, repo, task); err != nil || claimed {
			t.Fatal("an unpublished wait consumed a notification", claimed, err)
		}
		task, err = repo.SaveTask(ctx, task)
		if err != nil {
			t.Fatal(err)
		}
		if claimed, err := m.claimAITaskNotification(ctx, repo, task); err != nil || claimed != (scope == current) {
			t.Fatal("obsolete account consumed the new account's notification", claimed, err)
		}
		if scope == current {
			if _, err := repo.Cancel(ctx, task.ID); err != nil {
				t.Fatal(err)
			}
			task.Wait.Reason = ai.WaitPermission
			if claimed, err := m.claimAITaskNotification(ctx, repo, task); err != nil || claimed {
				t.Fatal("a canceled task consumed a new notification", claimed, err)
			}
		}
	}
}

func TestAINotificationsGroupActionableWaitsAcrossSettingsChanges(t *testing.T) {
	m, mount, _, stop := fixture(t, nil)
	defer stop()
	ctx := context.Background()
	root, err := m.aiRoot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	repo, err := ai.OpenRepository(root)
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	claim := func(reason ai.WaitReason) (bool, error) {
		task := saveNotificationFixture(t, ctx, repo, mount, reason, "external_condition")
		return m.claimAITaskNotification(ctx, repo, task)
	}
	settings := config.DefaultAISettings()
	for i := 0; i < 20; i++ {
		claimed, err := claim(ai.WaitCredentials)
		if err != nil || claimed != (i == 0) {
			t.Fatal("same login reason generated repeated notifications", i, claimed, err)
		}
		if i == 0 {
			if _, err := config.SaveAISettings(ctx, config.AISettingsPath(m.options.ConfigFile), 0, settings); err != nil {
				t.Fatal(err)
			}
		}
	}
	if claimed, err := claim(ai.WaitPermission); err != nil || !claimed {
		t.Fatal("different actionable reason suppressed", err)
	}
	if claimed, err := claim(ai.WaitAIConfiguration); err != nil || !claimed {
		t.Fatal("AI setup repair need was not notified", err)
	}
	if claimed, err := claim(ai.WaitAIConfiguration); err != nil || claimed {
		t.Fatal("same AI setup problem notified repeatedly", err)
	}
	for _, reason := range []ai.WaitReason{ai.WaitWorker, ai.WaitService, ai.WaitObservation, ai.WaitDailyBudget, ai.WaitCycleBudget} {
		if claimed, err := claim(reason); err != nil || claimed {
			t.Fatal("transient/automatic wait generated manual notification", reason, err)
		}
	}
	core, err := config.Load(m.options.ConfigFile)
	if err != nil {
		t.Fatal(err)
	}
	core.Profiles[0].IdentityHash = strings.Repeat("b", 64)
	if err := config.Save(m.options.ConfigFile, core); err != nil {
		t.Fatal(err)
	}
	if claimed, err := claim(ai.WaitCredentials); err != nil || !claimed {
		t.Fatal("different account identity inherited old notification suppression", err)
	}
}
