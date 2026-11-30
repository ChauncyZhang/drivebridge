package feishu

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
	"time"

	"github.com/rclone/rclone/internal/bridge/manager"
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/spf13/cobra"
)

func newAIEvaluationCommand(o CommandOptions) *cobra.Command {
	command := &cobra.Command{Use: "_ai_evaluation MANIFEST JOURNAL", Hidden: true, Args: exactArgs(2)}
	command.Flags().String("prepare", "", "Read the prepared evaluation slot from this JSON file")
	command.Flags().String("attach-task", "", "Observe the original authenticated runner task for the prepared slot")
	command.RunE = commandRun(o, func(ctx context.Context, m *manager.Manager, args []string) (any, error) {
		commit, err := aiEvaluationSource()
		if err != nil {
			return nil, err
		}
		request := manager.AIEvaluationResumeRequest{AttachTaskID: flagString(command, "attach-task")}
		if path := flagString(command, "prepare"); path != "" {
			request.Prepare, err = readAIEvaluationPreparation(path)
			if err != nil {
				return nil, err
			}
		}
		ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		return m.ResumeAIEvaluation(ctx, manager.AIEvaluationResumeOptions{ManifestPath: args[0], JournalPath: args[1], SourceCommit: commit}, request)
	})
	return command
}

func aiEvaluationSource() (string, error) {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "", manager.ErrConfig
	}
	var revision, modified string
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			revision = s.Value
		case "vcs.modified":
			modified = s.Value
		}
	}
	if revision == "" || modified != "false" {
		return "", manager.ErrConfig
	}
	return revision, nil
}

func readAIEvaluationPreparation(path string) (*manager.AIEvaluationPreparation, error) {
	if !filepath.IsAbs(path) {
		return nil, manager.ErrConfig
	}
	if err := platform.CheckNoSymlinks(path); err != nil {
		return nil, err
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var prepare manager.AIEvaluationPreparation
	d := json.NewDecoder(io.LimitReader(f, 8<<10))
	d.DisallowUnknownFields()
	if err := d.Decode(&prepare); err != nil {
		return nil, err
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return nil, manager.ErrConfig
	}
	return &prepare, nil
}
