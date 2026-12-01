package syncer

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
)

func TestFormatRejectionIdentifiesOnlyProtectedCategory(t *testing.T) {
	s, engine, source, entry := setup(t, model.KindFile)
	settings := config.DefaultAISettings()
	settings.Mode = "auto"
	settings.PolicyRevision = 1
	settings.AllowedMounts = []model.MountID{entry.MountID}
	engine.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }

	_, job, err := s.Stage(bg, entry.ID, nil, strings.NewReader(
		"Keep <mark>cost</mark> 98473.50 and private sentence\n\n"+
			"[link](https://example.invalid/private-destination)\n\n"+
			"![image](private-image.png)\n\n"+
			"~~~bash\nprivate_command --flag=secret\n~~~\n\n"+
			"| lead | value |\n|---|---|\n| first | token |\n"))
	if err != nil {
		t.Fatal(err)
	}
	capture, err := engine.CaptureAI(bg, model.AITarget{MountID: entry.MountID, EntryID: entry.ID, JobID: job.ID})
	if err != nil {
		t.Fatal(err)
	}
	var local model.AISource
	for _, item := range capture.Sources {
		if item.Ref == "local" {
			local = item
		}
	}
	fixed := strings.ReplaceAll(strings.ReplaceAll(string(local.Body), "<mark>", ""), "</mark>", "")
	for _, tc := range []struct{ reason, match, replacement string }{
		{"format_number_changed", "98473.50", "98474.50"},
		{"format_number_changed", "98473.50", "amount"},
		{"format_link_target_changed", `\[link\]\([^\n]+\)`, "[link](https://example.invalid/different)"},
		{"format_resource_reference_changed", `!\[image\]\([^\n]+\)`, "image"},
		{"format_code_changed", "private_command", "different_command"},
		{"format_table_changed", `\| first \| token \|`, "| token | first |"},
		{"format_content_or_structure_not_preserved", "private sentence", "other sentence"},
	} {
		t.Run(fmt.Sprintf("%s/%s", tc.reason, tc.replacement), func(t *testing.T) {
			rejected := regexp.MustCompile(tc.match).ReplaceAllString(fixed, tc.replacement)
			if rejected == fixed {
				t.Fatal("fixture made no change")
			}
			response := model.AIResponse{SchemaVersion: "1", Kind: "convert", Assessment: "repairable", Patches: []model.AIPatch{{
				Range: model.AISourceRange{SourceRef: "local", End: len(local.Body)}, BeforeSHA256: local.SHA256, Replacement: rejected,
			}}}
			validation, err := engine.ValidateAIPlan(bg, model.AIPlanRequest{Expected: capture.Expected, Response: response})
			var result *ai.ValidationError
			if !errors.Is(err, ai.ErrInvalidProposal) || !errors.As(err, &result) ||
				result.Feedback.Code != tc.reason || result.Feedback.Field != "patches[].replacement" ||
				validation.ID != "" || source.writes != 0 || strings.Contains(err.Error(), "private") {
				t.Fatalf("expected sanitized %s and no writes, got %v (%+v) or %d writes", tc.reason, err, validation, source.writes)
			}
		})
	}
}
