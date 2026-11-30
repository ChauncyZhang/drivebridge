package syncer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"time"

	"github.com/rclone/rclone/internal/bridge/markdown"
	"github.com/rclone/rclone/internal/bridge/model"
)

// ObserveAIEvaluationFile requires a dedicated evaluation file and the original
// confirmed repair. It downloads the provider object without adopting a snapshot.
func (e *Engine) ObserveAIEvaluationFile(ctx context.Context, request model.AIEvaluationFileRequest) (model.AIEvaluationFileProof, error) {
	var out model.AIEvaluationFileProof
	dir, err := model.AIEvaluationDirectory(request.ExecutionID)
	if err != nil || request.EntryID == "" || request.RequestID == "" {
		return out, model.ErrUnsupportedContent
	}
	in, err := e.store.Entry(ctx, request.EntryID)
	if err != nil {
		return out, err
	}
	if in.Remote != dir+"/"+model.AIEvaluationFileName || in.Kind != model.KindFile ||
		in.Token == "" || in.CloudName != model.AIEvaluationFileName || in.FrozenBy != "" {
		return out, model.ErrUnsupportedContent
	}
	parent, err := e.store.EntryByRemote(ctx, dir)
	if err != nil {
		return out, err
	}
	if parent.Kind != model.KindFolder || parent.Token == "" || parent.CloudName != dir || parent.FrozenBy != "" {
		return out, model.ErrVersionChanged
	}
	receipt, err := e.CompletedAIRepair(ctx, request.RequestID)
	if err != nil {
		return out, err
	}
	if receipt.Receipt.EntryID != in.ID || receipt.Receipt.Generation != in.Generation || receipt.FinalSnapshot != in.RemoteCheckpoint {
		return out, model.ErrVersionChanged
	}
	snapshot, err := e.store.Snapshot(ctx, receipt.FinalSnapshot)
	if err != nil {
		return out, err
	}
	if snapshot.ID != receipt.FinalSnapshot || snapshot.Token != in.Token || string(snapshot.FileData) != receipt.OutputHash {
		return out, model.ErrVersionChanged
	}
	if err := e.check(ctx); err != nil {
		return out, err
	}
	if err := e.checkEvaluationListing(ctx, "", dir, parent.Token, "folder"); err != nil {
		return out, err
	}
	if err := e.checkEvaluationListing(ctx, parent.Token, model.AIEvaluationFileName, in.Token, "file"); err != nil {
		return out, err
	}
	start := time.Now().UTC()
	observed, err := e.source.ObserveFile(ctx, in.Token)
	if err != nil {
		return out, err
	}
	if observed.Reader == nil {
		return out, model.ErrUnknownResult
	}
	hash := sha256.New()
	size, readErr := io.Copy(hash, io.LimitReader(observed.Reader, markdown.MaxMarkdownBytes+1))
	closeErr := observed.Reader.Close()
	if err = errors.Join(readErr, closeErr); err != nil {
		return out, err
	}
	got := hex.EncodeToString(hash.Sum(nil))
	if size > markdown.MaxMarkdownBytes || size != observed.Size || observed.Token != in.Token ||
		observed.Identity.Kind != model.FileIdentityObservation || observed.Identity.Validate() != nil ||
		observed.Identity.StartedAt.Before(start) || observed.Identity.SHA256 != got || got != receipt.OutputHash {
		return out, model.ErrUnknownResult
	}
	if err := e.checkEvaluationListing(ctx, parent.Token, model.AIEvaluationFileName, in.Token, "file"); err != nil {
		return out, err
	}
	if err := e.checkEvaluationListing(ctx, "", dir, parent.Token, "folder"); err != nil {
		return out, err
	}
	current, err := e.store.Entry(ctx, in.ID)
	if err != nil {
		return out, err
	}
	currentParent, err := e.store.Entry(ctx, parent.ID)
	if err != nil {
		return out, err
	}
	if current != in || currentParent != parent {
		return out, model.ErrVersionChanged
	}
	if err := e.check(ctx); err != nil {
		return out, err
	}
	return model.AIEvaluationFileProof{Completed: receipt, File: observed.Identity,
		ObjectSHA256: hashAIValue(in.Token), ParentSHA256: hashAIValue(parent.Token)}, nil
}

func (e *Engine) checkEvaluationListing(ctx context.Context, parent, name, token, kind string) error {
	items, err := e.source.List(ctx, parent)
	if err != nil {
		return err
	}
	matches := 0
	for _, item := range items {
		if item.Name != name && item.Token != token {
			continue
		}
		if item.Name != name || item.Token != token || item.Type != kind ||
			item.ParentToken != "" && item.ParentToken != parent {
			return model.ErrVersionChanged
		}
		matches++
	}
	if matches != 1 {
		return model.ErrUnknownResult
	}
	return nil
}
