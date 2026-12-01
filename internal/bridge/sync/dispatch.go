package syncer

import (
	"context"
	"errors"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/lib/larkcli"
)

var errDispatchYield = errors.New("background pass yielded after verified operations")
var errEntryBusy = errors.New("entry has another active operation")

// Ready recovery and verification must get a turn during a burst of uploads.
const consecutiveUploadLimit = 3

type quantumKey struct{}
type dispatchQuantum struct {
	operations int
	duration   time.Duration
}

type dispatchWork struct {
	ruleCandidate       *model.AIRuleRetryCandidate
	observationFailures int
	observeOnly         bool
	uploadPriority      bool
	cutoff              uint64
	epoch               uint64
	running, queued     bool
	after               time.Time
}
type dispatchResult struct {
	observeOnly   bool
	recovery      bool
	id            model.EntryID
	cutoff, epoch uint64
	err           error
	before        model.JobID
	metadata      bool
}
type dispatchRequest struct {
	observeOnly bool
	id          model.EntryID
	cutoff      uint64
	accepted    chan struct{}
}

// One dispatcher owns its queue. Network goroutines report results; they never
// mutate admission state or start the next generation of their own file.
type backgroundDispatcher struct {
	ruleScanAt     time.Time
	ruleRetryAfter map[model.EntryID]time.Time
	e              *Engine
	ctx            context.Context
	cancel         context.CancelFunc
	next           time.Time
	epoch          uint64
	entries        map[model.EntryID]*dispatchWork
	queue          []model.EntryID
	active         int
	metadataActive bool
	metadataWanted bool
	results        chan dispatchResult
	requests       chan dispatchRequest
	done           chan struct{}
	wg             sync.WaitGroup

	activeRecovery       int
	uploadsSinceRecovery int
}

func newBackgroundDispatcher(ctx context.Context, e *Engine) *backgroundDispatcher {
	ctx, cancel := context.WithCancel(ctx)
	return &backgroundDispatcher{ruleRetryAfter: map[model.EntryID]time.Time{}, e: e, ctx: ctx, cancel: cancel, next: e.now().Add(BackgroundSyncInterval), entries: map[model.EntryID]*dispatchWork{}, results: make(chan dispatchResult, e.opt.Concurrency+1), requests: make(chan dispatchRequest), done: make(chan struct{})}
}
func (d *backgroundDispatcher) close() { d.cancel(); d.wg.Wait(); close(d.done) }
func (d *backgroundDispatcher) admit(id model.EntryID, cutoff uint64) {
	d.admitWork(id, cutoff, true)
}

func (d *backgroundDispatcher) admitWork(id model.EntryID, cutoff uint64, uploadPriority bool) {
	w := d.entries[id]
	if w == nil {
		w = &dispatchWork{}
		d.entries[id] = w
	}
	w.cutoff = max(w.cutoff, cutoff)
	w.observeOnly = false
	w.uploadPriority = uploadPriority
	w.epoch = d.epoch
	if !w.running && !w.queued {
		w.queued = true
		d.queue = append(d.queue, id)
	}
}
func (d *backgroundDispatcher) manual(ctx context.Context, id model.EntryID, cutoff uint64) error {
	return d.request(ctx, id, cutoff, false)
}
func (d *backgroundDispatcher) observe(ctx context.Context, id model.EntryID, cutoff uint64) error {
	return d.request(ctx, id, cutoff, true)
}
func (d *backgroundDispatcher) request(ctx context.Context, id model.EntryID, cutoff uint64, observation bool) error {
	r := dispatchRequest{id: id, cutoff: cutoff, observeOnly: observation, accepted: make(chan struct{})}
	select {
	case d.requests <- r:
	case <-ctx.Done():
		return ctx.Err()
	case <-d.ctx.Done():
		return d.ctx.Err()
	}
	select {
	case <-r.accepted:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-d.ctx.Done():
		return d.ctx.Err()
	}
}
func (d *backgroundDispatcher) accept(r dispatchRequest) {
	if r.observeOnly {
		// Merge into existing work without creating any writable admission or epoch.
		if _, exists := d.entries[r.id]; !exists {
			d.entries[r.id] = &dispatchWork{cutoff: r.cutoff, epoch: d.epoch, queued: true, observeOnly: true}
			d.queue = append(d.queue, r.id)
		}
	} else {
		d.epoch++
		d.admit(r.id, r.cutoff)
	}
	close(r.accepted)
}
func (d *backgroundDispatcher) completed(r dispatchResult) {
	if r.metadata {
		d.metadataActive = false
		if errors.Is(r.err, errNamespaceRenameYield) {
			d.metadataWanted = true
		}
		d.resumeParentWaiters()
		return
	}
	d.active--
	if r.recovery {
		d.activeRecovery--
	}
	w := d.entries[r.id]
	if w == nil {
		return
	}
	w.running = false
	if r.observeOnly && w.epoch <= r.epoch {
		if r.err != nil && d.ctx.Err() == nil {
			// A failed local store/read must not create a completion/tick loop
			// even when its persistent next_due could not be recorded.
			w.observationFailures++
			delay := 2 * time.Second
			for i := 1; i < w.observationFailures && delay < 5*time.Minute; i++ {
				delay *= 2
			}
			if delay > 5*time.Minute {
				delay = 5 * time.Minute
			}
			w.after = time.Now().Add(delay)
			w.queued = true
			d.queue = append(d.queue, r.id)
			return
		}
		delete(d.entries, r.id)
		return
	}
	again := errors.Is(r.err, errDispatchYield) || errors.Is(r.err, errEntryBusy) || w.epoch > r.epoch
	if r.err == nil {
		again = again || d.hasAdmittedWork(r.id, w.cutoff, r.before)
	}
	if again && d.ctx.Err() == nil {
		if errors.Is(r.err, errEntryBusy) {
			w.after = time.Now().Add(time.Second)
		}
		w.queued = true
		d.queue = append(d.queue, r.id)
	} else {
		delete(d.entries, r.id)
	}
}

