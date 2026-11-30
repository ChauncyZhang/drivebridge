package syncer

import (
	"context"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"strings"
	"testing"
)

func TestAIPlainFormatCannotDropText(t *testing.T) {
	s, e, _, entry := setup(t, model.KindFile)
	defer s.Close()
	_, job, err := s.Stage(bg, entry.ID, nil, strings.NewReader("paragraph first\n\nparagraph second\n"))
	if err != nil {
		t.Fatal(err)
	}
	settings := config.DefaultAISettings()
	settings.Mode = "auto"
	settings.PolicyRevision = 1
	settings.AllowedMounts = []model.MountID{entry.MountID}
	e.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }
	capture, err := e.CaptureAI(bg, model.AITarget{MountID: entry.MountID, EntryID: entry.ID, JobID: job.ID})
	if err != nil {
		t.Fatal(err)
	}
	var local model.AISource
	for _, source := range capture.Sources {
		if source.Ref == "local" {
			local = source
		}
	}
	response := model.AIResponse{SchemaVersion: "1", Kind: "convert", Assessment: "repairable", Patches: []model.AIPatch{{Range: model.AISourceRange{SourceRef: "local", End: len(local.Body)}, BeforeSHA256: local.SHA256, Replacement: "paragraph first\n"}}}
	if _, err = e.ValidateAIPlan(bg, model.AIPlanRequest{Expected: capture.Expected, Response: response}); err == nil {
		t.Fatal("plain Markdown format repair erased a paragraph")
	}
}
