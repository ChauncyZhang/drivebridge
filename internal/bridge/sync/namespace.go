package syncer

import (
	"context"
	"errors"
	"path"
	"strings"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/internal/bridge/cloud"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/online"
	"github.com/rclone/rclone/internal/bridge/store"
	"github.com/rclone/rclone/lib/larkcli"
)

var errNamespaceRenameYield = errors.New("folder rename deferred to a fresh metadata pass")

func (e *Engine) syncNamespace(ctx context.Context) error {
	var renameBefore time.Time
	if deadline, ok := ctx.Deadline(); ok {
		// Reserve a share of this pass before slower namespace work consumes
		// it. The rename and its verification both need usable time.
		renameBefore = deadline.Add(-min(time.Until(deadline)/3, e.opt.SliceDuration))
	}
	ctx, admission, err := e.store.AdmitHistoryReferences(ctx)
	if err != nil {
		return err
	}
	defer admission()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-e.namespaceGate:
	}
	defer func() { e.namespaceGate <- struct{}{} }()
	list, err := e.store.NamespaceSchedule(ctx)
	if err != nil {
		return err
	}
	start := 0
	for i, w := range list {
		if w.Ordinal > e.namespaceCursor {
			start = i
			break
		}
	}
	var failures []error
	completed := map[string]bool{}
	for n := 0; n < len(list); n++ {
		i := (start + n) % len(list)
		work := list[i]
		if ctx.Err() != nil {
			return errors.Join(append(failures, ctx.Err())...)
		}
		if !work.Ready {
			continue
		}
		blocked := false
		for j := 0; j < i; j++ {
			if !completed[list[j].Op.ID] && relatedNamespaceWork(list[j], work) {
				blocked = true
				break
			}
		}
		if blocked {
			continue
		}
		e.namespaceCursor = work.Ordinal
		// Whole-file recovery backups retain the caller's transfer budget. Only
		// namespace list reads use short slices, and the cursor survives timeouts.
		err = e.namespaceAction(ctx, work.Op, renameBefore)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		current, readErr := e.store.NamespaceJournal(ctx, work.Op.ID)
		if readErr != nil {
			failures = append(failures, readErr)
			continue
		}
		completed[work.Op.ID] = !current.ActionPending
	}
	return errors.Join(failures...)
}
func relatedNamespaceWork(a, b store.NamespaceWork) bool {
	if relatedNamespace(a.Op, b.Op) {
		return true
	}
	for _, left := range a.Bindings {
		if left.Token != "" {
			for _, right := range b.Bindings {
				if left.Token == right.Token {
					return true
				}
			}
		}
	}
	return false
}
func (e *Engine) namespaceList(ctx context.Context, parent string) ([]larkcli.DriveItem, error) {
	readCtx, cancel := context.WithTimeout(ctx, e.opt.SliceDuration)
	defer cancel()
	return e.source.List(readCtx, parent)
}

func relatedNamespace(a, b model.NamespaceOp) bool {
	for _, left := range []model.EntryID{a.SrcID, a.DstID, a.ResultID} {
		if left == "" {
			continue
		}
		for _, right := range []model.EntryID{b.SrcID, b.DstID, b.ResultID} {
			if left == right {
				return true
			}
		}
	}
	for _, left := range []string{a.Src, a.Dst} {
		if left == "" {
			continue
		}
		for _, right := range []string{b.Src, b.Dst} {
			if right != "" && (left == right || strings.HasPrefix(left, right+"/") || strings.HasPrefix(right, left+"/")) {
				return true
			}
		}
	}
	return false
}
func listedToken(items []larkcli.DriveItem, token string) (larkcli.DriveItem, bool) {
	for _, item := range items {
		if item.Token == token {
			return item, true
		}
	}
	return larkcli.DriveItem{}, false
}

func listedNamespaceResource(items []larkcli.DriveItem, token string, kind model.Kind) (out larkcli.DriveItem, found bool, err error) {
	for _, item := range items {
		if item.Token != token {
			continue
		}
		if found {
			return out, false, model.ErrUnknownResult
		}
		if item.Type != string(kind) {
			return out, false, model.ErrIdentityChanged
		}
		out, found = item, true
	}
	return
}

