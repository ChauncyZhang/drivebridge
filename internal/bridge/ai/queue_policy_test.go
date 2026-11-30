package ai

import (
	"context"
	"errors"
	"github.com/rclone/rclone/internal/bridge/model"
	"testing"
)

func TestAIConfiguredQueueCapacity(t *testing.T) {
	r, err := OpenRepository(pipelineDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	ctx := context.Background()
	if _, err = r.EnqueueWithLimit(ctx, model.AITarget{EntryID: "one"}, "x", "a", 1); err != nil {
		t.Fatal(err)
	}
	if _, err = r.EnqueueWithLimit(ctx, model.AITarget{EntryID: "two"}, "x", "b", 1); !errors.Is(err, ErrQueueFull) {
		t.Fatal("configured capacity ignored", err)
	}
}
