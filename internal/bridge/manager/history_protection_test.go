package manager

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/history"
	"github.com/rclone/rclone/internal/bridge/platform"
)

// Two distinct config/state/profile IDs for the same verified account must use
// the same OS-user barrier. A config-local domain or cached fallback breaks this.
func TestManagerHistoryUsesAccountDomainAcrossConfigurations(t *testing.T) {
	a, idA, _, cancelA := fixture(t, nil)
	defer cancelA()
	b, idB, _, cancelB := fixture(t, nil)
	defer cancelB()
	b.domain = a.domain
	ctx := context.Background()
	specA, err := a.spec(ctx, idA)
	if err != nil {
		t.Fatal(err)
	}
	specB, err := b.spec(ctx, idB)
	if err != nil {
		t.Fatal(err)
	}
	if specA.Profile.ID == specB.Profile.ID || specA.Paths.Root == specB.Paths.Root || specA.Profile.IdentityHash != specB.Profile.IdentityHash {
		t.Fatal("fixture does not represent separate configs for one account")
	}
	repoA, err := a.historyRepository(ctx, specA.Profile.ID)
	if err != nil {
		t.Fatal(err)
	}
	repoB, err := b.historyRepository(ctx, specB.Profile.ID)
	if err != nil {
		t.Fatal(err)
	}
	release, err := platform.AcquireHistoryProtectionAt(ctx, a.domain, specA.Profile.IdentityHash, false)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	for i, repo := range []*history.Repository{repoA, repoB} {
		blocked, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
		_, err := repo.List(blocked, history.Query{})
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("config%d bypassed account barrier: %v", i, err)
		}
	}
	release()
	owned, finish, err := platform.AdmitHistoryProtection(ctx, a.domain, specA.Profile.IdentityHash, false)
	if err != nil {
		t.Fatal(err)
	}
	defer finish()
	for _, repo := range []*history.Repository{repoA, repoB} {
		nested, cancel := context.WithTimeout(owned, time.Second)
		_, err := repo.List(nested, history.Query{})
		cancel()
		if err != nil {
			t.Fatal("repository re-entered existing owner", err)
		}
	}
}
