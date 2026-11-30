package syncer

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/stretchr/testify/require"
)

func TestAICompoundMarkdownUsesOriginalDraftAndIndependentRemoteResources(t *testing.T) {
	const common = "\n![原凭据](https://example.invalid/original.png)\n"
	const newImage = "\n![新回执](https://example.invalid/receipt.png)\n"
	const base = "金额：100\n备注：原记录\n" + common
	const local = "金额：120\n备注：原记录\n" + common
	const draft = "金额：130\n备注：原记录\n" + common
	const remote = "金额：110\n备注：已复核\n需保留远端补充行\n" + common + newImage
	const merged = "金额：130\n备注：已复核\n需保留远端补充行\n" + common + newImage

	for _, mode := range []string{"confirmed", "draft_changed", "remote_changed"} {
		t.Run(mode, func(t *testing.T) {
			s, e, provider, entry := plainFileSetup(t, "compound.md", base)
			settings := config.DefaultAISettings()
			settings.Mode, settings.PolicyRevision = "auto", 1
			settings.AllowedMounts = []model.MountID{entry.MountID}
			e.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }
			entry, _, err := s.Stage(bg, entry.ID, nil, strings.NewReader(local))
			require.NoError(t, err)
			provider.file = []byte(remote)
			require.ErrorIs(t, e.SyncEntry(bg, entry.ID), model.ErrVersionChanged)
			conflicts, err := s.Conflicts(bg)
			require.NoError(t, err)
			require.Len(t, conflicts, 1)
			conflict := conflicts[0]
			require.NoError(t, s.SaveDraft(bg, conflict.ID, strings.NewReader(draft)))

			captured, err := e.CaptureAI(bg, model.AITarget{MountID: entry.MountID, EntryID: entry.ID, ConflictID: conflict.ID})
			require.NoError(t, err)
			require.True(t, captured.DraftEdited)
			var draftSource, remoteSource model.AISource
			for _, source := range captured.Sources {
				switch source.Ref {
				case "draft":
					draftSource = source
				case "remote":
					remoteSource = source
				}
				require.NotContains(t, string(source.Body), "example.invalid")
			}
			require.NotEmpty(t, draftSource.Body)
			require.NotEmpty(t, remoteSource.Body)
			response := model.AIResponse{SchemaVersion: "1", Kind: "merge", Assessment: "repairable",
				Patches: []model.AIPatch{{Range: model.AISourceRange{SourceRef: "draft", End: len(draftSource.Body)},
					BeforeSHA256: draftSource.SHA256, Replacement: strings.Replace(string(remoteSource.Body), "金额：110", "金额：130", 1)}},
				Decisions: []model.AIDecision{
					{Choice: "selected_local", Sources: []model.AISourceRange{{SourceRef: "draft", End: len("金额：130\n")}},
						Discarded: []model.AISourceRange{{SourceRef: "remote", End: len("金额：110\n")}}},
					{Choice: "preserved", Sources: []model.AISourceRange{{SourceRef: "remote", Start: len("金额：110\n"), End: len(remoteSource.Body)}}},
				},
			}
			id := uuid.NewString()
			if mode == "confirmed" {
				bad := response
				bad.Patches = append([]model.AIPatch(nil), response.Patches...)
				pos := strings.LastIndex(bad.Patches[0].Replacement, "![新回执]")
				require.Positive(t, pos)
				bad.Patches[0].Replacement = bad.Patches[0].Replacement[:pos]
				_, err = e.ValidateAIPlan(bg, model.AIPlanRequest{Expected: captured.Expected, Response: bad, RequestID: uuid.NewString()})
				require.ErrorIs(t, err, ai.ErrInvalidProposal)
				require.Zero(t, provider.writes)
			}
			validation, err := e.ValidateAIPlan(bg, model.AIPlanRequest{Expected: captured.Expected, Response: response, RequestID: id})
			require.NoError(t, err)
			request := model.AIApplyRequest{RequestID: id, ValidationID: validation.ID, CandidateHash: validation.CandidateHash,
				Expected: captured.Expected}
			switch mode {
			case "draft_changed":
				require.NoError(t, s.SaveDraft(bg, conflict.ID, strings.NewReader(draft+"更晚的新草稿\n")))
			case "remote_changed":
				provider.file = []byte(remote + "更晚的远端变更\n")
			}

			receipt, err := e.ApplyAIPlan(bg, request)
			if mode != "confirmed" {
				require.ErrorIs(t, err, model.ErrVersionChanged)
				require.Zero(t, provider.writes)
				conflicts, err := s.Conflicts(bg)
				require.NoError(t, err)
				require.Len(t, conflicts, 1)
				if mode == "draft_changed" {
					require.Equal(t, draft+"更晚的新草稿\n", blobText(t, s, conflicts[0].Draft))
				} else {
					require.Equal(t, remote+"更晚的远端变更\n", string(provider.file))
				}
				return
			}
			require.NoError(t, err)
			require.Zero(t, provider.writes, "journal acceptance precedes the provider mutation")
			require.NoError(t, e.SyncEntry(bg, entry.ID))
			require.Equal(t, 1, provider.writes)
			require.Equal(t, merged, string(provider.file))
			final, err := e.CompletedAIRepair(bg, receipt.RequestID)
			require.NoError(t, err)
			require.NotEmpty(t, final.FinalSnapshot)
			require.Equal(t, receipt.CandidateHash, final.OutputHash)
			input, err := s.AIOriginalInput(bg, receipt.RequestID)
			require.NoError(t, err)
			require.Equal(t, draft, blobText(t, s, input))
		})
	}
}
