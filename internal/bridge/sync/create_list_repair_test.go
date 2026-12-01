package syncer

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/internal/bridge/cloud"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
	"github.com/rclone/rclone/lib/larkcli"
)

func TestCreateListRepairWorkerReconcilesPersistedStepAfterRestart(t *testing.T) {
	const original = `<title id="title">Fixture</title><ol><li id="first" seq="1">Run<pre lang="text"><code>command<br/></code></pre></li><li id="next" seq="2">Next</li></ol>`
	const inserted = `<title id="title">Fixture</title><ol><li id="first" seq="1">Run<pre lang="text"><code>command<br/></code></pre></li></ol><p id="inserted">Lost paragraph</p><ol><li id="next" seq="2">Next</li></ol>`
	const input = "1. Run\n\n   ```text\n   command\n   ```\n\n   Lost paragraph\n1. Next\n"
	for _, tc := range []struct {
		name, latest string
		proved       bool
	}{
		{"already applied", inserted, true},
		{"still missing", original, false},
		{"unrelated concurrent edit", strings.Replace(inserted, "Next</li>", "Edited</li>", 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, engine, remote, _ := setup(t, model.KindDocx)
			ref, err := engine.installStartupAIBundle(bg)
			if err != nil {
				t.Fatal(err)
			}
			entry, err := s.EnsureEntry(bg, "creation-loss.md", model.KindDocx)
			if err != nil {
				t.Fatal(err)
			}
			_, job, err := s.Stage(bg, entry.ID, nil, strings.NewReader(input))
			if err != nil {
				t.Fatal(err)
			}
			if err = s.BindAIJobBundle(bg, job.ID, ref); err != nil {
				t.Fatal(err)
			}
			if _, _, err = s.Prepare(bg, job.ID); err != nil {
				t.Fatal(err)
			}
			if err = s.RecordPlan(bg, job.ID, nil, job.Local); err != nil {
				t.Fatal(err)
			}
			create, err := s.PrepareCreate(bg, job.ID, "root", "creation-loss")
			if err != nil {
				t.Fatal(err)
			}
			create, err = s.BindCreated(bg, create.ID, "created-resource", "17")
			if err != nil {
				t.Fatal(err)
			}
			create, err = s.RecordCreateObservation(bg, create.ID, "content_mismatch",
				createObservationFailure(bg, errCreationContentMismatch, "content_mismatch", engine.now()), true)
			if err != nil {
				t.Fatal(err)
			}
			remote.xml, remote.revision = original, 17
			repairCtx := withAIBundle(bg, ref)
			snapshot, before, err := engine.fetchDoc(repairCtx, create.Token)
			if err != nil {
				t.Fatal(err)
			}
			codec, err := engine.codecForBundle(repairCtx, ref)
			if err != nil {
				t.Fatal(err)
			}
			proof, err := codec.ProveCreateListLoss([]byte(input), before, before)
			if err != nil || len(proof.Insertions) != 1 {
				t.Fatal("missing fixture proof", err)
			}
			desired, err := s.PutBlob(bg, strings.NewReader(string(proof.Desired)))
			if err != nil {
				t.Fatal(err)
			}
			if err = s.SetAIPolicy(bg, 1, true); err != nil {
				t.Fatal(err)
			}
			plan, err := s.BeginCreateListRepair(bg, create, snapshot.ID, desired, 1, 1)
			if err != nil {
				t.Fatal(err)
			}
			step, err := codec.PlanCreateLossInsertion(before, proof.Insertions[0])
			if err != nil {
				t.Fatal(err)
			}
			step, err = engine.bind(step)
			if err != nil {
				t.Fatal(err)
			}
			var payload model.OperationPayload
			if err = json.Unmarshal(step.Payload, &payload); err != nil || payload.CreateListLoss == nil {
				t.Fatal("invalid planned step", err)
			}
			step.Payload, err = json.Marshal(stepPayload{OperationPayload: payload, BeforeSnapshot: snapshot.ID})
			if err != nil {
				t.Fatal(err)
			}
			if err = s.AppendCreateListRepairStep(bg, job.ID, plan, step); err != nil {
				t.Fatal(err)
			}
			if err = s.SetAIPolicy(bg, 2, false); err != nil {
				t.Fatal(err)
			}
			scope, err := s.Scope(bg)
			if err != nil {
				t.Fatal(err)
			}
			if err = s.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := store.Open(remote.directory)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			if err = reopened.BindScope(bg, scope); err != nil {
				t.Fatal(err)
			}
			deps := engine.deps
			deps.Store = reopened
			deps.Publisher = PublisherFunc(func(cctx context.Context, candidate model.PublishCandidate) error {
				_, err := reopened.CommitPublication(cctx, candidate)
				return err
			})
			resumed, err := New(deps, Options{})
			if err != nil {
				t.Fatal(err)
			}
			remote.xml, remote.revision = tc.latest, 18
			err = resumed.SyncEntry(bg, entry.ID)
			if tc.proved && err != nil || !tc.proved && !errors.Is(err, model.ErrUnknownResult) {
				t.Fatal("incorrect restart result", tc.proved, err)
			}
			journal, err := reopened.Journal(bg, job.ID)
			if err != nil || journal.CreateListRepair == nil || len(journal.Operations) != 1 ||
				(journal.CreateListRepair.FinalSnapshot != "") != tc.proved || (len(journal.Results) == 1) != tc.proved {
				t.Fatal("incorrect persisted verification", tc.proved, journal.CreateListRepair, len(journal.Results), err)
			}
			if remote.creates != 0 || remote.writes != 0 {
				t.Fatal("restart attempted a mutation", remote.creates, remote.writes)
			}
		})
	}
}

