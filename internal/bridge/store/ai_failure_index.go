package store

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

const (
	aiFailureStates  = "ai_failure_states"
	aiFailureSeqs    = "ai_failure_seqs"
	aiFailureEntries = "ai_failure_entries"
	aiFailureRebuild = "ai_failure_rebuild"
)

type aiFailureState struct {
	Schema int             `json:"schema"`
	Active bool            `json:"active"`
	Fact   model.AIFailure `json:"fact"`
}

type aiFailureRebuildState struct {
	Schema int    `json:"schema"`
	Stage  int    `json:"stage"`
	After  string `json:"after"`
}

// Reconcile on every open: a previously installed writer may have changed
// sources without maintaining this index. Existing episodes/sequences survive.
func initAIFailureIndexTx(tx *bolt.Tx) error {
	for _, name := range []string{aiFailureStates, aiFailureSeqs, aiFailureEntries} {
		if _, err := tx.CreateBucketIfNotExists([]byte(name)); err != nil {
			return err
		}
	}
	return put(tx, "meta", aiFailureRebuild, aiFailureRebuildState{Schema: 1})
}

func aiFailureSeqKey(n uint64) []byte {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], n)
	return b[:]
}

func hashAIFailure(v any) string {
	b, _ := json.Marshal(v)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func unresolvedAIFailure(r *model.OnlineRecord) bool {
	return r != nil && !r.Resolved && r.Last != nil && r.Last.Cause != "" && r.Last.Cause != "canceled"
}

func aiFailureEntryTx(tx *bolt.Tx, id model.EntryID) (model.Entry, Metadata, bool, error) {
	e, err := entryTx(tx, id)
	if errors.Is(err, ErrNotFound) {
		return e, Metadata{}, false, nil
	}
	if err != nil {
		return e, Metadata{}, false, err
	}
	var m Metadata
	err = get(tx, "metadata", string(id), &m)
	if errors.Is(err, ErrNotFound) {
		return e, m, false, nil
	}
	return e, m, err == nil && !m.Tombstone, err
}

// Read the authoritative row again. The index is only an accelerator and may
// contain a source deleted by GC or changed by an older installed writer.
func aiFailureFactTx(tx *bolt.Tx, key string) (*model.AIFailure, error) {
	parts := strings.SplitN(key, "/", 2)
	if len(parts) != 2 || parts[1] == "" {
		return nil, ErrIntegrity
	}
	var scope Scope
	if err := get(tx, "meta", "scope", &scope); err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, nil // initialization before BindScope
		}
		return nil, err
	}
	f := model.AIFailure{SchemaVersion: 1, Target: model.AITarget{MountID: scope.MountID, ProfileID: scope.ProfileID}}
	var e model.Entry
	var record *model.OnlineRecord
	var evidence any
	switch parts[0] {
	case "directory":
		entry, metadata, live, err := aiFailureEntryTx(tx, model.EntryID(parts[1]))
		if err != nil || !live || entry.Kind != model.KindFolder || !unresolvedAIFailure(metadata.DirectoryOnline) {
			return nil, err
		}
		e, record = entry, metadata.DirectoryOnline
		f.Domain, f.Target.Type = "directory", "directory_entry"
		f.Target.DiagnosticCycle = string(e.ID)
		evidence = metadata.DirectoryVerifiedAt
	case "job":
		j, err := jobTx(tx, model.JobID(parts[1]))
		if errors.Is(err, ErrNotFound) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		entry, _, live, err := aiFailureEntryTx(tx, j.Job.EntryID)
		if err != nil || !live || j.Superseded || j.LocalReceipt || j.Job.State == model.StatusSynced || j.Job.State == model.StatusConflict {
			return nil, err
		}
		if j.Job.State != model.StatusBlocked && j.ErrorCode == "" && !unresolvedAIFailure(j.Online) {
			return nil, nil
		}
		e, record = entry, j.Online
		f.Domain, f.Target.Type, f.Target.JobID = "file", "file_entry", j.Job.ID
		f.Generation = j.Job.Generation
		f.Failure.Cause = j.ErrorCode
		if f.Failure.Cause == "" {
			f.Failure.Cause = "blocked"
		}
		evidence = []any{j.Job, j.ErrorCode, j.Diagnostic, j.Operations, j.Results}
	case "conflict":
		var c model.Conflict
		if err := get(tx, "conflicts", parts[1], &c); err != nil {
			if errors.Is(err, ErrNotFound) {
				return nil, nil
			}
			return nil, err
		}
		entry, _, live, err := aiFailureEntryTx(tx, c.EntryID)
		if err != nil || !live || c.Resolved || c.Generation != entry.Generation {
			return nil, err
		}
		e = entry
		f.Domain, f.Target.Type, f.Target.ConflictID = "file", "file_entry", c.ID
		f.Failure.Cause, f.Failure.Outcome = c.Reason, "not_dispatched"
		if f.Failure.Cause == "" {
			f.Failure.Cause = "conflict"
		}
		evidence = c
	case "namespace":
		var r namespaceRecord
		if err := get(tx, "namespace", parts[1], &r); err != nil {
			if errors.Is(err, ErrNotFound) {
				return nil, nil
			}
			return nil, err
		}
		if r.LocalReceipt || r.LocalCancel || r.Op.State == "aborted" || r.Op.State == "finished" && !r.ActionPending || !unresolvedAIFailure(r.Op.Online) {
			return nil, nil
		}
		record = r.Op.Online
		f.Domain, f.Target.Type, f.Target.NamespaceID = "namespace", "namespace_op", r.Op.ID
		var err error
		e, err = namespaceAIEntryTx(tx, scope, r, "")
		if err != nil {
			if r.Op.Kind != "mkdir" || !errors.Is(err, model.ErrIdentityChanged) && !errors.Is(err, ErrNotFound) {
				return nil, err
			}
			// Keep the original unresolved operation visible. An individually
			// unavailable result must not poison unrelated account discovery.
			e = model.Entry{}
			f.Target.EntryID = r.Op.ResultID
		}
		f.SourceBinding = aiNamespaceFailureBinding(scope, r)
		evidence = []any{r.Op, r.Dispatched, r.CloudStep, r.CompletedSteps, r.ActionPending, r.WaitFor}
	default:
		return nil, ErrIntegrity
	}
	if e.ID != "" {
		if e.MountID != scope.MountID || e.ProfileID != scope.ProfileID {
			return nil, model.ErrIdentityChanged
		}
		f.Target.EntryID = e.ID
		if f.Target.JobID == "" {
			f.Generation = e.Generation
		}
	}
	if record != nil {
		f.NotBefore = record.NotBefore
		if unresolvedAIFailure(record) {
			f.Failure = *record.Last
		}
		if record.CycleID != "" {
			f.Target.DiagnosticCycle = record.CycleID
		}
	}
	// Include provider identity and paths in the digest, never in the DTO.
	if f.SourceBinding == "" {
		f.SourceBinding = aiFailureBinding(scope, f.Target, e)
	}
	f.EvidenceHash = hashAIFailure([]any{f, scope, e.Token, e.Remote, evidence})
	return &f, nil
}

