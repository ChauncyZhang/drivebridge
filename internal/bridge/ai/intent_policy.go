package ai

import (
	"time"

	"github.com/rclone/rclone/internal/bridge/config"
)

// A saved request can have reached its worker even if the runner still holds
// an executing phase. Policy changes must observe that request before any
// recapture can discard it. This path performs no IPC or new admission.
func normalizePolicyIntent(t Task, s config.AISettings, allowed bool) (Task, bool) {
	if terminal(t.State) || passiveReceipt(t) || t.State == "learning" || t.State == "awaiting_review" {
		return t, false
	}
	phase := ""
	revision := s.PolicyRevision
	if t.Apply != nil {
		phase, revision = "verifying", t.Apply.Expected.PolicyRevision
	} else if t.Recovery != nil {
		phase, revision = "verifying_recovery", t.Recovery.Expected.PolicyRevision
	}
	if phase == "" || s.Mode == "auto" && allowed && !t.CancellationRequested && revision == s.PolicyRevision && (t.Capture == nil || t.Capture.Expected.PolicyRevision == s.PolicyRevision) {
		return t, false
	}
	if t.Wait != nil {
		w := *t.Wait
		w.ResumedAt = time.Now().UTC()
		t.WaitHistory = append(t.WaitHistory, w)
		t.Wait = nil
	}
	t.State, t.ResumeState = phase, ""
	if phase == "verifying_recovery" && t.VerifyUntil.IsZero() {
		t.VerifyUntil = time.Now().Add(5 * time.Minute)
	}
	t.LastError = "pending_intent_recheck"
	return t, true
}
