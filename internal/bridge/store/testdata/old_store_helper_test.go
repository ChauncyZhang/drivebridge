package store_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
)

func TestDriveBridgeOldStoreProcess(t *testing.T) {
	path := os.Getenv("DRIVEBRIDGE_TEST_OLD_STORE_CASE")
	if path == "" {
		t.Skip("controlled old-source helper")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var input struct {
		Root   string
		Floor  int
		Scope  store.Scope
		Result string
	}
	if err = json.Unmarshal(raw, &input); err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(input.Root)
	if os.Getenv("DRIVEBRIDGE_TEST_OLD_STORE_MODE") == "probe" {
		if err == nil {
			s.Close()
			t.Fatal("old writer accepted reader floor6")
		}
		if !strings.Contains(err.Error(), "unsupported store schema") || !strings.Contains(err.Error(), "6") {
			t.Fatal("old rejection was not the reader floor", err)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	if err = s.BindScope(ctx, input.Scope); err != nil {
		t.Fatal(err)
	}
	if os.Getenv("DRIVEBRIDGE_TEST_OLD_STORE_MODE") == "hold" {
		fmt.Println("OLD_STORE_READY")
		var b [1]byte
		if _, err = io.ReadFull(os.Stdin, b[:]); err != nil {
			t.Fatal(err)
		}
		return
	}
	e, err := s.EnsureEntry(ctx, "legacy.bin", model.KindFile)
	if err != nil {
		t.Fatal(err)
	}
	e, j, err := s.Stage(ctx, e.ID, nil, strings.NewReader("legacy store original"))
	if err != nil {
		t.Fatal(err)
	}
	key := ""
	var bundle model.AIBundleRef
	switch input.Floor {
	case 3:
		key = uuid.NewString()
		if err = s.RetainManagedBase(ctx, key, e.Local); err != nil {
			t.Fatal(err)
		}
	case 4:
		key = uuid.NewString()
		if err = s.RetainManagedEntry(ctx, key, e.ID, e.Visible); err != nil {
			t.Fatal(err)
		}
	case 5:
		blob, er := s.PutBlob(ctx, strings.NewReader("legacy pinned codec artifact"))
		if er != nil {
			t.Fatal(er)
		}
		bundle = model.AIBundleRef{ID: string(blob), CodecVersion: 1, ProjectionVersion: 2}
		if err = s.PinAIBundle(ctx, "task:legacy", bundle); err != nil {
			t.Fatal(err)
		}
	}
	raw, err = json.Marshal(struct {
		Entry      model.Entry
		Job        model.Job
		ManagedKey string
		Bundle     model.AIBundleRef
	}{e, j, key, bundle})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(input.Result, raw, 0600); err != nil {
		t.Fatal(err)
	}
}
