package ai

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/rclone/rclone/internal/bridge/model"
)

func TestAICoverageAndOpaqueReferences(t *testing.T) {
	original := []byte("第一段\n\nimage token-private-resource\n\n结束")
	capture, mapping, err := BuildContext(model.AIExpected{}, map[string][]byte{"base": original, "local": original, "remote": original}, []string{"token-private-resource"}, 64<<10)
	if err != nil {
		t.Fatal(err)
	}
	var local model.AISource
	for _, s := range capture.Sources {
		if bytes.Contains(s.Body, []byte("token-private-resource")) {
			t.Fatal("resource token leaked")
		}
		if s.Ref == "local" {
			local = s
		}
	}
	restored, err := mapping.Restore("local", local.Body)
	if err != nil || !bytes.Equal(restored, original) {
		t.Fatalf("UTF-8 source restoration failed: %q %v", restored, err)
	}
	if _, err = mapping.Restore("local", []byte("silently removed protected image")); err == nil {
		t.Fatal("lost opaque reference accepted")
	}
	_, _, err = BuildContext(model.AIExpected{}, map[string][]byte{"local": bytes.Repeat([]byte("x"), 70000)}, nil, 64<<10)
	if err == nil {
		t.Fatal("unbounded incomplete source accepted")
	}
}

func TestAIContextCoversDistantChangesAndDraftWithSeparateWindows(t *testing.T) {
	var lines []string
	for i := 0; i < 2500; i++ {
		lines = append(lines, fmt.Sprintf("paragraph %04d remains unchanged with context 中文\n\n", i))
	}
	base := strings.Join(lines, "")
	local := strings.Replace(base, lines[10], "local edit\n\n", 1)
	remote := strings.Replace(base, lines[2400], "remote edit\n\n", 1)
	draft := strings.Replace(local, lines[1200], "draft edit\n\n", 1)
	capture, mapping, err := BuildContext(model.AIExpected{DraftEdited: true}, map[string][]byte{"base": []byte(base), "local": []byte(local), "remote": []byte(remote), "draft": []byte(draft)}, nil, 64<<10)
	if err != nil {
		t.Fatal("distant small changes unnecessarily stopped", err)
	}
	for _, s := range capture.Sources {
		restored, er := mapping.Restore(s.Ref, s.Body)
		if er != nil || !bytes.Equal(restored, mapping[s.Ref].Original) {
			t.Fatal("window gaps failed exact restoration", s.Ref, er)
		}
		if s.Ref == "draft" && !bytes.Contains(s.Body, []byte("draft edit")) {
			t.Fatal("draft change omitted")
		}
	}
}