type listRepairProvider struct {
	*fixtureCloud
	original string
	inserts  []string
	renames  int
	fetchErr bool
	listErr  bool
}

func (p *listRepairProvider) List(ctx context.Context, parent string) ([]larkcli.DriveItem, error) {
	if p.listErr {
		p.listErr = false
		return nil, model.ErrUnknownResult
	}
	return p.fixtureCloud.List(ctx, parent)
}

func (p *listRepairProvider) FetchDoc(ctx context.Context, token, revision string) (cloud.Document, error) {
	if token == "original-resource" && revision == "17" {
		return cloud.Document{Token: token, Revision: revision, XML: []byte(p.original)}, nil
	}
	if p.fetchErr {
		p.fetchErr = false
		return cloud.Document{}, model.ErrUnknownResult
	}
	return p.fixtureCloud.FetchDoc(ctx, token, revision)
}

func (p *listRepairProvider) ApplyDoc(_ context.Context, token, revision string, ops []model.Operation) (cloud.ApplyResult, error) {
	const afterFirst = `</li><li id="next" seq="2">`
	const afterSecond = `</li><li id="tail" seq="3">`
	var payload model.OperationPayload
	if len(ops) != 1 || token != "original-resource" || revision != strconv.Itoa(p.revision) ||
		json.Unmarshal(ops[0].Payload, &payload) != nil || payload.CreateListLoss == nil {
		return cloud.ApplyResult{}, errors.New("unexpected fixture mutation")
	}
	switch len(p.inserts) {
	case 0:
		if ops[0].AfterBlockID != "first" || payload.XML != "<p>Lost one</p>" {
			return cloud.ApplyResult{}, errors.New("first operation did not bind the original paragraph")
		}
		p.xml = strings.Replace(p.xml, afterFirst, `</li></ol><p id="insert1">Lost one</p><ol><li id="next" seq="2">`, 1)
	case 1:
		if ops[0].AfterBlockID != "next" || payload.XML != "<p>Lost two</p>" {
			return cloud.ApplyResult{}, errors.New("second operation did not bind the original paragraph")
		}
		p.xml = strings.Replace(p.xml, afterSecond, `</li></ol><p id="insert2">Lost two</p><ol><li id="tail" seq="3">`, 1)
	default:
		return cloud.ApplyResult{}, errors.New("duplicate repair")
	}
	p.inserts = append(p.inserts, ops[0].AfterBlockID)
	p.revision++
	if len(p.inserts) == 1 {
		p.fetchErr = true
		return cloud.ApplyResult{}, model.ErrUnknownResult
	}
	return cloud.ApplyResult{Revision: strconv.Itoa(p.revision)}, nil
}

