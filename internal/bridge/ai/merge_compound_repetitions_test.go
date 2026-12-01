package ai

import (
	"testing"

	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/stretchr/testify/require"
)

func TestAIMergeCountsRepeatedIndependentLinesByOccurrence(t *testing.T) {
	const tail = "\n保留原凭据\n\n结尾\n"
	const extra = "\n保留原凭据\n"
	const base = "金额：100\n" + tail
	const local = "金额：120\n" + tail
	const remote = "金额：110\n" + tail + extra
	for _, tc := range []struct {
		name, left, bad string
	}{
		{"remote_repeat", local, local},
		{"shared_repeat_once", local + extra, local},
		{"substring_is_not_the_added_line", local, local + "\n替换成保留原凭据\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			capture := mergeCapture(t, base, tc.left, remote)
			response := wholePatch(capture, tc.bad)
			response.Decisions = []model.AIDecision{
				{Choice: "selected_local", Sources: []model.AISourceRange{{SourceRef: "local", End: len("金额：120\n")}},
					Discarded: []model.AISourceRange{{SourceRef: "remote", End: len("金额：110\n")}}},
				{Choice: "preserved", Sources: []model.AISourceRange{
					{SourceRef: "local", Start: len("金额：120\n"), End: len(tc.left)},
					{SourceRef: "remote", Start: len("金额：110\n"), End: len(remote)},
				}},
			}
			_, err := ValidateProposal(capture, response, config.DefaultAISettings())
			require.ErrorIs(t, err, ErrInvalidProposal, "the unchanged occurrence cannot also stand in for an independent addition")

			response.Patches[0].Replacement = local + extra
			result, err := ValidateProposal(capture, response, config.DefaultAISettings())
			require.NoError(t, err)
			require.Equal(t, local+extra, string(result.Body))
		})
	}
}
