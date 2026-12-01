package manager

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/model"
)

func TestAIReadRecheckIPCRejectsForeignIdentityAndKeepsOriginalRequest(t *testing.T) {
	m, mount, _, stop := fixture(t, nil)
	defer stop()
	spec, err := m.spec(context.Background(), mount)
	if err != nil {
		t.Fatal(err)
	}
	req := model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: model.AIExpected{Target: model.AITarget{Type: "file_entry", MountID: mount, ProfileID: spec.Profile.ID, EntryID: model.EntryID(uuid.NewString()), JobID: model.JobID(uuid.NewString())}, InputHash: strings.Repeat("a", 64)}, Action: model.AIRecoveryAction{DescriptorID: "refresh_document", DescriptorVersion: 1}}
	req.Action.Arguments.EntryID = req.Expected.Target.EntryID
	req.ActionHash = req.Digest()
	deadline := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	var calls atomic.Int32
	original := m.factory
	m.factory = func(ctx context.Context, spec mountSpec) (*workerServices, error) {
		services, err := original(ctx, spec)
		if err == nil {
			services.readRecoveryRecheckAI = func(_ context.Context, in model.AIRecoveryRequest) (model.AIReadRecoveryObservation, error) {
				calls.Add(1)
				if in != req {
					return model.AIReadRecoveryObservation{}, ErrConfig
				}
				return model.AIReadRecoveryObservation{ActionID: in.ActionID, ActionHash: in.ActionHash, Expected: in.Expected, RetryAt: deadline}, nil
			}
		}
		return services, err
	}
	if _, err = m.Start(context.Background(), mount, true); err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []string{"valid", "wrong_mount", "wrong_profile", "bad_action_id", "method"} {
		t.Run(scenario, func(t *testing.T) {
			before := calls.Load()
			in := req
			switch scenario {
			case "wrong_mount":
				in.Expected.Target.MountID = model.MountID(uuid.NewString())
			case "wrong_profile":
				in.Expected.Target.ProfileID = model.ProfileID(uuid.NewString())
			case "bad_action_id":
				in.ActionID = "invalid-action"
			}
			var body any = in
			if scenario == "method" {
				body = nil
			}
			var out model.AIReadRecoveryObservation
			err := m.call(context.Background(), mount, "/ai/read-recovery-recheck", body, &out)
			observations := calls.Load() - before
			if scenario == "valid" {
				if err != nil || observations != 1 || out.ActionID != req.ActionID || out.ActionHash != req.ActionHash || out.Expected != req.Expected || !out.RetryAt.Equal(deadline) || out.Progress != nil {
					t.Fatal("authenticated original read recheck unavailable or rebound", err, observations)
				}
			} else if err == nil || observations != 0 {
				t.Fatal("foreign or malformed recheck reached worker", scenario, err, observations)
			}
		})
	}
}
