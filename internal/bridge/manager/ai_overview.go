package manager

import (
	"context"

	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
)

func (m *Manager) aiFailureOverview(ctx context.Context, repo *ai.Repository) (ai.FailureOverview, error) {
	settings, err := config.LoadAISettings(config.AISettingsPath(m.ConfigFile()))
	if err != nil {
		return ai.FailureOverview{}, err
	}
	var modelEpoch string
	scopes := map[model.MountID]ai.ActionableWaitScope{}
	configID := hashConfig(m.ConfigFile())
	if settings.Mode != "off" {
		core, err := m.LoadConfig(ctx)
		if err != nil {
			return ai.FailureOverview{}, err
		}
		settings, _ = effectiveAISettings(settings, core)
		modelEpoch = ai.ModelConfigurationEpoch(settings)
		remotes := make(map[model.RemoteID]model.ProfileID, len(core.Remotes))
		for _, remote := range core.Remotes {
			if !remote.MountRemoved {
				remotes[remote.ID] = remote.ProfileID
			}
		}
		profiles := make(map[model.ProfileID]model.Profile, len(core.Profiles))
		for _, profile := range core.Profiles {
			profiles[profile.ID] = profile
		}
		credentials := map[model.ProfileID]string{}
		for _, mount := range core.Mounts {
			profile := profiles[remotes[mount.RemoteID]]
			if mount.Archived || !aiMountAllowed(settings, mount.ID) || profile.ID == "" || profile.IdentityHash == "" {
				continue
			}
			epoch, observed := credentials[profile.ID]
			if !observed {
				// An unreadable or inconsistent event cannot corroborate a wait.
				// Its individual task stays visible.
				epoch, _ = m.aiCredentialEpoch(ctx, profile)
				credentials[profile.ID] = epoch
			}
			scopes[mount.ID] = ai.ActionableWaitScope{Scope: ai.FailureScope{
				ConfigID: configID, MountID: mount.ID, ProfileID: profile.ID, IdentityHash: profile.IdentityHash,
			}, CredentialEpoch: epoch}
		}
	}
	out, err := repo.FailureOverview(ctx, scopes, configID, modelEpoch, 100)
	if err != nil {
		return out, err
	}
	if probe := m.visibleRetainedConnectionProbe(ctx, repo); probe != nil {
		if len(out.Tasks) == 100 {
			out.Tasks = out.Tasks[1:]
		}
		out.Tasks = append(out.Tasks, ai.OverviewTask{Task: *probe})
	}
	for i := range out.Tasks {
		out.Tasks[i].Task = publicAITask(out.Tasks[i].Task)
	}
	return out, nil
}
