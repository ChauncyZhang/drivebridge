package store

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/model"
	bolt "go.etcd.io/bbolt"
)

// This catches discovery based on a truncated recent/status list, as well as
// treating uncached or queued directories as failed. All expected IDs come
// from the independently constructed source records, never from the index.
func TestAIFailureIndexFindsAllFailedDirectories(t *testing.T) {
	s, _, sc := openTest(t)
	entries := failureFolders(t, s, sc, 10100)
	want := map[model.EntryID]string{}
	for i := 10000; i < 10100; i++ {
		code := fmt.Sprintf("test-code-%d", i)
		failure := directoryFailure(code)
		if err := s.RecordDirectoryOnline(ctx, entries[i], &failure); err != nil {
			t.Fatal(err)
		}
		want[entries[i].ID] = code
	}
	items, pages := allAIFailures(t, s, sc.MountID, 17)
	if len(items) != 100 || pages != 6 {
		t.Fatalf("got %d failures in %d pages, want 100/6", len(items), pages)
	}
	for _, f := range items {
		code, ok := want[f.Target.EntryID]
		if !ok || f.Failure.APICode != code || f.Domain != "directory" || f.Target.Type != "directory_entry" || f.Target.MountID != sc.MountID || f.Target.ProfileID != sc.ProfileID || f.EpisodeID == "" || f.EvidenceHash == "" || f.NotBefore.IsZero() {
			t.Fatalf("wrong failure facts: %+v", f)
		}
		delete(want, f.Target.EntryID)
		b, err := json.Marshal(f)
		if err != nil || strings.Contains(string(b), "private-resource-") || strings.Contains(string(b), "private-folder-") {
			t.Fatalf("unsafe diagnostic payload: %s, %v", b, err)
		}
	}
	if len(want) != 0 {
		t.Fatalf("lost %d source failures", len(want))
	}
}

func directoryFailure(code string) model.OnlineFailure {
	return model.OnlineFailure{SchemaVersion: 1, ID: "observation", Operation: "list", Phase: "directory", Cause: "api_error_unknown", Outcome: "not_dispatched", APICode: code, At: time.Date(2026, 11, 27, 1, 0, 0, 0, time.UTC)}
}

