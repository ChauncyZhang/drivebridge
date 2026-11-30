package syncer

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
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
