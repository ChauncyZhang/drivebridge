package manager

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/stretchr/testify/require"
)

func TestAIEvaluationModelEvidenceRequiresTheOriginalTaskSnapshot(t *testing.T) {
	ctx := t.Context()
	m, mount, _, _ := fixture(t, nil)
	spec, err := m.spec(ctx, mount)
	require.NoError(t, err)
	spec.Remote.AccountRoot = true
	root, err := m.aiRoot(ctx)
	require.NoError(t, err)
	scope := ai.FailureScope{ConfigID: hashConfig(m.ConfigFile()), MountID: mount, ProfileID: spec.Profile.ID, IdentityHash: spec.Profile.IdentityHash}
	failure := model.AIFailure{SchemaVersion: 1, Domain: "file", Seq: 7, Generation: 2, Evaluation: true,
		Target: model.AITarget{Type: "file_entry", MountID: mount, ProfileID: spec.Profile.ID, EntryID: model.EntryID(uuid.NewString())}}
	task := ai.Task{ID: uuid.NewString(), Revision: 4, CycleID: strings.Repeat("a", 64), OriginalFailure: &failure}
	proof := ai.EvaluationModelEvidence{SchemaVersion: 1, TaskID: task.ID, CycleID: task.CycleID, TaskRevision: task.Revision,
		Reservations: 1, Responses: 1, UsageKnown: true, InputTokens: 12, OutputTokens: 3, AttemptSHA256: strings.Repeat("b", 64)}
	commit := strings.Repeat("c", 40)
	var stale atomic.Bool
	url, instance, pid := serveEvaluationTestEndpoint(t, m, "", func(r *http.Request) (any, bool) {
		var in evaluationOriginalIPCRequest
		if r.URL.Path != "/evaluation-model-evidence" || decodeInput(r, &in) != nil ||
			in != (evaluationOriginalIPCRequest{Scope: scope, Failure: failure, SourceCommit: commit}) {
			return nil, false
		}
		value := proof
		if stale.Load() {
			value.TaskRevision--
		}
		return value, true
	})
	require.NoError(t, atomicJSON(filepath.Join(root, "endpoint.json"), endpoint{SchemaVersion: 1, ConfigFile: m.ConfigFile(),
		InstanceID: instance, PID: pid, Address: url, KeyRef: "control.key"}))
	key := filepath.Join(root, "control.key")
	require.NoError(t, os.WriteFile(key, []byte(strings.Repeat("e", 64)), 0600))
	require.NoError(t, platform.SecurePrivate(key, false))

	journal := aiEvaluationJournal{Header: aiEvaluationHeader{ConfigID: scope.ConfigID, SourceCommit: commit}, Failure: &failure}
	stale.Store(true)
	require.ErrorIs(t, m.readAIEvaluationModelEvidence(ctx, spec, &journal, task), ErrInstanceChanged)
	require.Nil(t, journal.ModelEvidence)
	stale.Store(false)
	require.NoError(t, m.readAIEvaluationModelEvidence(ctx, spec, &journal, task))
	require.Equal(t, &proof, journal.ModelEvidence)
}