func aiFailureBinding(scope Scope, target model.AITarget, e model.Entry) string {
	return hashAIFailure([]any{scope, target.Type, target.EntryID, target.NamespaceID, e.Token, e.Remote})
}

func aiNamespaceFailureBinding(scope Scope, work namespaceRecord) string {
	return hashAIFailure([]any{scope, work.Op.ID, work.Op.Kind, work.Op.Src, work.Op.Dst, work.Before})
}

func reconcileAIFailureTx(tx *bolt.Tx, key string) error {
	fact, err := aiFailureFactTx(tx, key)
	if err != nil {
		return err
	}
	if fact != nil && fact.Domain == "file" {
		b, err := tx.Bucket([]byte(aiFailureEntries)).CreateBucketIfNotExists([]byte(fact.Target.EntryID))
		if err != nil {
			return err
		}
		if err := b.Put([]byte(key), []byte{1}); err != nil {
			return err
		}
	}
	var old aiFailureState
	err = get(tx, aiFailureStates, key, &old)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	if err == nil && old.Schema != 1 {
		return ErrIntegrity
	}
	if fact == nil && !old.Active {
		return nil
	}
	if fact != nil && old.Active && old.Fact.EvidenceHash == fact.EvidenceHash {
		return nil
	}
	seqs := tx.Bucket([]byte(aiFailureSeqs))
	if old.Fact.Seq != 0 {
		if err := seqs.Delete(aiFailureSeqKey(old.Fact.Seq)); err != nil {
			return err
		}
	}
	next, err := seqs.NextSequence()
	if err != nil {
		return err
	}
	state := aiFailureState{Schema: 1, Fact: old.Fact}
	if fact != nil {
		fact.Seq = next
		fact.EpisodeID = old.Fact.EpisodeID
		if !old.Active || old.Fact.Generation != fact.Generation {
			fact.EpisodeID = uuid.NewString()
		}
		// Upload diagnostics and content conflicts are different views of the
		// same accepted save. Changing that view must not buy a new budget.
		// Likewise, namespace phases share the original operation's episode.
		if fact.Domain == "file" {
			fact.EpisodeID = hashAIFailure([]any{"file", fact.Target.MountID, fact.Target.EntryID, fact.Generation})
		} else if fact.Domain == "namespace" {
			fact.EpisodeID = hashAIFailure([]any{"namespace", fact.Target.MountID, fact.Target.NamespaceID})
		} else if fact.Domain == "directory" && fact.Target.DiagnosticCycle != "" && fact.Target.DiagnosticCycle != string(fact.Target.EntryID) {
			fact.EpisodeID = fact.Target.DiagnosticCycle
		}
		state.Active, state.Fact = true, *fact
	}
	state.Fact.Seq = next
	if err := seqs.Put(aiFailureSeqKey(next), []byte(key)); err != nil {
		return err
	}
	// Inactive state remembers the closed episode; a later activation receives
	// a new one even though OnlineRecord.First retains its historical value.
	return put(tx, aiFailureStates, key, state)
}

