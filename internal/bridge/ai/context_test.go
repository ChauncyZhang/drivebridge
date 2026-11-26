package ai

import (
	"bytes"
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