func (p *listRepairProvider) Rename(ctx context.Context, token string, kind model.Kind, name string) error {
	if token != "original-resource" || kind != model.KindDocx || name != "legacy-doc" || len(p.inserts) != 2 {
		return errors.New("renamed before full paragraph proof")
	}
	p.renames++
	p.xml = strings.Replace(p.xml, `<title id="doc">Fixture</title>`, `<title id="doc">legacy-doc</title>`, 1)
	p.revision++
	if err := p.fixtureCloud.Rename(ctx, token, kind, name); err != nil {
		return err
	}
	p.listErr = true
	return model.ErrUnknownResult
}

func TestCreateListRepairAutomaticallyCompletesOriginalDocument(t *testing.T) {
	const original = `<title id="doc">Fixture</title><ol><li id="first" seq="1">First<pre lang="text"><code>run<br/></code></pre></li><li id="next" seq="2">Second<pre lang="text"><code>pass<br/></code></pre></li><li id="tail" seq="3">Third</li></ol>`
	const input = "1. First\n\n   ```text\n   run\n   ```\n\n   Lost one\n1. Second\n\n   ```text\n   pass\n   ```\n\n   Lost two\n1. Third\n"
	s, engine, remote, scopeEntry := setup(t, model.KindDocx)
	settings := config.DefaultAISettings()
	settings.Mode, settings.PolicyRevision, settings.AllowedMounts = "auto", 7, []model.MountID{scopeEntry.MountID}
	engine.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }
	ref, err := engine.installStartupAIBundle(bg)
	if err != nil {
		t.Fatal(err)
	}
	entry, err := s.EnsureEntry(bg, "legacy-doc.md", model.KindDocx)
	if err != nil {
		t.Fatal(err)
	}
	_, job, err := s.Stage(bg, entry.ID, nil, strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	if err = s.BindAIJobBundle(bg, job.ID, ref); err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.Prepare(bg, job.ID); err != nil {
		t.Fatal(err)
	}
	if err = s.RecordPlan(bg, job.ID, nil, job.Local); err != nil {
		t.Fatal(err)
	}
	bound, err := s.PrepareCreate(bg, job.ID, "root", "legacy-doc")
	if err != nil {
		t.Fatal(err)
	}
	bound, err = s.BindCreated(bg, bound.ID, "original-resource", "17")
	if err != nil {
		t.Fatal(err)
	}
	failure := createObservationFailure(bg, errCreationContentMismatch, "content_mismatch", engine.now().Add(-time.Minute))
	bound, err = s.RecordCreateObservation(bg, bound.ID, "content_mismatch", failure, true)
	if err != nil {
		t.Fatal(err)
	}
	remote.xml, remote.revision = original, 17
	remote.items = []larkcli.DriveItem{{Token: bound.Token, Name: bound.TemporaryName, Type: "docx", ParentToken: "root"}}
	provider := &listRepairProvider{fixtureCloud: remote, original: original}
	engine.source, engine.deps.Source = provider, provider
	err = engine.SyncEntry(bg, entry.ID)
	if !errors.Is(err, model.ErrUnknownResult) || len(provider.inserts) != 1 || provider.renames != 0 {
		t.Fatal("first unknown result escaped the original journal", len(provider.inserts), provider.renames, err)
	}
	scope, err := s.Scope(bg)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = store.Open(remote.directory)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err = s.BindScope(bg, scope); err != nil {
		t.Fatal(err)
	}
	deps := engine.deps
	deps.Store = s
	deps.Publisher = PublisherFunc(func(ctx context.Context, candidate model.PublishCandidate) error {
		_, err := s.CommitPublication(ctx, candidate)
		return err
	})
	now := engine.now()
	resumed, err := New(deps, Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	settings.Mode, settings.PolicyRevision = "off", 8
	if err = s.SetAIPolicy(bg, 8, false); err != nil {
		t.Fatal(err)
	}
	if err = resumed.SyncEntry(bg, entry.ID); err != nil {
		t.Fatal(err)
	}
	observed, err := s.Journal(bg, job.ID)
	if err != nil || len(observed.Results) != 1 || len(provider.inserts) != 1 || provider.renames != 0 {
		t.Fatal("disabled policy did not limit recovery to pending readback", len(observed.Results), len(provider.inserts), err)
	}
	settings.Mode, settings.PolicyRevision = "auto", 9
	remote.items[0].ParentToken = "moved-elsewhere"
	if err = resumed.SyncEntry(bg, entry.ID); !errors.Is(err, model.ErrIdentityChanged) || len(provider.inserts) != 1 || provider.renames != 0 {
		t.Fatal("repair wrote after the original document moved", len(provider.inserts), provider.renames, err)
	}
	observed, err = s.Journal(bg, job.ID)
	if err != nil || observed.CreateListRepair == nil || observed.CreateListRepair.Policy != 7 {
		t.Fatal("changed namespace ratified a new policy", observed.CreateListRepair, err)
	}
	remote.items[0].ParentToken = bound.ParentToken
	dispatcher := newBackgroundDispatcher(bg, resumed)
	defer dispatcher.close()
	checkedDrift := false
	renameUnconfirmed := false
	for i := 0; i < 5; i++ {
		now = now.Add(BackgroundSyncInterval + time.Second)
		if err = dispatcher.tick(); err != nil {
			t.Fatal(err)
		}
		timeout := time.NewTimer(15 * time.Second)
		for done := false; !done; {
			select {
			case result := <-dispatcher.results:
				dispatcher.completed(result)
				if !result.metadata && result.id == entry.ID {
					if errors.Is(result.err, model.ErrUnknownResult) && !renameUnconfirmed && provider.renames == 1 {
						renameUnconfirmed = true
						// A policy revocation still permits readback of the old rename.
						settings.Mode, settings.PolicyRevision = "off", 11
						if err = s.SetAIPolicy(bg, 11, false); err != nil {
							t.Fatal(err)
						}
					} else if result.err != nil {
						t.Fatal(result.err)
					}
					done = true
				}
			case <-timeout.C:
				t.Fatal("background repair pass did not finish")
			}
		}
		timeout.Stop()
		got, err := s.Job(bg, job.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.State == model.StatusSynced {
			break
		}
		inProgress, err := s.Journal(bg, job.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !checkedDrift && inProgress.CreateListRepair != nil && inProgress.CreateListRepair.FinalSnapshot != "" {
			correct := remote.xml
			if inProgress.CreateListRepair.Policy != 9 {
				t.Fatal("continued insertion did not bind the new policy")
			}
			settings.PolicyRevision = 10
			remote.xml = strings.Replace(remote.xml, `seq="3">Third`, `seq="4">Third`, 1)
			if err = resumed.SyncEntry(bg, entry.ID); err == nil || provider.renames != 0 {
				t.Fatal("final rename ignored a changed list ordinal", provider.renames, err)
			}
			afterDrift, err := s.Journal(bg, job.ID)
			if err != nil || afterDrift.CreateListRepair == nil || afterDrift.CreateListRepair.Policy != 9 {
				t.Fatal("changed content ratified a new policy", afterDrift.CreateListRepair, err)
			}
			remote.xml = correct
			checkedDrift = true
		}
	}
	journal, err := s.Journal(bg, job.ID)
	if err != nil || journal.Job.State != model.StatusSynced || journal.ConfirmedSnapshot == "" ||
		journal.CreateListRepair == nil || journal.CreateListRepair.FinalSnapshot == "" || journal.CreateListRepair.Policy != 10 ||
		len(journal.Results) != 2 || len(provider.inserts) != 2 || provider.renames != 1 || remote.creates != 0 {
		t.Fatal("original task did not seal, rename and publish independently verified content", journal.Job.State, len(journal.Results), len(provider.inserts), provider.renames, remote.creates, err)
	}
	if !checkedDrift || !renameUnconfirmed || journal.Job.Local != job.Local || remote.items[0].Token != bound.Token || remote.items[0].Name != bound.FinalName {
		t.Fatal("repair changed the original local input or cloud identity")
	}
	synced, err := s.Entry(bg, entry.ID)
	if err != nil {
		t.Fatal(err)
	}
	visible, err := resumed.read(bg, synced.Visible)
	if err != nil || !strings.Contains(string(visible), "Lost one") || !strings.Contains(string(visible), "Lost two") ||
		!strings.Contains(string(visible), "3. Third") {
		t.Fatal("published body lacks the independently verified changes", err)
	}
}
