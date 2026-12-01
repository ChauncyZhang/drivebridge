package ai

import "github.com/rclone/rclone/internal/bridge/model"

// DiagnosticEvidence is derived by the application from a version-bound worker
// capture. It describes observations and capabilities, never execution approval.
// In particular, invisibility is not proof that an object was deleted.
type DiagnosticEvidence struct {
	SchemaVersion   int                `json:"schema_version"`
	BindingHash     string             `json:"binding_hash"`
	IdentityBound   bool               `json:"identity_bound"`
	Generation      uint64             `json:"generation"`
	InputHash       string             `json:"input_hash"`
	RemoteRevision  string             `json:"remote_revision"`
	Operation       string             `json:"operation"`
	Phase           string             `json:"phase"`
	Cause           string             `json:"cause"`
	APICode         string             `json:"api_code,omitempty"`
	Dispatch        string             `json:"dispatch"`
	Permission      string             `json:"permission"`
	Visibility      string             `json:"visibility"`
	Existence       string             `json:"existence"`
	Capabilities    []ActionDescriptor `json:"capabilities"`
	ActionArguments model.AIActionArgs `json:"action_arguments"`
	Missing         []string           `json:"missing"`
}

// Intersect the worker advertisement with this client's implemented protocol.
// Descriptions come from the application, not a worker's arbitrary text. Future
// versions cannot silently expand authority in an older planner.
func AdmissibleRecoveryDescriptors(c model.AICapture, advertised []ActionDescriptor) []ActionDescriptor {
	out := []ActionDescriptor{}
	if c.Expected.Target.Type == "profile_history" {
		return out
	}
	if c.RecoveryDomain == "namespace" || c.Expected.Target.NamespaceID != "" {
		target := c.Expected.Target
		if !c.NamespaceObservation || c.RecoveryDomain != "namespace" || target.NamespaceID == "" || target.EntryID == "" || target.Type != "" && target.Type != "namespace_op" || target.JobID != "" || target.ConflictID != "" || target.RepositoryID != "" || c.Kind != model.KindFolder || c.Failure.Outcome != "dispatched_unconfirmed" {
			return out
		}
		for _, known := range RecoveryDescriptors(false) {
			if known.ID != "observe_pending_operation" {
				continue
			}
			for _, a := range advertised {
				if a.ID == known.ID && a.Version == known.Version && a.ReadOnly == known.ReadOnly {
					return []ActionDescriptor{known}
				}
			}
		}
		return out
	}
	if c.Kind != model.KindFolder && c.Kind != model.KindDocx && c.Kind != model.KindFile {
		return out
	}
	knownDispatch := c.Failure.Outcome == "not_dispatched" || c.Failure.Outcome == "rejected_verified" || c.Failure.Outcome == "completed_verified"
	for _, implemented := range RecoveryDescriptors(true) {
		if c.Kind == model.KindFolder {
			if implemented.ID != "refresh_directory" {
				continue
			}
		} else if implemented.ID == "refresh_directory" || !knownDispatch && implemented.ID != "observe_pending_operation" {
			continue
		}
		for _, a := range advertised {
			if a.ID == implemented.ID && a.Version == implemented.Version && a.ReadOnly == implemented.ReadOnly {
				out = append(out, implemented)
				break
			}
		}
	}
	return out
}

func diagnosticEvidence(c model.AICapture, actions []ActionDescriptor, kind string) DiagnosticEvidence {
	e := DiagnosticEvidence{
		SchemaVersion: 1, IdentityBound: c.Expected.IdentityDigest != "" && c.Expected.InputHash != "",
		Generation: c.Expected.Generation, InputHash: c.Expected.InputHash, RemoteRevision: c.Expected.RemoteRevision,
		Operation: c.Failure.Operation, Phase: c.Failure.Phase, Cause: c.Failure.Cause, APICode: c.Failure.APICode, Dispatch: c.Failure.Outcome,
		Permission: "unknown", Visibility: "unknown", Existence: "unknown",
		Capabilities: AdmissibleRecoveryDescriptors(c, actions), Missing: []string{},
		// The executor owns remote identity and operation routing. Models copy
		// only this internal entry ID; they never supply a cloud token or route.
		ActionArguments: model.AIActionArgs{EntryID: c.Expected.Target.EntryID},
	}
	if !e.IdentityBound {
		e.Missing = append(e.Missing, "version_bound_identity")
	}
	switch c.Failure.Cause {
	case "permission_denied":
		e.Permission = "denied_for_failed_operation"
	case "not_found":
		e.Visibility = "not_visible"
	case "", "api_error_unknown":
		e.Missing = append(e.Missing, "authoritative_error_meaning")
	}
	if c.RemoteFresh {
		e.Visibility, e.Existence = "visible", "observed"
	}
	if c.Failure.Outcome == "" || c.Failure.Outcome == "unknown" || c.Failure.Outcome == "dispatched_unconfirmed" {
		e.Missing = append(e.Missing, "original_operation_outcome")
	}
	if len(e.Capabilities) == 0 && (kind == "diagnose" || kind == "recover") {
		e.Missing = append(e.Missing, "implemented_recovery_capability")
	}
	// Exclude countdown timestamps: binding changes when authoritative facts,
	// identity, versions or capability contracts change, not every second.
	e.BindingHash = hashJSON(struct {
		Expected model.AIExpected
		Kind     model.Kind
		Domain   string
		Evidence DiagnosticEvidence
	}{c.Expected, c.Kind, c.RecoveryDomain, e})
	return e
}