func failureFolders(t *testing.T, s *Store, sc Scope, n int) []model.Entry {
	t.Helper()
	entries := make([]model.Entry, n)
	if err := s.update(ctx, func(tx *bolt.Tx) error {
		for i := range entries {
			e := model.Entry{ID: model.EntryID(uuid.NewString()), MountID: sc.MountID, ProfileID: sc.ProfileID, Kind: model.KindFolder, Remote: fmt.Sprintf("private-folder-%d", i), Token: fmt.Sprintf("private-resource-%d", i), Status: model.StatusQueued}
			entries[i] = e
			if err := saveEntry(tx, e); err != nil {
				return err
			}
			if err := put(tx, "metadata", string(e.ID), Metadata{}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return entries
}

func allAIFailures(t *testing.T, s *Store, mount model.MountID, limit int) ([]model.AIFailure, int) {
	t.Helper()
	req := model.AIFailurePageRequest{MountID: mount, Limit: limit}
	var out []model.AIFailure
	pages := 0
	for i := 0; i < 10000; i++ {
		page, err := s.AIFailuresPage(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		if page.Indexing {
			if page.Done || len(page.Items) > 0 {
				t.Fatal("incomplete index reported a completed discovery scan")
			}
			continue
		}
		pages++
		out = append(out, page.Items...)
		if page.Done {
			return out, pages
		}
		if page.Next <= req.After || page.Through < page.Next {
			t.Fatalf("nonprogressing page: %+v", page)
		}
		req.After, req.Through = page.Next, page.Through
	}
	t.Fatal("failure index never finished")
	return nil, 0
}

// Updating a not-yet-consumed row must not lose it behind a frozen high-water.
// A second identical read/write must not invent a new episode or sequence.
func TestAIFailurePaginationConcurrentChanges(t *testing.T) {
	s, _, sc := openTest(t)
	entries := failureFolders(t, s, sc, 3)
	f := directoryFailure("first")
	for _, e := range entries[:2] {
		if err := s.RecordDirectoryOnline(ctx, e, &f); err != nil {
			t.Fatal(err)
		}
	}
	initial, _ := allAIFailures(t, s, sc.MountID, 100)
	first, err := s.AIFailuresPage(ctx, model.AIFailurePageRequest{MountID: sc.MountID, Limit: 1})
	if err != nil || len(first.Items) != 1 || first.Done {
		t.Fatalf("first: %+v, %v", first, err)
	}
	f.APICode = "changed"
	if err := s.RecordDirectoryOnline(ctx, entries[1], &f); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordDirectoryOnline(ctx, entries[2], &f); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordDirectoryOnline(ctx, entries[0], nil); err != nil {
		t.Fatal(err)
	}
	last, err := s.AIFailuresPage(ctx, model.AIFailurePageRequest{MountID: sc.MountID, After: first.Next, Through: first.Through, Limit: 1})
	if err != nil || !last.Done || len(last.Items) != 0 || last.Next != first.Through {
		t.Fatalf("frozen page: %+v, %v", last, err)
	}
	next, err := s.AIFailuresPage(ctx, model.AIFailurePageRequest{MountID: sc.MountID, After: first.Through, Limit: 10})
	if err != nil || !next.Done || len(next.Items) != 2 {
		t.Fatalf("new facts lost: %+v, %v", next, err)
	}
	if next.Items[0].EpisodeID != initial[1].EpisodeID {
		t.Fatal("same failure update reset episode")
	}
	if err := s.update(ctx, func(tx *bolt.Tx) error {
		var m Metadata
		if err := get(tx, "metadata", string(entries[1].ID), &m); err != nil {
			return err
		}
		return put(tx, "metadata", string(entries[1].ID), m)
	}); err != nil {
		t.Fatal(err)
	}
	stable, _ := allAIFailures(t, s, sc.MountID, 10)
	if stable[0].Seq != next.Items[0].Seq || stable[0].EpisodeID != next.Items[0].EpisodeID {
		t.Fatal("identical facts created new admission")
	}
	if err := s.RecordDirectoryOnline(ctx, entries[0], &f); err != nil {
		t.Fatal(err)
	}
	after, _ := allAIFailures(t, s, sc.MountID, 10)
	for _, row := range after {
		if row.Target.EntryID == entries[0].ID && row.EpisodeID == initial[0].EpisodeID {
			t.Fatal("new failure after resolution reused a closed episode")
		}
	}
}

// A persisted marker cannot certify an index after an older writer has changed
// source rows without running hooks. Deleted sources must not be returned.
func TestAIFailureIndexReopenAndResolvedSources(t *testing.T) {
	s, dir, sc := openTest(t)
	entries := failureFolders(t, s, sc, 3)
	f := directoryFailure("old")
	for _, e := range entries[:2] {
		if err := s.RecordDirectoryOnline(ctx, e, &f); err != nil {
			t.Fatal(err)
		}
	}
	before, _ := allAIFailures(t, s, sc.MountID, 10)
	if err := s.update(ctx, func(tx *bolt.Tx) error {
		if err := tx.Bucket([]byte("entries")).Delete([]byte(entries[0].ID)); err != nil {
			return err
		}
		m := Metadata{DirectoryOnline: &model.OnlineRecord{Last: &f}}
		b, _ := json.Marshal(m)
		return tx.Bucket([]byte("metadata")).Put([]byte(entries[2].ID), b)
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if err := reopened.BindScope(ctx, sc); err != nil {
		t.Fatal(err)
	}
	after, _ := allAIFailures(t, reopened, sc.MountID, 10)
	if len(after) != 2 {
		t.Fatalf("rebuild lost/new or retained deleted source: %+v", after)
	}
	for _, row := range after {
		if row.Target.EntryID == entries[0].ID {
			t.Fatal("deleted source returned")
		}
		if row.Target.EntryID == entries[1].ID && (row.EpisodeID != before[1].EpisodeID || row.Seq != before[1].Seq) {
			t.Fatal("reopen reset unchanged failure")
		}
	}
	if _, err := reopened.AIFailuresPage(ctx, model.AIFailurePageRequest{MountID: "other"}); err == nil {
		t.Fatal("accepted different mount")
	}
	if _, err := reopened.AIFailuresPage(ctx, model.AIFailurePageRequest{MountID: sc.MountID, Limit: 501}); err == nil {
		t.Fatal("accepted unbounded page")
	}
}

// A file conflict replaces its failed upload rather than admitting two AI
// candidates. A still-unconfirmed older write remains an observable failure.
func TestAIFailureIndexFilesAndNamespaceLifecycle(t *testing.T) {
	s, _, sc := openTest(t)
	en, j := stage(t, s, entry(t, s, "format.md"), "body\n")
	if _, _, err := s.Prepare(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.PauseJob(ctx, j.ID, model.StatusBlocked, "unsupported_content"); err != nil {
		t.Fatal(err)
	}
	rows, _ := allAIFailures(t, s, sc.MountID, 10)
	if len(rows) != 1 || rows[0].Target.JobID != j.ID || rows[0].Generation != en.Generation || rows[0].Failure.Cause != "unsupported_content" {
		t.Fatalf("missing format failure: %+v", rows)
	}
	originalEpisode := rows[0].EpisodeID
	c := model.Conflict{ID: model.ConflictID(uuid.NewString()), EntryID: en.ID, Generation: en.Generation, Local: j.Local, Remote: j.Local, Draft: j.Local, Reason: "content"}
	if err := s.SaveConflict(ctx, c); err != nil {
		t.Fatal(err)
	}
	rows, _ = allAIFailures(t, s, sc.MountID, 10)
	if len(rows) != 1 || rows[0].Target.ConflictID != c.ID {
		t.Fatalf("conflict duplicated/lost: %+v", rows)
	}
	if rows[0].EpisodeID != originalEpisode {
		t.Fatal("switching to conflict reset the same file generation's episode")
	}
	f := directoryFailure("transport")
	r := namespaceRecord{Op: model.NamespaceOp{ID: "controlled-op", Kind: "rename", State: "finished", Online: &model.OnlineRecord{Last: &f}}, Before: []model.Entry{en}, ActionPending: true, Dispatched: true}
	if err := s.update(ctx, func(tx *bolt.Tx) error { return put(tx, "namespace", r.Op.ID, r) }); err != nil {
		t.Fatal(err)
	}
	rows, _ = allAIFailures(t, s, sc.MountID, 10)
	if len(rows) != 2 || rows[1].Target.NamespaceID != r.Op.ID || rows[1].Target.Type != "namespace_op" {
		t.Fatalf("unconfirmed namespace lost: %+v", rows)
	}
	// Finished refers to the local phase. Cloud action completion, not that
	// word alone, determines whether a retained historical error is current.
	r.ActionPending = false
	if err := s.update(ctx, func(tx *bolt.Tx) error { return put(tx, "namespace", r.Op.ID, r) }); err != nil {
		t.Fatal(err)
	}
	rows, _ = allAIFailures(t, s, sc.MountID, 10)
	if len(rows) != 1 {
		t.Fatalf("completed namespace retained as failure: %+v", rows)
	}
	r.Op.State, r.ActionPending = "aborted", true
	if err := s.update(ctx, func(tx *bolt.Tx) error { return put(tx, "namespace", r.Op.ID, r) }); err != nil {
		t.Fatal(err)
	}
	rows, _ = allAIFailures(t, s, sc.MountID, 10)
	if len(rows) != 1 {
		t.Fatalf("aborted namespace retained as failure: %+v", rows)
	}
	if err := s.update(ctx, func(tx *bolt.Tx) error {
		c.Resolved = true
		if err := put(tx, "conflicts", string(c.ID), c); err != nil {
			return err
		}
		return saveJob(tx, jobRecord{Job: model.Job{ID: "older-unknown", EntryID: en.ID, Generation: en.Generation - 1, State: model.StatusBlocked}, Operations: []model.Operation{{ID: "previously-dispatched"}}})
	}); err != nil {
		t.Fatal(err)
	}
	rows, _ = allAIFailures(t, s, sc.MountID, 10)
	if len(rows) != 1 || rows[0].Target.JobID != "older-unknown" || rows[0].Generation != en.Generation-1 {
		t.Fatalf("unconfirmed predecessor hidden: %+v", rows)
	}
}

func TestAIFailureCorruptSequenceFailsClosed(t *testing.T) {
	s, _, sc := openTest(t)
	e := failureFolders(t, s, sc, 1)[0]
	f := directoryFailure("unknown")
	if err := s.RecordDirectoryOnline(ctx, e, &f); err != nil {
		t.Fatal(err)
	}
	allAIFailures(t, s, sc.MountID, 10)
	if err := s.update(ctx, func(tx *bolt.Tx) error {
		// This sorts after sequence 1, but cannot be decoded as uint64.
		b := tx.Bucket([]byte("ai_failure_seqs"))
		if err := b.SetSequence(1000); err != nil {
			return err
		}
		return b.Put([]byte{0, 0, 0, 0, 0, 0, 1}, []byte("directory/"+string(e.ID)))
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AIFailuresPage(ctx, model.AIFailurePageRequest{MountID: sc.MountID, Limit: 10}); err == nil {
		t.Fatal("corrupt index reported successful discovery")
	}
}

// Entry identity changes must publish fresh evidence above the previous
// cursor, even when the failed job itself has not changed.
func TestAIFailureEntryChangesPublishAboveCursor(t *testing.T) {
	s, _, sc := openTest(t)
	en, j := stage(t, s, entry(t, s, "rename.md"), "body\n")
	if _, _, err := s.Prepare(ctx, j.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.PauseJob(ctx, j.ID, model.StatusBlocked, "unsupported_content"); err != nil {
		t.Fatal(err)
	}
	rows, _ := allAIFailures(t, s, sc.MountID, 10)
	before := rows[0]
	if err := s.update(ctx, func(tx *bolt.Tx) error {
		e, err := entryTx(tx, en.ID)
		if err != nil {
			return err
		}
		e.Remote = "renamed.md"
		return saveEntry(tx, e)
	}); err != nil {
		t.Fatal(err)
	}
	page, err := s.AIFailuresPage(ctx, model.AIFailurePageRequest{MountID: sc.MountID, After: before.Seq, Limit: 10})
	if err != nil || len(page.Items) != 1 {
		t.Fatalf("entry change invisible after cursor: %+v, %v", page, err)
	}
	if page.Items[0].EpisodeID != before.EpisodeID || page.Items[0].EvidenceHash == before.EvidenceHash {
		t.Fatal("identity change reset budget or retained stale evidence")
	}
	for _, tombstone := range []bool{true, false} {
		if err := s.update(ctx, func(tx *bolt.Tx) error {
			var m Metadata
			if err := get(tx, "metadata", string(en.ID), &m); err != nil {
				return err
			}
			m.Tombstone = tombstone
			return put(tx, "metadata", string(en.ID), m)
		}); err != nil {
			t.Fatal(err)
		}
		rows, _ := allAIFailures(t, s, sc.MountID, 10)
		if tombstone && len(rows) != 0 || !tombstone && len(rows) != 1 {
			t.Fatalf("wrong failure visibility after tombstone=%v: %+v", tombstone, rows)
		}
	}
}

func TestAIFailureScanDoesNotWakeContentWork(t *testing.T) {
	s, _, sc := openTest(t)
	e := failureFolders(t, s, sc, 1)[0]
	wake := s.HistoryWake()
	allAIFailures(t, s, sc.MountID, 10)
	select {
	case <-wake:
		t.Fatal("metadata-only failure scan woke content/history workers")
	default:
	}
	f := directoryFailure("real-source-change")
	if err := s.RecordDirectoryOnline(ctx, e, &f); err != nil {
		t.Fatal(err)
	}
	select {
	case <-wake:
	default:
		t.Fatal("source mutation stopped waking workers")
	}
}

func TestAIFailureRemovalDeliveredAfterDiscoveryCursor(t *testing.T) {
	s, _, sc := openTest(t)
	e := failureFolders(t, s, sc, 1)[0]
	f := directoryFailure("upstream")
	if err := s.RecordDirectoryOnline(ctx, e, &f); err != nil {
		t.Fatal(err)
	}
	rows, _ := allAIFailures(t, s, sc.MountID, 10)
	before := rows[0]
	if err := s.RecordDirectoryOnline(ctx, e, nil); err != nil {
		t.Fatal(err)
	}
	page, err := s.AIFailuresPage(ctx, model.AIFailurePageRequest{MountID: sc.MountID, After: before.Seq, Limit: 10})
	if err != nil || len(page.Items) != 0 || len(page.Removed) != 1 || !page.Done {
		t.Fatalf("source disappearance lost above cursor: %+v, %v", page, err)
	}
	removed := page.Removed[0]
	if removed.Target != before.Target || removed.EpisodeID != before.EpisodeID || removed.Seq <= before.Seq {
		t.Fatalf("removal lost its original owner/episode: %+v", removed)
	}
	// This is only an inventory notification, not a fabricated repair receipt.
	// Repeated resolved metadata must not continually publish new events.
	if err := s.RecordDirectoryOnline(ctx, e, nil); err != nil {
		t.Fatal(err)
	}
	again, err := s.AIFailuresPage(ctx, model.AIFailurePageRequest{MountID: sc.MountID, After: page.Next, Limit: 10})
	if err != nil || len(again.Items)+len(again.Removed) != 0 || again.Next != page.Next {
		t.Fatalf("unchanged resolved source generated events: %+v, %v", again, err)
	}
}
