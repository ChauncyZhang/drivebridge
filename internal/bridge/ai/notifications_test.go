package ai

import (
	"context"
	"testing"
)

func TestAINotificationAggregatesCycle(t *testing.T) {
	r, err := OpenRepository(pipelineDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	first, err := r.ClaimNotification(context.Background(), "cycle", "permission_denied")
	if err != nil || !first {
		t.Fatal(first, err)
	}
	second, err := r.ClaimNotification(context.Background(), "cycle", "permission_denied")
	if err != nil || second {
		t.Fatal(second, err)
	}
}