// Folder creation releases children independently of unrelated namespace errors.
// Never readmit a write whose dispatch may already have happened.
func (d *backgroundDispatcher) resumeParentWaiters() {
	jobs, err := d.e.store.Pending(d.ctx)
	if err != nil {
		return
	}
	for _, job := range jobs {
		if job.State != model.StatusPaused {
			continue
		}
		journal, err := d.e.store.Journal(d.ctx, job.ID)
		if err != nil {
			continue
		}
		if journal.ErrorCode != "parent_pending" && journal.ErrorCode != "network_or_protocol" {
			continue
		}
		if journal.Job.Plan != "" || len(journal.Job.OperationIDs) != 0 || len(journal.Operations) != 0 || len(journal.Results) != 0 || journal.Desired != "" {
			continue
		}
		entry, err := d.e.store.Entry(d.ctx, job.EntryID)
		if err != nil || entry.Token != "" {
			continue
		}
		if _, err = d.e.parentToken(d.ctx, entry.Remote); err != nil {
			continue
		}
		if err = d.e.store.ResumeJob(d.ctx, job.ID); err != nil {
			continue
		}
		d.e.retryMu.Lock()
		delete(d.e.retries, job.ID)
		d.e.retryMu.Unlock()
		// A newer epoch also preserves admission when the old pass is finishing.
		d.epoch++
		d.admit(job.EntryID, job.Generation)
	}
}
func (d *backgroundDispatcher) hasAdmittedWork(id model.EntryID, cutoff uint64, before model.JobID) bool {
	jobs, err := d.e.store.Pending(d.ctx)
	if err != nil {
		return false
	}
	for _, j := range jobs {
		if j.EntryID != id {
			continue
		}
		return j.ID != before && j.Generation <= cutoff && d.e.retryReady(j.ID) && (j.State == model.StatusQueued || j.State == model.StatusUploading || j.State == model.StatusMerging)
	}
	return false
}
func (d *backgroundDispatcher) tick() error {
	for {
		select {
		case r := <-d.results:
			d.completed(r)
		default:
			goto drained
		}
	}
drained:
	now := d.e.now()
	d.admitDueObservations(now)
	d.admitConfirmedRuleRetries(now)
	if !now.Before(d.next) {
		d.next = d.next.Add((now.Sub(d.next)/BackgroundSyncInterval + 1) * BackgroundSyncInterval)
		jobs, err := d.e.store.Pending(d.ctx)
		if err != nil {
			return err
		}
		pubs, err := d.e.store.PendingPublications(d.ctx)
		if err != nil {
			return err
		}
		cutoffs := map[model.EntryID]uint64{}
		uploads := map[model.EntryID]bool{}
		for _, j := range jobs {
			if _, seen := cutoffs[j.EntryID]; !seen {
				// Pending is in generation order for each entry. A newer
				// save cannot make an older unknown dispatch a ready upload.
				switch j.State {
				case model.StatusQueued, model.StatusMerging, model.StatusUploading:
					uploads[j.EntryID] = true
				}
			}
			cutoffs[j.EntryID] = max(cutoffs[j.EntryID], j.Generation)
		}
		for _, p := range pubs {
			cutoffs[p.EntryID] = max(cutoffs[p.EntryID], p.ExpectedGeneration)
		}
		ids := make([]model.EntryID, 0, len(cutoffs))
		for id := range cutoffs {
			ids = append(ids, id)
		}
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
		d.epoch++
		for _, id := range ids {
			d.admitWork(id, cutoffs[id], uploads[id])
		}
		d.metadataWanted = true
	}
	d.pump()
	return nil
}
func (w *dispatchWork) preferredUpload() bool {
	return w.uploadPriority && !w.observeOnly && w.ruleCandidate == nil
}