func listedMkdirDestination(items []larkcli.DriveItem, token, parent, name string) (larkcli.DriveItem, error) {
	item, found, err := listedNamespaceResource(items, token, model.KindFolder)
	if err != nil {
		return item, err
	}
	if !found || item.ParentToken != "" && item.ParentToken != parent {
		return item, model.ErrUnknownResult
	}
	for _, other := range items {
		if other.Token != token && other.Name == name && (other.ParentToken == "" || other.ParentToken == parent) {
			return item, model.ErrVersionChanged
		}
	}
	return item, nil
}

func (e *Engine) namespaceAction(ctx context.Context, op model.NamespaceOp, renameBefore time.Time) (retErr error) {
	defer func() {
		if retErr == nil || errors.Is(retErr, errNamespaceRenameYield) || errors.Is(retErr, store.ErrBusy) && !errors.Is(retErr, errParentPending) || errors.Is(retErr, store.ErrSafeSavePending) || errors.Is(retErr, store.ErrFrozen) || errors.Is(retErr, store.ErrNamespaceWritePaused) {
			return
		}
		// The action may have dispatched a mutation since its scheduling snapshot.
		// Only the current durable journal can describe that uncertainty.
		work, err := e.store.NamespaceJournal(context.WithoutCancel(ctx), op.ID)
		if err != nil {
			return
		}
		outcome := "unknown"
		if work.Dispatched {
			outcome = "dispatched_unconfirmed"
		} else if len(work.Completed) == 0 {
			outcome = "not_dispatched"
		}
		operation := op.Kind
		if operation == "replace" {
			operation = "delete"
		}
		failure := online.Capture(ctx, retErr, operation, "unknown", outcome, e.now())
		if errors.Is(retErr, errParentPending) {
			failure.Cause, failure.Action = "parent_pending", "wait_dependency"
		}
		_ = e.store.RecordNamespaceOnlineFailure(context.WithoutCancel(ctx), op.ID, failure)
	}()
	id := op.SrcID
	if op.Kind == "mkdir" || op.Kind == "replace" {
		id = op.ResultID
	}
	ctx, unlock, err := e.entryLock(ctx, id)
	if err != nil {
		return err
	}
	defer unlock()
	work, err := e.store.NamespaceJournal(ctx, op.ID)
	if err != nil {
		return err
	}
	// A cancellation pause does not authorize another write. Dispatched work may
	// still follow its read-only reconciliation branch; the store dispatch gate
	// also prevents any remaining step after that observation succeeds.
	if work.Online != nil && (work.Online.PausedReason == "cancel_" || work.Online.PausedReason == "cancel_user_stop" || work.Online.PausedReason == "cancel_unspecified_cancel" || work.Online.PausedReason == "cancel_caller_gone") && !work.Dispatched {
		return nil
	}
	if work.SafeSaveBackup {
		if work.SafeSaveCompleted {
			return nil
		}
		fs.Debugf(nil, "safe_save_pending: backup rename awaits durable replacement")
		return store.ErrSafeSavePending
	}
	if err = e.check(ctx); err != nil {
		return online.AtPhase(err, op.Kind, "identity_check")
	}
	en, err := e.store.Entry(ctx, id)
	if err != nil {
		return err
	}
	if e.deps.ShouldSyncPath != nil {
		for _, remote := range []string{op.Src, op.Dst, en.Remote} {
			if allowed, err := e.deps.ShouldSyncPath(ctx, remote); err != nil || !allowed {
				return err
			}
		}
	}
	if e.deps.LocalOnly != nil && e.deps.LocalOnly(en.Remote) {
		return e.store.AcknowledgeNamespaceAction(ctx, op.ID)
	}
	if op.Kind == "mkdir" {
		return e.createFolder(ctx, work, en, renameBefore)
	}
	if op.Kind == "replace" {
		src, err := e.store.Entry(ctx, op.SrcID)
		if err != nil {
			return err
		}
		if src.Token == "" {
			return e.store.AcknowledgeNamespaceAction(ctx, op.ID)
		}
		if en.Status != model.StatusSynced {
			return store.ErrBusy
		}
		return e.deleteResource(ctx, work, src, "cleanup_source")
	}
	if op.Kind == "delete" {
		if en.Token == "" {
			return e.store.AcknowledgeNamespaceAction(ctx, op.ID)
		}
		return e.deleteResource(ctx, work, en, "delete")
	}
	if en.Token == "" {
		return e.store.AcknowledgeNamespaceAction(ctx, op.ID)
	}
	parent, err := e.parentToken(ctx, op.Dst)
	if err != nil {
		return err
	}
	destination, err := e.store.NamespaceDestinationProof(ctx, op.ID)
	if err != nil {
		return err
	}
	if destination.Entry != en || destination.ParentToken != parent {
		return model.ErrIdentityChanged
	}
	desired := path.Base(op.Dst)
	if en.Kind == model.KindDocx {
		desired = cloudName(model.Entry{Remote: op.Dst, Kind: en.Kind})
	}
	items, err := e.namespaceList(ctx, parent)
	if err != nil {
		return err
	}
	item, atDestination, err := listedNamespaceResource(items, en.Token, en.Kind)
	if err != nil {
		return err
	}
	if !atDestination {
		if work.Dispatched {
			return model.ErrUnknownResult
		}
		if err = e.store.BeginNamespaceDispatch(ctx, op.ID, "move"); err != nil {
			return err
		}
		moveErr := e.source.Move(ctx, en.Token, en.Kind, parent)
		if errors.Is(moveErr, cloud.ErrNotDispatched) {
			return errors.Join(moveErr, e.store.RejectNamespaceDispatch(context.WithoutCancel(ctx), op.ID, "move"))
		}
		items, err = e.namespaceList(ctx, parent)
		if err != nil {
			return errors.Join(moveErr, err)
		}
		item, atDestination, err = listedNamespaceResource(items, en.Token, en.Kind)
		if err != nil {
			return errors.Join(moveErr, err)
		}
		if !atDestination {
			return errors.Join(model.ErrUnknownResult, moveErr)
		}
		if err = e.store.ConfirmNamespaceStep(ctx, op.ID, "move"); err != nil {
			return err
		}
		work, err = e.store.NamespaceJournal(ctx, op.ID)
		if err != nil {
			return err
		}
	} else if work.Dispatched && work.Step == "move" {
		if err = e.store.ConfirmNamespaceStep(ctx, op.ID, "move"); err != nil {
			return err
		}
		work, err = e.store.NamespaceJournal(ctx, op.ID)
		if err != nil {
			return err
		}
	}
	if item.Name != desired {
		if work.Dispatched {
			return model.ErrUnknownResult
		}
		if err = e.store.BeginNamespaceDispatch(ctx, op.ID, "rename"); err != nil {
			return err
		}
		renameErr := e.source.Rename(ctx, en.Token, en.Kind, desired)
		if errors.Is(renameErr, cloud.ErrNotDispatched) {
			return errors.Join(renameErr, e.store.RejectNamespaceDispatch(context.WithoutCancel(ctx), op.ID, "rename"))
		}
		items, err = e.namespaceList(ctx, parent)
		if err != nil {
			return errors.Join(renameErr, err)
		}
		item, atDestination, err = listedNamespaceResource(items, en.Token, en.Kind)
		if err != nil {
			return errors.Join(renameErr, err)
		}
		if !atDestination || item.Name != desired {
			return errors.Join(model.ErrUnknownResult, renameErr)
		}
		if err = e.store.ConfirmNamespaceStep(ctx, op.ID, "rename"); err != nil {
			return err
		}
	} else if work.Dispatched && work.Step == "rename" {
		if err = e.store.ConfirmNamespaceStep(ctx, op.ID, "rename"); err != nil {
			return err
		}
	}
	if err = e.check(ctx); err != nil {
		return online.AtPhase(err, op.Kind, "identity_check")
	}
	return e.store.ConfirmNamespaceDestination(ctx, destination)
}
func (e *Engine) deleteResource(ctx context.Context, work store.NamespaceWork, en model.Entry, step string) error {
	if work.Dispatched {
		if work.Op.Kind == "delete" && step == "delete" && work.Step == step {
			confirmed, err := e.reconcileNamespaceDelete(ctx, work, en)
			if err != nil {
				return err
			}
			if confirmed {
				return nil
			}
		}
		return model.ErrUnknownResult
	}
	if !work.Completed[step] {
		if step == "delete" && work.Op.Kind == "delete" && en.Kind != model.KindFolder {
			missing, err := e.reconcileNamespaceDelete(ctx, work, en)
			if err != nil {
				return err
			}
			if missing {
				return nil
			}
		}
		if en.Kind == model.KindFolder {
			children, err := e.namespaceList(ctx, en.Token)
			if err != nil {
				return err
			}
			if len(children) > 0 {
				return store.ErrBusy
			}
		}
		// Preserve newly acquired remote bytes before a destructive request.
		if en.Kind == model.KindFile {
			sn, err := e.observeFile(ctx, en.Token)
			if err != nil {
				return err
			}
			if err = e.store.ProtectNamespaceBackup(ctx, work.Op.ID, sn.ID); err != nil {
				return err
			}
		}
		if en.Kind == model.KindDocx {
			sn, _, err := e.fetchDoc(ctx, en.Token)
			if err != nil {
				return err
			}
			if err = e.store.ProtectNamespaceBackup(ctx, work.Op.ID, sn.ID); err != nil {
				return err
			}
		}
		if err := e.store.BeginNamespaceDispatch(ctx, work.Op.ID, step); err != nil {
			return err
		}
		if err := e.source.Delete(ctx, en.Token, en.Kind); err != nil {
			if errors.Is(err, cloud.ErrNotDispatched) {
				return errors.Join(err, e.store.RejectNamespaceDispatch(context.WithoutCancel(ctx), work.Op.ID, step))
			}
			return errors.Join(model.ErrUnknownResult, err)
		}
		// A successful explicit delete result plus a complete parent scan observes
		// removal. Lost responses are reconciled separately against the immutable
		// original parent and fulfill only removal from that synchronized directory.
		if step == "delete" && work.Op.Kind == "delete" {
			confirmed, err := e.reconcileNamespaceDelete(ctx, work, en)
			if err != nil {
				return err
			}
			if !confirmed {
				return model.ErrUnknownResult
			}
			return nil
		}
		original := en.Remote
		for _, old := range work.Before {
			if old.ID == en.ID {
				original = old.Remote
			}
		}
		parent, err := e.parentToken(ctx, original)
		if err != nil {
			return err
		}
		items, err := e.namespaceList(ctx, parent)
		if err != nil {
			return err
		}
		if _, found := listedToken(items, en.Token); found {
			return model.ErrUnknownResult
		}
		if err = e.store.ConfirmNamespaceStep(ctx, work.Op.ID, step); err != nil {
			return err
		}
	}
	return e.store.AcknowledgeNamespaceAction(ctx, work.Op.ID)
}