func indexAIFailurePutTx(tx *bolt.Tx, bucket, key string) error {
	if tx.Bucket([]byte(aiFailureStates)) == nil {
		return nil
	}
	switch bucket {
	case "entries", "metadata":
		if err := reconcileAIFailureTx(tx, "directory/"+key); err != nil {
			return err
		}
		b := tx.Bucket([]byte(aiFailureEntries)).Bucket([]byte(key))
		if b == nil {
			return nil
		}
		var sources []string
		if err := b.ForEach(func(k, _ []byte) error { sources = append(sources, string(k)); return nil }); err != nil {
			return err
		}
		for _, source := range sources {
			if err := reconcileAIFailureTx(tx, source); err != nil {
				return err
			}
		}
		return nil
	case "jobs":
		return reconcileAIFailureTx(tx, "job/"+key)
	case "conflicts":
		return reconcileAIFailureTx(tx, "conflict/"+key)
	case "namespace":
		return reconcileAIFailureTx(tx, "namespace/"+key)
	}
	return nil
}

// Each call visits at most 500 sources. The cursor is durable and never used
// as an admission or budget key. Writes behind it are covered by the put hook.
func rebuildAIFailureBatchTx(tx *bolt.Tx) (bool, error) {
	var progress aiFailureRebuildState
	if err := get(tx, "meta", aiFailureRebuild, &progress); err != nil {
		return false, err
	}
	if progress.Schema != 1 {
		return false, ErrIntegrity
	}
	stages := []struct{ bucket, prefix string }{{"metadata", "directory/"}, {"conflicts", "conflict/"}, {"jobs", "job/"}, {"namespace", "namespace/"}, {aiFailureStates, ""}}
	budget := 500
	for progress.Stage < len(stages) && budget > 0 {
		stage := stages[progress.Stage]
		c := tx.Bucket([]byte(stage.bucket)).Cursor()
		k, _ := c.First()
		if progress.After != "" {
			k, _ = c.Seek([]byte(progress.After))
			if string(k) == progress.After {
				k, _ = c.Next()
			}
		}
		// Copy keys first: reconciliation can rewrite the states bucket.
		var keys []string
		for k != nil && len(keys) < budget {
			keys = append(keys, string(k))
			k, _ = c.Next()
		}
		for _, key := range keys {
			if err := reconcileAIFailureTx(tx, stage.prefix+key); err != nil {
				return false, err
			}
			progress.After = key
		}
		budget -= len(keys)
		if k == nil {
			progress.Stage++
			progress.After = ""
		}
	}
	if err := put(tx, "meta", aiFailureRebuild, progress); err != nil {
		return false, err
	}
	return progress.Stage == len(stages), nil
}

