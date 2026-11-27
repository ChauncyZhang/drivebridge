package history_test

// Compiled only in the exact old source checkout by the compatibility gate.
// Production history/store sources in that checkout are never changed.
import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/rclone/rclone/internal/bridge/history"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
)

func TestDriveBridgeOldHistoryProcess(t *testing.T) {
	name := os.Getenv("DRIVEBRIDGE_OLD_HISTORY_CASE")
	if name == "" {
		t.Skip("controlled old-source compatibility process")
	}
	var in struct {
		Options   history.Options
		Scope     store.Scope
		StoreRoot string
		Bodies    []string
		LeaseID   string
		ProbeID   string
		Result    string
	}
	raw, err := os.ReadFile(name)
	if err != nil || json.Unmarshal(raw, &in) != nil {
		t.Fatal("invalid controlled input", err)
	}
	ctx := context.Background()
	r, err := history.Open(ctx, in.Options)
	if os.Getenv("DRIVEBRIDGE_OLD_HISTORY_MODE") == "probe" {
		if !errors.Is(err, history.ErrIntegrity) {
			t.Fatal("old Open accepted or misread reader floor", err)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv("DRIVEBRIDGE_OLD_HISTORY_MODE") == "seed" {
		s, err := store.Open(in.StoreRoot)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if err = s.BindScope(ctx, in.Scope); err != nil {
			t.Fatal(err)
		}
		en, err := s.EnsureEntry(ctx, "controlled-legacy.md", model.KindFile)
		if err != nil {
			t.Fatal(err)
		}
		for _, body := range in.Bodies {
			if _, _, err = s.Stage(ctx, en.ID, nil, strings.NewReader(body)); err != nil {
				t.Fatal(err)
			}
		}
		if _, err = r.Ingest(ctx, s); err != nil {
			t.Fatal(err)
		}
		page, err := r.List(ctx, history.Query{Kind: "local_saved"})
		if err != nil {
			t.Fatal(err)
		}
		source, ack, err := s.HistoryCursor(ctx)
		if err != nil {
			t.Fatal(err)
		}
		result, _ := json.Marshal(map[string]any{"Versions": page.Versions, "Source": source, "Acknowledged": ack})
		if err = os.WriteFile(in.Result, result, 0600); err != nil {
			t.Fatal(err)
		}
		return
	}
	release, err := r.LeaseVersion(ctx, in.LeaseID)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	fmt.Println("DRIVEBRIDGE_OLD_READY")
	var signal [1]byte
	if _, err = os.Stdin.Read(signal[:]); err != nil {
		t.Fatal(err)
	}
	_, readErr := r.Version(ctx, in.ProbeID)
	failedLease, leaseErr := r.LeaseVersion(ctx, in.ProbeID)
	if failedLease != nil {
		failedLease()
	}
	pinErr := r.Pin(ctx, in.ProbeID, true)
	result, _ := json.Marshal(map[string]bool{"version_rejected": errors.Is(readErr, history.ErrIntegrity), "lease_rejected": errors.Is(leaseErr, history.ErrIntegrity), "pin_rejected": errors.Is(pinErr, history.ErrIntegrity)})
	if err = os.WriteFile(in.Result, result, 0600); err != nil {
		t.Fatal(err)
	}
	fmt.Println("DRIVEBRIDGE_OLD_CHECKED")
	if _, err = os.Stdin.Read(signal[:]); err != nil {
		t.Fatal(err)
	}
}
