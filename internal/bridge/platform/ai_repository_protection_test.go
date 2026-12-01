package platform

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestAIRepositoryProtectionKeepsConfigSeparateAndNestedOwnershipDrains(t *testing.T) {
	ctx := context.Background()
	domain := protectionTestDomain(t)
	configID := strings.Repeat("c", 64)
	account, releaseAccount, err := AdmitHistoryProtection(ctx, domain, configID, false)
	require.NoError(t, err)
	defer releaseAccount()
	parent, releaseParent, err := AdmitAIRepositoryProtection(account, domain, configID, false)
	require.NoError(t, err, "config guard is not a fabricated account identity")
	child, releaseChild, err := AdmitAIRepositoryProtection(parent, domain, configID, true)
	require.NoError(t, err)
	releaseParent()
	limited, cancel := context.WithTimeout(ctx, 75*time.Millisecond)
	defer cancel()
	_, other, err := AdmitAIRepositoryProtection(limited, domain, configID, true)
	if other != nil {
		other()
	}
	require.ErrorIs(t, err, context.DeadlineExceeded, "child retains original config guard until drained")
	_, expired, err := AdmitAIRepositoryProtection(child, domain, configID, true)
	if expired != nil {
		expired()
	}
	require.ErrorIs(t, err, ErrHistoryProtectionExpired)
	releaseChild()
	next, releaseNext, err := AdmitAIRepositoryProtection(ctx, domain, configID, true)
	require.NoError(t, err)
	defer releaseNext()
	_, upgrade, err := AdmitAIRepositoryProtection(next, domain, configID, false)
	if upgrade != nil {
		upgrade()
	}
	require.ErrorIs(t, err, ErrHistoryProtectionUpgrade)
}

func TestAIRepositoryProtectionCannotAcquireNewAccountInsideConfigGuard(t *testing.T) {
	ctx := context.Background()
	domain := protectionTestDomain(t)
	a, releaseA, err := AdmitHistoryProtection(ctx, domain, "verified-a", false)
	require.NoError(t, err)
	defer releaseA()
	guarded, releaseConfig, err := AdmitAIRepositoryProtection(a, domain, strings.Repeat("c", 64), true)
	require.NoError(t, err)
	defer releaseConfig()
	_, reused, err := AdmitHistoryProtection(guarded, domain, "verified-a", true)
	require.NoError(t, err)
	reused()
	_, inverted, err := AdmitHistoryProtection(guarded, domain, "verified-z", true)
	if inverted != nil {
		inverted()
	}
	require.ErrorIs(t, err, ErrHistoryProtectionOrder)
	detached := WithoutHistoryProtection(guarded)
	_, fresh, err := AdmitHistoryProtection(detached, domain, "verified-z", true)
	require.NoError(t, err)
	fresh()
}
