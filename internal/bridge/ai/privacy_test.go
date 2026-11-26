package ai

import (
	"github.com/rclone/rclone/internal/bridge/model"
	"strings"
	"testing"
)

func TestAIContextMasksAllSourceDestinationsAndRestoresRemoteReferences(t *testing.T) {
	local := []byte("[signed](https://files.example/report?signature=private-value)\n[file](file:///Users/private/report.md)\n")
	remote := []byte("[old](https://old.example/asset?credential=old-private)\n")
	capture, mapping, err := BuildContext(model.AIExpected{}, map[string][]byte{"local": local, "remote": remote, "base": remote, "draft": []byte("[draft](file:///private/draft.md)\n")}, nil, 64000)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range capture.Sources {
		for _, bad := range []string{"private-value", "old-private", "/Users/private", "/private/draft"} {
			if strings.Contains(string(s.Body), bad) {
				t.Fatal("sensitive destination leaked", s.Ref, string(s.Body))
			}
		}
	}
	var left, right []byte
	for _, s := range capture.Sources {
		if s.Ref == "local" {
			left = s.Body
		}
		if s.Ref == "remote" {
			right = s.Body
		}
	}
	combined := append(append([]byte(nil), left...), right...)
	restored, err := mapping.Restore("local", combined)
	if err != nil || !strings.Contains(string(restored), string(remote)) {
		t.Fatal("known remote resource could not be restored", string(restored), err)
	}
}