func (d *backgroundDispatcher) nextReadyWork(now time.Time) int {
	preferUpload := d.uploadsSinceRecovery < consecutiveUploadLimit
	// Leave a slot open for a save arriving while other paths await Feishu.
	// A single-slot dispatcher still alternates when both kinds are ready.
	recoveryAvailable := d.activeRecovery < max(1, d.e.opt.Concurrency-1)
	firstReady := -1
	for i, id := range d.queue {
		w := d.entries[id]
		upload := w.preferredUpload()
		if now.Before(w.after) || !upload && !recoveryAvailable {
			continue
		}
		if upload == preferUpload {
			return i
		}
		if firstReady < 0 {
			firstReady = i
		}
	}
	return firstReady
}

func (d *backgroundDispatcher) pump() {
	if d.ctx.Err() != nil || d.e.backgroundShouldYield() {
		return
	}
	for d.active < d.e.opt.Concurrency {
		index := d.nextReadyWork(time.Now())
		if index < 0 {
			break
		}
		id := d.queue[index]
		if index == 0 {
			d.queue[0] = ""
			d.queue = d.queue[1:]
		} else {
			d.queue = slices.Delete(d.queue, index, index+1)
		}
		w := d.entries[id]
		recovery := !w.preferredUpload()
		workCtx := d.ctx
		// A turn reserved after an upload burst may claim a normal credential
		// position. Other background recovery yields to a waiting upload.
		if recovery && d.uploadsSinceRecovery < consecutiveUploadLimit {
			workCtx = larkcli.WithDeferredCredentialAccess(workCtx)
		}
		if recovery {
			d.activeRecovery++
			d.uploadsSinceRecovery = 0
		} else {
			d.uploadsSinceRecovery = min(consecutiveUploadLimit, d.uploadsSinceRecovery+1)
		}
		w.queued = false
		w.running = true
		d.active++
		cutoff, epoch, observeOnly := w.cutoff, w.epoch, w.observeOnly
		candidate := w.ruleCandidate
		w.ruleCandidate = nil
		d.wg.Add(1)
		go func() {
			defer d.wg.Done()
			var before model.JobID
			if jobs, err := d.e.store.Pending(d.ctx); err == nil {
				for _, j := range jobs {
					if j.EntryID == id {
						before = j.ID
						break
					}
				}
			}
			var err error
			if observeOnly {
				err = d.observePass(workCtx, id)
			} else if candidate != nil {
				proofCtx, cancel := context.WithTimeout(workCtx, d.e.opt.BackgroundTimeout)
				accepted, adoptErr := d.e.adoptConfirmedRule(proofCtx, *candidate)
				cancel()
				err = adoptErr
				if err == nil && accepted {
					err = d.pass(workCtx, id, cutoff)
				}
			} else {
				err = d.pass(workCtx, id, cutoff)
			}
			d.results <- dispatchResult{observeOnly: observeOnly, recovery: recovery, id: id, cutoff: cutoff, epoch: epoch, err: err, before: before}
		}()
	}
	if d.metadataWanted && !d.metadataActive {
		d.metadataWanted = false
		d.metadataActive = true
		d.wg.Add(1)
		go func() {
			defer d.wg.Done()
			ctx, cancel := context.WithTimeout(d.ctx, d.e.opt.BackgroundTimeout)
			defer cancel()
			err := d.e.syncNamespace(ctx)
			if ctx.Err() == nil && d.e.deps.RefreshDirectories != nil {
				err = errors.Join(err, d.e.deps.RefreshDirectories(ctx))
			}
			d.results <- dispatchResult{metadata: true, err: err}
		}()
	}
}
func (d *backgroundDispatcher) pass(ctx context.Context, id model.EntryID, cutoff uint64) error {
	en, err := d.e.store.Entry(ctx, id)
	if err != nil {
		return err
	}
	budget := d.e.opt.BackgroundTimeout
	if en.Kind == model.KindFile {
		budget = d.e.opt.TransferTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	ctx = context.WithValue(ctx, quantumKey{}, dispatchQuantum{d.e.opt.SliceOperations, d.e.opt.SliceDuration})
	err = d.e.syncEntry(ctx, id, &cutoff, true)
	if ctx.Err() == nil && d.e.deps.OnConflict != nil {
		conflicts, listErr := d.e.store.Conflicts(ctx)
		if listErr == nil {
			for _, c := range conflicts {
				if c.EntryID == id {
					_ = d.e.deps.OnConflict(ctx, c)
				}
			}
		}
	}
	return err
}
