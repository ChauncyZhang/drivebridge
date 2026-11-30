package feishu

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/rclone/rclone/internal/bridge/buildinfo"
	"github.com/rclone/rclone/internal/bridge/manager"
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/spf13/cobra"
)

func newAIEvaluationCommand(o CommandOptions) *cobra.Command {
	command := &cobra.Command{Use: "_ai_evaluation MANIFEST [JOURNAL]", Hidden: true}
	command.Args = func(c *cobra.Command, args []string) error {
		if preflight, _ := c.Flags().GetBool("preflight"); preflight {
			return exactArgs(1)(c, args)
		}
		return exactArgs(2)(c, args)
	}
	command.Flags().String("run-file", "", "Select a frozen file evaluation by JSON and preserve its execution across restarts")
	command.Flags().String("prepare", "", "Read the prepared evaluation slot from this JSON file")
	command.Flags().String("provision-file", "", "Create and independently verify the dedicated cloud fixture base from this JSON file")
	command.Flags().String("prepare-file", "", "Observe the baseline of the dedicated mounted fixture in this JSON file")
	command.Flags().Bool("submit-file", false, "Save the prepared fixture through the native mount once")
	command.Flags().String("attach-task", "", "Observe the original authenticated runner task for the prepared slot")
	command.Flags().Bool("verify-file", false, "Independently download the prepared evaluation file")
	command.Flags().Bool("file-batch", false, "Advance one frozen file run in the journal directory")
	command.Flags().Bool("audit", false, "Audit saved evidence without resuming work")
	command.Flags().Bool("preflight", false, "Check the live runner, original budget and native mount without writing a journal")
	command.Flags().StringArray("audit-journal", nil, "Additional saved journals or journal directories to include in the audit")
	command.RunE = commandRun(o, func(ctx context.Context, m *manager.Manager, args []string) (any, error) {
		commit := buildinfo.CleanSourceRevision()
		if commit == "" {
			return nil, manager.ErrConfig
		}
		audit, _ := command.Flags().GetBool("audit")
		batch, _ := command.Flags().GetBool("file-batch")
		preflight, _ := command.Flags().GetBool("preflight")
		journals, _ := command.Flags().GetStringArray("audit-journal")
		if audit || batch || preflight {
			if audit && batch || preflight && (audit || batch) || !audit && len(journals) != 0 {
				return nil, manager.ErrConfig
			}
			for _, flag := range []string{"run-file", "prepare", "prepare-file", "provision-file", "submit-file", "attach-task", "verify-file"} {
				if command.Flags().Changed(flag) {
					return nil, manager.ErrConfig
				}
			}
			if preflight {
				ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
				defer cancel()
				return m.PreflightAIEvaluation(ctx, args[0], commit)
			}
			options := manager.AIEvaluationResumeOptions{ManifestPath: args[0], JournalPath: args[1], SourceCommit: commit}
			if audit {
				return m.AuditAIEvaluation(ctx, options, journals)
			}
			ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
			defer cancel()
			return m.AdvanceAIEvaluationFileBatch(ctx, options)
		}
		if len(journals) != 0 {
			return nil, manager.ErrConfig
		}
		options := manager.AIEvaluationResumeOptions{ManifestPath: args[0], JournalPath: args[1], SourceCommit: commit}
		var err error
		request := manager.AIEvaluationResumeRequest{AttachTaskID: flagString(command, "attach-task"),
			VerifyFile: flagString(command, "verify-file") == "true", SubmitFile: flagString(command, "submit-file") == "true"}
		if path := flagString(command, "run-file"); path != "" {
			request.RunFile, err = readAIEvaluationInput[manager.AIEvaluationFilePreparation](path)
			if err != nil {
				return nil, err
			}
		}
		if path := flagString(command, "prepare"); path != "" {
			request.Prepare, err = readAIEvaluationInput[manager.AIEvaluationPreparation](path)
			if err != nil {
				return nil, err
			}
		}
		if path := flagString(command, "prepare-file"); path != "" {
			request.PrepareFile, err = readAIEvaluationInput[manager.AIEvaluationFilePreparation](path)
			if err != nil {
				return nil, err
			}
		}
		if path := flagString(command, "provision-file"); path != "" {
			request.ProvisionFile, err = readAIEvaluationInput[manager.AIEvaluationFilePreparation](path)
			if err != nil {
				return nil, err
			}
		}
		timeout := 45 * time.Second
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		return m.ResumeAIEvaluation(ctx, options, request)
	})
	return command
}

func readAIEvaluationInput[T any](path string) (*T, error) {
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
	var prepare T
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