// Absence is scoped to the captured original parent; a moved resource is never
// followed to another folder or deleted again. Failed/incomplete reads prove nothing.
func (e *Engine) reconcileNamespaceDelete(ctx context.Context, work store.NamespaceWork, en model.Entry) (bool, error) {
	proof, err := e.store.NamespaceDeleteProof(ctx, work.Op.ID)
	if err != nil {
		return false, err
	}
	if proof.Entry != en {
		return false, model.ErrIdentityChanged
	}
	items, err := e.namespaceList(ctx, proof.ParentToken)
	if err != nil {
		return false, err
	}
	missing, err := missingFromParent(items, proof.ParentToken, en)
	if err != nil || !missing {
		return false, err
	}
	if err = e.store.ConfirmNamespaceDeleteAbsence(ctx, proof); err != nil {
		return false, err
	}
	return true, nil
}
func (e *Engine) createFolder(ctx context.Context, work store.NamespaceWork, en model.Entry, renameBefore time.Time) error {
	binding, err := e.store.NamespaceCreateParent(ctx, work.Op.ID)
	if err != nil {
		if errors.Is(err, store.ErrBusy) || errors.Is(err, store.ErrFrozen) {
			return errors.Join(errParentPending, err)
		}
		return err
	}
	parent := binding.Token
	if en.Token == "" {
		temp := work.TemporaryName
		if temp == "" {
			return model.ErrUnknownResult
		}
		if work.Dispatched {
			if work.Step != "create_folder" {
				return model.ErrUnknownResult
			}
			items, err := e.namespaceList(ctx, parent)
			if err != nil {
				return err
			}
			if err = e.namespaceObservationAllowed(ctx, work, en); err != nil {
				return err
			}
			matches := 0
			for _, item := range items {
				if item.Type == "folder" && item.Name == temp && item.Token != "" && (item.ParentToken == "" || item.ParentToken == parent) {
					en.Token = item.Token
					matches++
				}
			}
			if matches != 1 {
				return model.ErrUnknownResult
			}
		} else {
			if err = e.store.BeginNamespaceDispatch(ctx, work.Op.ID, "create_folder"); err != nil {
				return err
			}
			token, createErr := e.source.CreateFolder(ctx, parent, temp)
			if errors.Is(createErr, cloud.ErrNotDispatched) {
				return errors.Join(createErr, e.store.RejectNamespaceDispatch(context.WithoutCancel(ctx), work.Op.ID, "create_folder"))
			}
			if createErr != nil || token == "" {
				return errors.Join(model.ErrUnknownResult, createErr)
			}
			en.Token = token
		}
		if err = e.store.BindNamespaceFolder(ctx, work.Op.ID, en.Token); err != nil {
			return err
		}
		if err = e.store.ConfirmNamespaceStep(ctx, work.Op.ID, "create_folder"); err != nil {
			return err
		}
	}
	work, err = e.store.NamespaceJournal(ctx, work.Op.ID)
	if err != nil {
		return err
	}
	if work.Dispatched && work.Step == "create_folder" {
		items, er := e.namespaceList(ctx, parent)
		if er != nil {
			return er
		}
		if er = e.namespaceObservationAllowed(ctx, work, en); er != nil {
			return er
		}
		item, found, er := listedNamespaceResource(items, en.Token, model.KindFolder)
		if er != nil {
			return er
		}
		if !found || item.Name != work.TemporaryName || item.ParentToken != "" && item.ParentToken != parent {
			return model.ErrUnknownResult
		}
		if err = e.store.ConfirmNamespaceStep(ctx, work.Op.ID, "create_folder"); err != nil {
			return err
		}
		work, err = e.store.NamespaceJournal(ctx, work.Op.ID)
		if err != nil {
			return err
		}
	}
	proof, err := e.store.NamespaceDestinationProof(ctx, work.Op.ID)
	if err != nil {
		return err
	}
	items, err := e.namespaceList(ctx, proof.ParentToken)
	if err != nil {
		return err
	}
	if err = e.namespaceObservationAllowed(ctx, work, proof.Entry); err != nil {
		return err
	}
	item, err := listedMkdirDestination(items, proof.Entry.Token, proof.ParentToken, proof.Name)
	if err != nil {
		return online.AtPhase(err, "mkdir", "namespace_verify")
	}
	if item.Name != proof.Name {
		if work.Dispatched {
			if work.Step == "rename" && work.TemporaryName != "" && item.Name == work.TemporaryName {
				return online.AtPhase(errors.Join(model.ErrUnknownResult, online.ErrMkdirStillTemporary), "mkdir", "namespace_verify")
			}
			return model.ErrUnknownResult
		}
		if work.TemporaryName == "" || item.Name != work.TemporaryName {
			return online.AtPhase(model.ErrVersionChanged, "mkdir", "namespace_verify")
		}
		if !renameBefore.IsZero() && !time.Now().Before(renameBefore) {
			return errNamespaceRenameYield
		}
		if err = e.store.BeginNamespaceDispatch(ctx, work.Op.ID, "rename"); err != nil {
			return err
		}
		renameErr := e.source.Rename(ctx, proof.Entry.Token, model.KindFolder, proof.Name)
		if errors.Is(renameErr, cloud.ErrNotDispatched) {
			return errors.Join(renameErr, e.store.RejectNamespaceDispatch(context.WithoutCancel(ctx), work.Op.ID, "rename"))
		}
		items, err = e.namespaceList(ctx, proof.ParentToken)
		if err != nil {
			return errors.Join(renameErr, err)
		}
		if err = e.namespaceObservationAllowed(ctx, work, proof.Entry); err != nil {
			return err
		}
		item, err = listedMkdirDestination(items, proof.Entry.Token, proof.ParentToken, proof.Name)
		if err != nil {
			return online.AtPhase(errors.Join(renameErr, err), "mkdir", "namespace_verify")
		}
		if item.Name != proof.Name {
			return errors.Join(model.ErrUnknownResult, renameErr)
		}
	}
	return e.store.ConfirmNamespaceDestination(ctx, proof)
}

func (e *Engine) namespaceObservationAllowed(ctx context.Context, work store.NamespaceWork, entry model.Entry) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := e.check(ctx); err != nil {
		return err
	}
	for _, remote := range []string{work.Op.Src, work.Op.Dst, entry.Remote} {
		if remote == "" {
			continue
		}
		if e.deps.LocalOnly != nil && e.deps.LocalOnly(remote) {
			return model.ErrIdentityChanged
		}
		if e.deps.ShouldSyncPath != nil {
			allowed, err := e.deps.ShouldSyncPath(ctx, remote)
			if err != nil {
				return err
			}
			if !allowed {
				return model.ErrIdentityChanged
			}
		}
	}
	return nil
}
