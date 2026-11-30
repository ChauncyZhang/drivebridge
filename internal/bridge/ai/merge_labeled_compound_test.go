package ai

import (
	"testing"

	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/stretchr/testify/require"
)

func TestAIMergeLabeledUnequalReplacementPreservesIndependentRemoteChanges(t *testing.T) {
	base := "金额：100\n备注：原记录\n"
	local := "金额：120\n备注：原记录\n"
	remote := "金额：110\n备注：已复核\n需保留原凭据\n"
	capture := mergeCapture(t, base, local, remote)
	response := wholePatch(capture, "金额：120\n备注：已复核\n需保留原凭据\n")
	response.Decisions = []model.AIDecision{
		{Choice: "selected_local", Sources: []model.AISourceRange{{SourceRef: "local", End: len("金额：120\n")}},
			Discarded: []model.AISourceRange{{SourceRef: "remote", End: len("金额：110\n")}}},
		{Choice: "preserved", Sources: []model.AISourceRange{{SourceRef: "remote", Start: len("金额：110\n"), End: len(remote)}}},
	}
	changes, err := mergeChanges(capture)
	require.NoError(t, err)
	require.Len(t, changes, 4, "the explicit stable field labels identify the conflicting amount and each independent change")
	for _, change := range changes {
		require.False(t, change.Ambiguous)
	}
	out, err := ValidateProposal(capture, response, config.DefaultAISettings())
	require.NoError(t, err)
	require.Equal(t, response.Patches[0].Replacement, string(out.Body))

	for _, invalid := range []string{"金额：120\n备注：原记录\n", "金额：115\n备注：已复核\n需保留原凭据\n"} {
		response.Patches[0].Replacement = invalid
		_, err = ValidateProposal(capture, response, config.DefaultAISettings())
		require.ErrorIs(t, err, ErrInvalidProposal)
	}
}

func TestAIMergeDoesNotInferCorrespondenceFromRepeatedOrReorderedLabels(t *testing.T) {
	for _, scenario := range []string{"repeated", "repeated_mixed_separators", "reordered", "fenced"} {
		t.Run(scenario, func(t *testing.T) {
			base, local := "金额：100\n备注：原记录\n", "金额：120\n备注：原记录\n"
			remote := "备注：已复核\n金额：110\n需保留原凭据\n"
			switch scenario {
			case "repeated":
				remote = "金额：110\n备注：已复核\n金额：130\n需保留原凭据\n"
			case "repeated_mixed_separators":
				remote = "金额：110\n备注：已复核\n金额: 130\n需保留原凭据\n"
			case "fenced":
				fence := "~~~text\n"
				end := "~~~\n"
				base, local = fence+base+end, fence+local+end
				remote = fence + "金额：110\n备注：已复核\n需保留原凭据\n" + end
			}
			capture := mergeCapture(t, base, local, remote)
			changes, err := mergeChanges(capture)
			require.NoError(t, err)
			require.Len(t, changes, 2)
			require.True(t, changes[1].Ambiguous, "the existing compound edit remains ambiguous")
			response := wholePatch(capture, local)
			_, err = ValidateProposal(capture, response, config.DefaultAISettings())
			require.ErrorIs(t, err, ErrInvalidProposal)
		})
	}
}
