package manager

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
)

// This uses the real authenticated worker port and its real store. The worker
// UI status can show only queued rows without hiding any failure from this API.
func TestAIFailurePageAuthenticatedScopeAndIndependentFacts(t *testing.T) {
	m, mount, _, stop := fixture(t, nil)
	defer stop()
	ctx := context.Background()
	stores := make(chan *store.Store, 1)
	original := m.factory
	m.factory = func(ctx context.Context, spec mountSpec) (*workerServices, error) {
		s, err := original(ctx, spec)
		if err == nil {
			s.directoryStatus = func(context.Context) (model.DirectoryIndexStatus, error) {
				return model.DirectoryIndexStatus{Failed: 3, Recent: []model.DirectoryRefreshStatus{{State: "queued"}}}, nil
			}
			stores <- s.store
		}
		return s, err
	}
	if _, err := m.Start(ctx, mount, true); err != nil {
		t.Fatal(err)
	}
	s := <-stores
	want := map[model.EntryID]string{}
	for i := 0; i < 11; i++ {
		e, err := s.ObserveEntry(ctx, store.Observation{Remote: fmt.Sprintf("directory-%d", i), Kind: model.KindFolder, Token: fmt.Sprintf("provider-token-%d", i)})
		if err != nil {
			t.Fatal(err)
		}
		if i < 3 {
			code := fmt.Sprintf("controlled-%d", i)
			f := model.OnlineFailure{SchemaVersion: 1, ID: code, Cause: "api_error_unknown", APICode: code, At: time.Now()}
			if err := s.RecordDirectoryOnline(ctx, e, &f); err != nil {
				t.Fatal(err)
			}
			want[e.ID] = code
		}
	}
	req := model.AIFailurePageRequest{MountID: mount, Limit: 2}
	for scans := 0; scans < 10; scans++ {
		page, err := m.AIFailuresPage(ctx, mount, req)
		if err != nil {
			t.Fatal(err)
		}
		if page.Indexing {
			continue
		}
		for _, f := range page.Items {
			if code, ok := want[f.Target.EntryID]; !ok || code != f.Failure.APICode || f.Target.MountID != mount {
				t.Fatalf("wrong individual evidence: %+v", f)
			}
			delete(want, f.Target.EntryID)
		}
		if page.Done {
			break
		}
		req.After, req.Through = page.Next, page.Through
	}
	if len(want) != 0 {
		t.Fatalf("authenticated discovery lost %d failures", len(want))
	}
	bad := model.AIFailurePageRequest{MountID: "different-mount"}
	if _, err := m.AIFailuresPage(ctx, mount, bad); err == nil {
		t.Fatal("manager accepted another scope")
	}
	var result model.AIFailurePage
	if err := m.call(ctx, mount, "/ai/failures", bad, &result); err == nil {
		t.Fatal("worker accepted another scope")
	}
	c, err := m.LoadConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	originalProfile, originalRemote := c.Profiles[0], c.Remotes[0]
	for _, scenario := range []string{"different_profile", "different_identity"} {
		c.Profiles[0], c.Remotes[0] = originalProfile, originalRemote
		if scenario == "different_profile" {
			c.Profiles[0].ID = model.ProfileID(uuid.NewString())
			c.Remotes[0].ProfileID = c.Profiles[0].ID
		} else {
			c.Profiles[0].IdentityHash = strings.Repeat("b", 64)
		}
		if err := config.Save(m.options.ConfigFile, c); err != nil {
			t.Fatal(err)
		}
		if _, err := m.AIFailuresPage(ctx, mount, model.AIFailurePageRequest{MountID: mount}); !errors.Is(err, ErrInstanceChanged) {
			t.Fatalf("%s: old worker facts accepted after account change: %v", scenario, err)
		}
	}
	c.Profiles[0], c.Remotes[0] = originalProfile, originalRemote
	if err := config.Save(m.options.ConfigFile, c); err != nil {
		t.Fatal(err)
	}
}
