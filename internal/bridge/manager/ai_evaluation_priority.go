package manager

import (
	"context"
	"path"
	"path/filepath"
	"strings"

	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
)

func (w *worker) annotateEvaluationFailures(ctx context.Context, db *store.Store, facts []model.AIFailure) {
	root := filepath.Join(filepath.Dir(filepath.Dir(w.spec.Paths.Root)), "ai", hashConfig(w.manager.ConfigFile()))
	account := evaluationAccountSHA256(w.spec)
	for i := range facts {
		if ctx.Err() != nil {
			return
		}
		fact := &facts[i]
		if fact.Domain != "file" || fact.Target.Type != "file_entry" {
			continue
		}
		entry, err := db.Entry(ctx, fact.Target.EntryID)
		if err != nil || path.Base(entry.Remote) != model.AIEvaluationFileName {
			continue
		}
		execution, ok := strings.CutPrefix(path.Base(path.Dir(entry.Remote)), "drivebridge-ai-eval-")
		dir, err := model.AIEvaluationMountedDirectory(execution)
		if !ok || err != nil || entry.Remote != dir+"/"+model.AIEvaluationFileName {
			continue
		}
		marker, err := readEvaluationSubmissionMarker(evaluationSubmissionMarkerPath(root, account, execution))
		if err != nil || marker == nil || marker.Deferred || marker.Source == nil {
			continue
		}
		source := *marker.Source
		if source.ExecutionID != execution || source.Generation != fact.Generation ||
			source.Target.EntryID != fact.Target.EntryID || source.Target.MountID != fact.Target.MountID ||
			source.Target.ProfileID != fact.Target.ProfileID {
			continue
		}
		source.Target = fact.Target
		source.RequireConflict = fact.Target.ConflictID != ""
		verified, err := db.EvaluationFailure(ctx, source)
		fact.Evaluation = err == nil && verified != nil && verified.Seq == fact.Seq &&
			verified.SourceBinding == fact.SourceBinding && verified.EvidenceHash == fact.EvidenceHash &&
			verified.EpisodeID == fact.EpisodeID && verified.Target == fact.Target
	}
}
