package syncer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"path"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/cloud"
	"github.com/rclone/rclone/internal/bridge/markdown"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
)

// ObserveAIEvaluationFile independently reads the dedicated evaluation
// resource and its original confirmed repair without adopting a snapshot.
func (e *Engine) ObserveAIEvaluationFile(ctx context.Context, request model.AIEvaluationFileRequest) (model.AIEvaluationFileProof, error) {
	var out model.AIEvaluationFileProof
	if request.EntryID == "" || request.RequestID == "" {
		return out, model.ErrUnsupportedContent
	}
	in, parent, err := e.evaluationEntries(ctx, request.ExecutionID, true)
	if errors.Is(err, store.ErrNotFound) {
		return out, model.ErrUnsupportedContent
	}
	if err != nil {
		return out, err
	}
	if request.EntryID != in.ID {
		return out, model.ErrIdentityChanged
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
	if snapshot.ID != receipt.FinalSnapshot || snapshot.Token != in.Token {
		return out, model.ErrVersionChanged
	}
	out = model.AIEvaluationFileProof{Completed: receipt, ObjectSHA256: hashAIValue(in.Token), ParentSHA256: hashAIValue(parent.Token)}
	if in.Kind == model.KindDocx {
		if string(snapshot.Markdown) != receipt.OutputHash {
			return model.AIEvaluationFileProof{}, model.ErrVersionChanged
		}
		out.Document, err = e.readEvaluationDocument(ctx, in, parent, snapshot, string(snapshot.Markdown), nil)
		if err != nil {
			return model.AIEvaluationFileProof{}, err
		}
	} else {
		if string(snapshot.FileData) != receipt.OutputHash {
			return model.AIEvaluationFileProof{}, model.ErrVersionChanged
		}
		out.File, err = e.readEvaluationFile(ctx, in, parent, receipt.OutputHash)
		if err != nil {
			return model.AIEvaluationFileProof{}, err
		}
	}
	out.RepairEvidence, err = e.store.EvaluationFileRepairEvidence(ctx, receipt)
	if err != nil {
		return model.AIEvaluationFileProof{}, err
	}
	return out, nil
}

// ObserveAIEvaluationBaseline reads the provider's current remote side while
// preserving the local checkpoint used as the three-way merge base.
func (e *Engine) ObserveAIEvaluationBaseline(ctx context.Context, request model.AIEvaluationBaselineRequest) (model.AIEvaluationFileBaseline, error) {
	return e.observeAIEvaluationBaseline(ctx, request, nil)
}

// ObserveAIEvaluationDocumentEdit proves the operation against the still-held
// mounted snapshot and independently fetched current provider contents.
func (e *Engine) ObserveAIEvaluationDocumentEdit(ctx context.Context, request model.AIEvaluationBaselineRequest, operation model.Operation) (model.AIEvaluationDocumentRead, error) {
	baseline, err := e.observeAIEvaluationBaseline(ctx, request, &operation)
	return baseline.Document, err
}

func (e *Engine) observeAIEvaluationBaseline(ctx context.Context, request model.AIEvaluationBaselineRequest, operation *model.Operation) (model.AIEvaluationFileBaseline, error) {
	var out model.AIEvaluationFileBaseline
	in, parent, err := e.evaluationEntries(ctx, request.ExecutionID, true)
	if err != nil {
		return out, err
	}
	if request.RemoteSHA256 == "" || operation != nil && (in.Kind != model.KindDocx || request.RemoteSHA256 == request.BaseSHA256) {
		return out, model.ErrVersionChanged
	}
	if err := e.verifyEvaluationCheckpoint(ctx, in, request.BaseSHA256); err != nil {
		return out, err
	}
	out = model.AIEvaluationFileBaseline{EntryID: in.ID, Generation: in.Generation, SnapshotID: in.RemoteCheckpoint,
		BaseSHA256: request.BaseSHA256, ObjectSHA256: hashAIValue(in.Token), ParentSHA256: hashAIValue(parent.Token)}
	if in.Kind == model.KindDocx {
		snapshot, err := e.store.Snapshot(ctx, in.RemoteCheckpoint)
		if err != nil {
			return model.AIEvaluationFileBaseline{}, err
		}
		observed, err := e.readEvaluationDocument(ctx, in, parent, snapshot, request.RemoteSHA256, operation)
		if err != nil {
			return model.AIEvaluationFileBaseline{}, err
		}
		out.Document = *observed
		return out, nil
	}
	out.File, err = e.readEvaluationFile(ctx, in, parent, request.RemoteSHA256)
	if err != nil {
		return model.AIEvaluationFileBaseline{}, err
	}
	return out, nil
}

func (e *Engine) verifyEvaluationCheckpoint(ctx context.Context, in model.Entry, base string) error {
	if base == "" || in.Status != model.StatusSynced || string(in.LocalCheckpoint) != base ||
		in.Local != in.LocalCheckpoint || in.Visible != in.LocalCheckpoint || in.RemoteCheckpoint == "" {
		return model.ErrVersionChanged
	}
	snapshot, err := e.store.VerifiedSnapshot(ctx, in.RemoteCheckpoint)
	if err != nil {
		return err
	}
	digest := snapshot.FileData
	if in.Kind == model.KindDocx && snapshot.XML != "" && snapshot.FileData == "" {
		digest = snapshot.Markdown
	}
	if snapshot.ID != in.RemoteCheckpoint || snapshot.Token != in.Token || string(digest) != base {
		return model.ErrVersionChanged
	}
	return nil
}

// WithAIEvaluationMountBaseline serializes the scoped remote fixture update
// with a normal background refresh of the same mounted entry.
func (e *Engine) WithAIEvaluationMountBaseline(ctx context.Context, executionID string, baseline model.AIEvaluationFileBaseline, update func(context.Context) error) error {
	if err := e.check(ctx); err != nil {
		return err
	}
	ctx, release, err := e.entryLock(ctx, baseline.EntryID)
	if err != nil {
		return err
	}
	defer release()
	document := baseline.Document != (model.AIEvaluationDocumentRead{})
	check := func() error {
		in, parent, err := e.evaluationEntries(ctx, executionID, document)
		if err != nil {
			return err
		}
		if document != (in.Kind == model.KindDocx) || in.ID != baseline.EntryID ||
			in.Generation != baseline.Generation || in.RemoteCheckpoint != baseline.SnapshotID ||
			hashAIValue(in.Token) != baseline.ObjectSHA256 || hashAIValue(parent.Token) != baseline.ParentSHA256 {
			return model.ErrVersionChanged
		}
		if err := e.verifyEvaluationCheckpoint(ctx, in, baseline.BaseSHA256); err != nil {
			return err
		}
		if document {
			snapshot, err := e.store.Snapshot(ctx, baseline.SnapshotID)
			if err != nil {
				return err
			}
			if !baseline.Document.Valid() || baseline.File != (model.FileIdentity{}) ||
				baseline.Document.SHA256 != baseline.BaseSHA256 || baseline.Document.Revision != snapshot.Revision ||
				baseline.Document.XMLSHA256 != string(snapshot.XML) {
				return model.ErrVersionChanged
			}
		}
		return nil
	}
	if err := check(); err != nil {
		return err
	}
	if err := update(ctx); err != nil {
		return err
	}
	if err := e.check(ctx); err != nil {
		return err
	}
	return check()
}

// PlanAIEvaluationDocumentEdit binds one safe replacement to the held native
// checkpoint. The caller rechecks the provider and records dispatch intent.
func (e *Engine) PlanAIEvaluationDocumentEdit(ctx context.Context, executionID string, baseline model.AIEvaluationFileBaseline, remote string) (model.Operation, error) {
	in, _, err := e.evaluationEntries(ctx, executionID, true)
	if err != nil {
		return model.Operation{}, err
	}
	if in.Kind != model.KindDocx || in.ID != baseline.EntryID || in.RemoteCheckpoint != baseline.SnapshotID ||
		in.Generation != baseline.Generation || !baseline.Document.Valid() || baseline.Document.SHA256 != baseline.BaseSHA256 {
		return model.Operation{}, model.ErrVersionChanged
	}
	snapshot, before, err := e.loadDoc(ctx, baseline.SnapshotID)
	if err != nil {
		return model.Operation{}, err
	}
	if snapshot.Revision != baseline.Document.Revision || string(snapshot.XML) != baseline.Document.XMLSHA256 {
		return model.Operation{}, model.ErrVersionChanged
	}
	codec, err := e.codecForBundle(ctx, snapshot.Bundle)
	if err != nil {
		return model.Operation{}, err
	}
	plan, err := codec.PlanMerged([]byte(remote), before, before)
	if err != nil {
		return model.Operation{}, err
	}
	if plan.ConflictReason != "" || string(plan.Markdown) != remote || len(plan.Operations) != 1 ||
		plan.Operations[0].Kind != model.OperationBlockReplace {
		return model.Operation{}, model.ErrUnsupportedContent
	}
	op, err := e.bind(plan.Operations[0])
	if err != nil {
		return model.Operation{}, err
	}
	return codec.ProjectHash(op, before)
}

func (e *Engine) evaluationEntries(ctx context.Context, executionID string, allowDocument bool) (model.Entry, model.Entry, error) {
	dir, err := model.AIEvaluationMountedDirectory(executionID)
	if err != nil {
		return model.Entry{}, model.Entry{}, model.ErrUnsupportedContent
	}
	in, err := e.store.EntryByRemote(ctx, dir+"/"+model.AIEvaluationFileName)
	if err != nil {
		return in, model.Entry{}, err
	}
	file := in.Kind == model.KindFile && in.CloudName == model.AIEvaluationFileName
	document := allowDocument && model.IsAIEvaluationDocument(in)
	if in.Remote != dir+"/"+model.AIEvaluationFileName || in.Token == "" || in.FrozenBy != "" || !file && !document {
		return in, model.Entry{}, model.ErrUnsupportedContent
	}
	parent, err := e.store.EntryByRemote(ctx, dir)
	if err != nil {
		return in, parent, err
	}
	if parent.Kind != model.KindFolder || parent.Token == "" || parent.CloudName != path.Base(dir) || parent.FrozenBy != "" ||
		in.MountID != parent.MountID || in.ProfileID != parent.ProfileID {
		return in, parent, model.ErrVersionChanged
	}
	if err := e.checkEvaluationFileMetadata(ctx, in.ID, parent.ID); err != nil {
		return in, parent, err
	}
	return in, parent, nil
}

func (e *Engine) checkEvaluationFileMetadata(ctx context.Context, ids ...model.EntryID) error {
	for _, id := range ids {
		metadata, err := e.store.Metadata(ctx, id)
		if err != nil {
			return err
		}
		if metadata.Tombstone || metadata.FuseSoftRemove != "" || metadata.SafeSavePending != "" || metadata.SafeSaveParked || metadata.VirtualType != "" {
			return model.ErrVersionChanged
		}
	}
	return nil
}

func (e *Engine) readEvaluationFile(ctx context.Context, in, parent model.Entry, wantHash string) (model.FileIdentity, error) {
	observed, err := e.readEvaluationProviderFile(ctx, parent.CloudName, parent.Token, in.Token, wantHash)
	if err != nil {
		return model.FileIdentity{}, err
	}
	if err := e.checkEvaluationEntriesUnchanged(ctx, in, parent); err != nil {
		return model.FileIdentity{}, err
	}
	return observed, nil
}

func (e *Engine) checkEvaluationEntriesUnchanged(ctx context.Context, in, parent model.Entry) error {
	current, err := e.store.Entry(ctx, in.ID)
	if err != nil {
		return err
	}
	currentParent, err := e.store.Entry(ctx, parent.ID)
	if err != nil {
		return err
	}
	if current != in || currentParent != parent {
		return model.ErrVersionChanged
	}
	if err := e.checkEvaluationFileMetadata(ctx, in.ID, parent.ID); err != nil {
		return err
	}
	return e.check(ctx)
}

func (e *Engine) readEvaluationDocument(ctx context.Context, in, parent model.Entry, snapshot model.Snapshot, wantHash string, operation *model.Operation) (*model.AIEvaluationDocumentRead, error) {
	_, pinned, err := e.loadDoc(ctx, snapshot.ID)
	if err != nil {
		return nil, err
	}
	codec, err := e.codecForBundle(ctx, snapshot.Bundle)
	if err != nil {
		return nil, err
	}
	start := time.Now().UTC()
	doc, err := e.fetchEvaluationProviderDocument(ctx, parent.CloudName, parent.Token, in.Token)
	if err != nil {
		return nil, err
	}
	sameContent := wantHash == string(snapshot.Markdown)
	if sameContent && doc.Revision != snapshot.Revision {
		return nil, model.ErrVersionChanged
	}
	fresh, err := codec.Decode(doc.XML, doc.Revision, markdown.Options{
		ProjectionVersion: pinned.ProjectionVersion, SourceURL: doc.SourceURL, ReferenceMap: doc.ReferenceMap})
	if err != nil {
		return nil, err
	}
	markdownHash, xmlHash := sha256.Sum256(fresh.Markdown), sha256.Sum256(fresh.XML)
	xmlDigest := hex.EncodeToString(xmlHash[:])
	if hex.EncodeToString(markdownHash[:]) != wantHash || !bytes.Equal(fresh.ReferenceMap, pinned.ReferenceMap) ||
		sameContent && xmlDigest != string(snapshot.XML) {
		return nil, model.ErrUnknownResult
	}
	if !sameContent && (doc.Revision == snapshot.Revision || xmlDigest == string(snapshot.XML)) {
		return nil, model.ErrVersionChanged
	}
	if operation != nil {
		if err := codec.Verify(pinned, fresh, *operation); err != nil {
			return nil, err
		}
	}
	if err := e.checkEvaluationEntriesUnchanged(ctx, in, parent); err != nil {
		return nil, err
	}
	return &model.AIEvaluationDocumentRead{Revision: doc.Revision, XMLSHA256: xmlDigest,
		AIEvaluationContentObservation: model.AIEvaluationContentObservation{ObservationID: uuid.NewString(), SHA256: wantHash,
			StartedAt: start, CompletedAt: time.Now().UTC()}}, nil
}

func (e *Engine) fetchEvaluationProviderDocument(ctx context.Context, dir, parent, token string) (cloud.Document, error) {
	checkPlacement := func() error {
		if err := e.checkEvaluationListing(ctx, "", dir, parent, "folder"); err != nil {
			return err
		}
		return e.checkEvaluationListing(ctx, parent, model.AIEvaluationDocumentName, token, "docx")
	}
	if err := e.check(ctx); err != nil {
		return cloud.Document{}, err
	}
	if err := checkPlacement(); err != nil {
		return cloud.Document{}, err
	}
	doc, err := e.source.FetchDoc(ctx, token, "")
	if err != nil {
		return cloud.Document{}, err
	}
	if doc.Token != token || doc.Revision == "" || len(doc.Warnings) != 0 {
		return cloud.Document{}, model.ErrVersionChanged
	}
	if err := checkPlacement(); err != nil {
		return cloud.Document{}, err
	}
	return doc, e.check(ctx)
}

// ObserveAIEvaluationProvisionedDocument verifies the new provider document
// before the worker can discover it through the mounted directory.
func (e *Engine) ObserveAIEvaluationProvisionedDocument(ctx context.Context, execution, parent, token, wantHash string) (model.AIEvaluationDocumentRead, error) {
	dir, err := model.AIEvaluationDirectory(execution)
	if err != nil || parent == "" || token == "" || wantHash == "" {
		return model.AIEvaluationDocumentRead{}, model.ErrUnsupportedContent
	}
	codec, err := e.codecForBundle(ctx, model.AIBundleRef{})
	if err != nil {
		return model.AIEvaluationDocumentRead{}, err
	}
	start := time.Now().UTC()
	doc, err := e.fetchEvaluationProviderDocument(ctx, dir, parent, token)
	if err != nil {
		return model.AIEvaluationDocumentRead{}, err
	}
	view, err := codec.Decode(doc.XML, doc.Revision, markdown.Options{ReferenceMap: doc.ReferenceMap, SourceURL: doc.SourceURL})
	if err != nil {
		return model.AIEvaluationDocumentRead{}, err
	}
	projected, raw := sha256.Sum256(view.Markdown), sha256.Sum256(view.XML)
	if hex.EncodeToString(projected[:]) != wantHash {
		return model.AIEvaluationDocumentRead{}, model.ErrUnknownResult
	}
	return model.AIEvaluationDocumentRead{Revision: doc.Revision, XMLSHA256: hex.EncodeToString(raw[:]),
		AIEvaluationContentObservation: model.AIEvaluationContentObservation{ObservationID: uuid.NewString(), SHA256: wantHash,
			StartedAt: start, CompletedAt: time.Now().UTC()}}, nil
}

// ObserveAIEvaluationProvisionedFile confirms a provider-only receipt while
// the dedicated fixture is still being discovered by the local mount.
func (e *Engine) ObserveAIEvaluationProvisionedFile(ctx context.Context, execution, parent, token, wantHash string) (model.FileIdentity, error) {
	dir, err := model.AIEvaluationDirectory(execution)
	if err != nil || parent == "" || token == "" || wantHash == "" {
		return model.FileIdentity{}, model.ErrUnsupportedContent
	}
	return e.readEvaluationProviderFile(ctx, dir, parent, token, wantHash)
}

func (e *Engine) readEvaluationProviderFile(ctx context.Context, dir, parent, token, wantHash string) (model.FileIdentity, error) {
	if err := e.check(ctx); err != nil {
		return model.FileIdentity{}, err
	}
	if err := e.checkEvaluationListing(ctx, "", dir, parent, "folder"); err != nil {
		return model.FileIdentity{}, err
	}
	if err := e.checkEvaluationListing(ctx, parent, model.AIEvaluationFileName, token, "file"); err != nil {
		return model.FileIdentity{}, err
	}
	start := time.Now().UTC()
	observed, err := e.source.ObserveFile(ctx, token)
	if err != nil {
		return model.FileIdentity{}, err
	}
	if observed.Reader == nil {
		return model.FileIdentity{}, model.ErrUnknownResult
	}
	hash := sha256.New()
	size, readErr := io.Copy(hash, io.LimitReader(observed.Reader, markdown.MaxMarkdownBytes+1))
	closeErr := observed.Reader.Close()
	if err = errors.Join(readErr, closeErr); err != nil {
		return model.FileIdentity{}, err
	}
	got := hex.EncodeToString(hash.Sum(nil))
	if size > markdown.MaxMarkdownBytes || size != observed.Size || observed.Token != token ||
		observed.Identity.Kind != model.FileIdentityObservation || observed.Identity.Validate() != nil ||
		observed.Identity.StartedAt.Before(start) || observed.Identity.SHA256 != got || got != wantHash {
		return model.FileIdentity{}, model.ErrUnknownResult
	}
	if err := e.checkEvaluationListing(ctx, parent, model.AIEvaluationFileName, token, "file"); err != nil {
		return model.FileIdentity{}, err
	}
	if err := e.checkEvaluationListing(ctx, "", dir, parent, "folder"); err != nil {
		return model.FileIdentity{}, err
	}
	return observed.Identity, e.check(ctx)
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
			parent != "" && item.ParentToken != "" && item.ParentToken != parent {
			return model.ErrVersionChanged
		}
		matches++
	}
	if matches != 1 {
		return model.ErrUnknownResult
	}
	return nil
}
