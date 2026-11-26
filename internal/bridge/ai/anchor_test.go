package ai

import (
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"testing"
)

func TestLiteralPatchAnchorsResolveUTF8AndRejectAmbiguity(t *testing.T) {
	before := "前缀中文😀\n\n<mark>原文</mark>\n"
	anchor := "<mark>原文</mark>"
	capture := model.AICapture{Sources: []model.AISource{{Ref: "local", Side: "local", Body: []byte(before), SHA256: hashBytes([]byte(before)), Complete: true}}}
	response := model.AIResponse{SchemaVersion: "1", Kind: "convert", Assessment: "repairable", Patches: []model.AIPatch{{Range: model.AISourceRange{SourceRef: "local"}, BeforeSHA256: capture.Sources[0].SHA256, BeforeText: &anchor, Replacement: "原文"}}}
	candidate, err := ValidateProposal(capture, response, config.DefaultAISettings())
	if err != nil || string(candidate.Body) != "前缀中文😀\n\n原文\n" {
		t.Fatal(candidate, err)
	}
	capture.Sources[0].Body = append(capture.Sources[0].Body, []byte(anchor)...)
	capture.Sources[0].SHA256 = hashBytes(capture.Sources[0].Body)
	response.Patches[0].BeforeSHA256 = capture.Sources[0].SHA256
	if _, err = ValidateProposal(capture, response, config.DefaultAISettings()); err == nil {
		t.Fatal("ambiguous literal applied")
	}
}
