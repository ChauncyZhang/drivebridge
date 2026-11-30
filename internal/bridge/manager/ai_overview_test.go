package manager

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/stretchr/testify/require"
)

func TestAIOverviewCoalescesCurrentLoginWaitsBeyondRecentTaskLimit(t *testing.T) {
	m, mount, _, stop := fixture(t, nil)
	defer stop()
	ctx := context.Background()
	spec, err := m.spec(ctx, mount)
	require.NoError(t, err)
	s := config.DefaultAISettings()
	s.Mode, s.Endpoint, s.Model, s.AllowedMounts = "auto", "https://example.invalid/responses", "fixture", []model.MountID{mount}
	s, err = config.SaveAISettings(ctx, config.AISettingsPath(m.ConfigFile()), 0, s)
	require.NoError(t, err)
	require.NoError(t, m.recordAICredentialEpoch(ctx, spec.Profile.ID, spec.Profile.IdentityHash))
	credential, err := m.aiCredentialEpoch(ctx, spec.Profile)
	require.NoError(t, err)
	root, err := m.aiRoot(ctx)
	require.NoError(t, err)
	repo, err := ai.OpenRepository(root)
	require.NoError(t, err)
	defer repo.Close()
	current := ai.FailureScope{ConfigID: hashConfig(m.ConfigFile()), MountID: mount, ProfileID: spec.Profile.ID, IdentityHash: spec.Profile.IdentityHash}
	old := current
	old.IdentityHash = strings.Repeat("b", 64)
	var waiting, permission, modelSetup string
	var superseded model.AIFailure
	for _, scope := range []ai.FailureScope{old, current} {
		n := 1
		if scope == current {
			n = 25
		}
		page := model.AIFailurePage{SchemaVersion: 1, MountID: mount, ProfileID: scope.ProfileID, IdentityHash: scope.IdentityHash,
			Next: uint64(n), Through: uint64(n), Done: true}
		expected := map[model.EntryID]int{}
		for i := range n {
			id := model.EntryID(uuid.NewString())
			cause := "auth_required"
			if scope == current && i == 20 {
				cause = "permission_denied"
			}
			expected[id] = i
			page.Items = append(page.Items, model.AIFailure{SchemaVersion: 1, Seq: uint64(i + 1), Domain: "directory", Generation: 1,
				EpisodeID: uuid.NewString(), EvidenceHash: uuid.NewString(), Failure: model.OnlineFailure{Cause: cause},
				Target: model.AITarget{Type: "directory_entry", MountID: mount, ProfileID: scope.ProfileID, EntryID: id}})
			if scope == current && i == 0 {
				superseded = page.Items[len(page.Items)-1]
			}
		}
		_, err := repo.AcceptFailurePage(ctx, scope, page, 0)
		require.NoError(t, err)
		tasks, err := repo.Tasks(ctx)
		require.NoError(t, err)
		for _, task := range tasks {
			i, found := expected[task.Target.EntryID]
			if !found {
				continue
			}
			task.State = "waiting_condition"
			task.Wait = &ai.WaitState{
				Reason: ai.WaitCredentials, Condition: ai.ResumeCondition{Event: "capture_changed", Epoch: "original-capture", CredentialEpoch: credential},
				TaskID: task.ID, CycleID: task.CycleID, OwnerKey: task.OwnerKey, EpisodeID: task.EpisodeID, Target: task.Target, ResumeState: "diagnosing", Since: time.Now(),
			}
			if scope == current {
				switch i {
				case 0:
					waiting = task.ID
					task.Capture = &model.AICapture{Sources: []model.AISource{{Body: []byte("private-overview-fixture")}}}
				case 20:
					task.Wait.Reason = ai.WaitPermission
					permission = task.ID
				case 21:
					task.Wait.Condition.CredentialEpoch = "prior-credential-epoch"
				case 22:
					task.Wait.Reason = ai.WaitService
				case 24:
					modelSetup = task.ID
					task.Wait.Reason = ai.WaitAIConfiguration
					task.Wait.Condition = ai.ResumeCondition{Event: "model_configuration_changed", Epoch: ai.ModelConfigurationEpoch(s)}
				}
			}
			_, err := repo.SaveTask(ctx, task)
			require.NoError(t, err)
			if scope == current && i == 23 {
				_, err = repo.Cancel(ctx, task.ID)
				require.NoError(t, err)
			}
		}
	}
	closeServer, err := m.serveAI(ctx, root, repo, nil, &ai.Runner{Repository: repo})
	require.NoError(t, err)
	defer closeServer()
	type overview struct {
		Ready           bool
		Health          ai.FailureHealth
		ActionableWaits []struct {
			ID, Reason string
			ProfileID  model.ProfileID `json:"profile_id"`
			Count      int
		} `json:"actionable_waits"`
		Tasks []struct {
			ID, State       string
			ActionableGroup string `json:"actionable_group"`
		}
	}
	read := func() overview {
		out, err := m.AIControl(ctx, "overview", nil)
		require.NoError(t, err)
		raw, err := json.Marshal(out)
		require.NoError(t, err)
		require.NotContains(t, string(raw), `"capture"`)
		var v overview
		require.NoError(t, json.Unmarshal(raw, &v))
		return v
	}
	view := read()
	require.True(t, view.Ready)
	require.Equal(t, 26, view.Health.Domains["directory"])
	require.Equal(t, 0, view.Health.Domains["file"])
	require.Equal(t, "issues", view.Health.State)
	require.Len(t, view.ActionableWaits, 3)
	require.Equal(t, "ai_configuration", view.ActionableWaits[0].Reason)
	require.Equal(t, 1, view.ActionableWaits[0].Count)
	require.Empty(t, view.ActionableWaits[0].ProfileID)
	require.Equal(t, "credentials", view.ActionableWaits[1].Reason)
	require.Equal(t, 20, view.ActionableWaits[1].Count)
	require.Equal(t, spec.Profile.ID, view.ActionableWaits[1].ProfileID)
	require.Equal(t, "permission", view.ActionableWaits[2].Reason)
	require.Equal(t, 1, view.ActionableWaits[2].Count)
	membership := map[string]string{}
	for _, task := range view.Tasks {
		membership[task.ID] = task.ActionableGroup
	}
	require.Equal(t, view.ActionableWaits[0].ID, membership[modelSetup])
	require.Equal(t, view.ActionableWaits[1].ID, membership[waiting])
	require.Equal(t, view.ActionableWaits[2].ID, membership[permission])
	for i := range 110 {
		task, err := repo.Enqueue(ctx, model.AITarget{MountID: mount, EntryID: model.EntryID(fmt.Sprintf("completed-%d", i))}, "fixture", "input")
		require.NoError(t, err)
		task.State = "completed"
		_, err = repo.SaveTask(ctx, task)
		require.NoError(t, err)
	}
	view = read()
	require.Len(t, view.Tasks, 100)
	require.Len(t, view.ActionableWaits, 3)
	require.Equal(t, 20, view.ActionableWaits[1].Count, "recent presentation limits must not reduce durable counts")
	for _, task := range view.Tasks {
		require.Empty(t, task.ActionableGroup)
		require.Equal(t, "completed", task.State)
	}
	superseded.Seq = 26
	superseded.EvidenceHash = "newer-producer-evidence"
	superseded.Failure.Cause = "service_unavailable"
	_, err = repo.AcceptFailurePage(ctx, current, model.AIFailurePage{SchemaVersion: 1, MountID: mount, ProfileID: current.ProfileID,
		IdentityHash: current.IdentityHash, After: 25, Through: 26, Next: 26, Done: true, Items: []model.AIFailure{superseded}}, 0)
	require.NoError(t, err)
	original, err := repo.Task(ctx, waiting)
	require.NoError(t, err)
	require.Equal(t, "waiting_condition", original.State)
	require.Equal(t, ai.WaitCredentials, original.Wait.Reason, "the runner still owns state reconciliation")
	require.Equal(t, 19, read().ActionableWaits[1].Count, "newer service failure supersedes this user's login action")
	require.NoError(t, m.recordAICredentialEpoch(ctx, spec.Profile.ID, spec.Profile.IdentityHash))
	view = read()
	require.Len(t, view.ActionableWaits, 1, "re-authorization already observed must not prompt again")
	require.Equal(t, "ai_configuration", view.ActionableWaits[0].Reason)
	s.Model = "updated-model"
	_, err = config.SaveAISettings(ctx, config.AISettingsPath(m.ConfigFile()), s.Revision, s)
	require.NoError(t, err)
	require.Empty(t, read().ActionableWaits)
	_, err = m.aiDispatch(httptest.NewRequest(http.MethodPost, "/overview", nil), repo, nil, nil)
	require.ErrorIs(t, err, ErrConfig)
}
