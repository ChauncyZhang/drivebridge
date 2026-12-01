package store

import (
	"context"
	"encoding/json"

	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

// RecordAIEvaluationDocumentDispatch records a proven provider call separately
// from the later block readback. It cannot advance the operation.
func (s *Store) RecordAIEvaluationDocumentDispatch(ctx context.Context, id model.JobID, operationID string, acknowledged bool) error {
	return s.update(ctx, func(tx *bolt.Tx) error {
		r, err := jobTx(tx, id)
		if err != nil {
			return err
		}
		if r.ResolutionOrigin != "ai" {
			return nil
		}
		entry, err := liveJobEntry(tx, r)
		if err != nil {
			return err
		}
		last := len(r.Operations) - 1
		if !model.IsAIEvaluationDocument(entry) || entry.Generation != r.Job.Generation ||
			r.Job.State != model.StatusUploading && r.Job.State != model.StatusAwaitingVerification ||
			r.Job.Plan == "" || last < 0 || len(r.Job.OperationIDs) != len(r.Operations) ||
			operationID == "" || r.Operations[last].ID != operationID || r.Job.OperationIDs[last] != operationID ||
			r.Results[last] != nil {
			return model.ErrVersionChanged
		}
		if previous, exists := r.EvaluationDocumentCalls[operationID]; exists {
			if previous != acknowledged {
				return model.ErrVersionChanged
			}
			return nil
		}
		if r.EvaluationDocumentCalls == nil {
			r.EvaluationDocumentCalls = make(map[string]bool)
		}
		r.EvaluationDocumentCalls[operationID] = acknowledged
		return saveJob(tx, r)
	})
}

type evaluationDocRevision struct {
	ID       model.SnapshotID
	Revision string
	XML      model.BlobID
	Markdown model.BlobID
}

func sameEvaluationDocRevision(a, b evaluationDocRevision) bool {
	return a.Revision == b.Revision && a.XML == b.XML && a.Markdown == b.Markdown
}

func evaluationDocRevisionTx(tx *bolt.Tx, id model.SnapshotID, token string) (evaluationDocRevision, bool) {
	var record snapshotRecord
	if id == "" || get(tx, "snapshots", string(id), &record) != nil {
		return evaluationDocRevision{}, false
	}
	s := record.Snapshot
	return evaluationDocRevision{ID: id, Revision: s.Revision, XML: s.XML, Markdown: s.Markdown},
		s.ID == id && s.Token == token && s.Revision != "" && s.XML != "" && s.Markdown != "" && s.FileData == ""
}

type evaluationDocStep struct {
	OperationSHA256 string
	Before          evaluationDocRevision
	After           evaluationDocRevision
	Acknowledged    bool
}

func evaluationDocumentRepairEvidenceTx(tx *bolt.Tx, entry model.Entry, r jobRecord, completed model.AICompletedRepair) (*model.AIEvaluationRepairEvidence, error) {
	count := len(r.Operations)
	if r.ResolutionOrigin != "ai" || r.CreateListRepair != nil || len(r.Job.OperationIDs) != count ||
		len(r.EvaluationDocumentCalls) != count || len(r.Results) != count || (r.Job.Plan == "") != (count == 0) {
		return nil, nil
	}
	final, ok := evaluationDocRevisionTx(tx, completed.FinalSnapshot, entry.Token)
	if !ok || string(final.Markdown) != completed.OutputHash {
		return nil, nil
	}
	steps := make([]evaluationDocStep, 0, count)
	acknowledged := 0
	for i, op := range r.Operations {
		var payload struct {
			BeforeSnapshot model.SnapshotID `json:"before_snapshot"`
		}
		var result struct {
			AfterSnapshot model.SnapshotID `json:"after_snapshot"`
			NotDispatched bool             `json:"not_dispatched"`
		}
		ack, called := r.EvaluationDocumentCalls[op.ID]
		if op.ID == "" || op.ID != r.Job.OperationIDs[i] || !called ||
			json.Unmarshal(op.Payload, &payload) != nil ||
			json.Unmarshal(r.Results[i], &result) != nil || result.NotDispatched {
			return nil, nil
		}
		before, beforeOK := evaluationDocRevisionTx(tx, payload.BeforeSnapshot, entry.Token)
		after, afterOK := evaluationDocRevisionTx(tx, result.AfterSnapshot, entry.Token)
		if !beforeOK || !afterOK || before.Revision == after.Revision ||
			i > 0 && !sameEvaluationDocRevision(steps[i-1].After, before) {
			return nil, nil
		}
		steps = append(steps, evaluationDocStep{OperationSHA256: hashAIFailure(op), Before: before, After: after, Acknowledged: ack})
		if ack {
			acknowledged++
		}
	}
	if count > 0 && !sameEvaluationDocRevision(final, steps[count-1].After) {
		return nil, nil
	}
	document := &model.AIEvaluationDocumentOperations{
		JournalSHA256: hashAIFailure([]any{completed.Receipt.RequestID, steps, final}), Acknowledged: acknowledged,
	}
	proof, err := evaluationRepairEvidenceTx(tx, r, final.Markdown, count, count > 0 && acknowledged == count, r.CompletedAt, document)
	if err != nil {
		return nil, err
	}
	if proof.Plan == nil || proof.Plan.RemoteDocumentRevision == "" ||
		count > 0 && (proof.Plan.RemoteDocumentRevision != steps[0].Before.Revision ||
			proof.Plan.RemoteSHA256 != string(steps[0].Before.Markdown)) {
		return nil, nil
	}
	if !proof.Matches(completed.Receipt) || !proof.Plan.MatchesInput(completed.InputHash) {
		return nil, ErrIntegrity
	}
	return proof, nil
}