func (s *Store) AIFailuresPage(ctx context.Context, req model.AIFailurePageRequest) (page model.AIFailurePage, err error) {
	page.SchemaVersion = 1
	if req.Limit == 0 {
		req.Limit = 100
	}
	if req.Limit < 1 || req.Limit > 500 {
		return page, ErrInvalidState
	}
	ctx, admission, err := s.AdmitHistoryReferences(ctx)
	if err != nil {
		return page, err
	}
	defer admission()
	// Index maintenance is not content work. In particular, polling must not
	// wake the upload/history loops on an otherwise idle account disk.
	s.mu.Lock()
	defer s.mu.Unlock()
	if err = ctx.Err(); err != nil {
		return page, err
	}
	if !s.bound {
		return page, ErrUnbound
	}
	if s.closed {
		return page, bolt.ErrDatabaseNotOpen
	}
	err = s.db.Update(func(tx *bolt.Tx) error {
		if err := s.checkProtectionTx(tx); err != nil {
			return err
		}
		if req.MountID != s.scope.MountID {
			return model.ErrIdentityChanged
		}
		page.MountID, page.ProfileID, page.IdentityHash = s.scope.MountID, s.scope.ProfileID, s.scope.IdentityHash
		page.After = req.After
		ready, err := rebuildAIFailureBatchTx(tx)
		if err != nil {
			return err
		}
		if !ready {
			page.Indexing = true
			return nil
		}
		seqs := tx.Bucket([]byte(aiFailureSeqs))
		page.Through = req.Through
		if page.Through == 0 {
			page.Through = seqs.Sequence()
		}
		if page.Through > seqs.Sequence() || req.After > page.Through {
			return ErrInvalidState
		}
		page.Next = req.After
		c := seqs.Cursor()
		var keys []struct {
			seq    uint64
			source string
		}
		if req.After < page.Through {
			for k, v := c.Seek(aiFailureSeqKey(req.After + 1)); k != nil && len(keys) < req.Limit; k, v = c.Next() {
				if len(k) != 8 || v == nil {
					return ErrIntegrity
				}
				if binary.BigEndian.Uint64(k) > page.Through {
					break
				}
				keys = append(keys, struct {
					seq    uint64
					source string
				}{binary.BigEndian.Uint64(k), string(v)})
			}
		}
		for _, key := range keys {
			page.Next = key.seq
			if err := reconcileAIFailureTx(tx, key.source); err != nil {
				return err
			}
			var state aiFailureState
			if err := get(tx, aiFailureStates, key.source, &state); err != nil {
				return err
			}
			if state.Fact.Seq == key.seq {
				if state.Active {
					page.Items = append(page.Items, state.Fact)
				} else {
					page.Removed = append(page.Removed, state.Fact)
				}
			}
		}
		k, _ := seqs.Cursor().Seek(aiFailureSeqKey(page.Next + 1))
		if k != nil && len(k) != 8 {
			return ErrIntegrity
		}
		page.Done = page.Next == page.Through || k == nil || binary.BigEndian.Uint64(k) > page.Through
		if page.Done {
			page.Next = page.Through
		}
		return ctx.Err()
	})
	return
}
