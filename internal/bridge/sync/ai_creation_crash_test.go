package syncer

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/cloud"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
	"github.com/rclone/rclone/lib/larkcli"
)

type aiCreationCrashFixture struct {
	aiReadCrashFixture
	Items []larkcli.DriveItem
}

type creationReceiptProbe struct {
	*aiNamespaceProofCloud
	reads int
}

func (p *creationReceiptProbe) List(ctx context.Context, parent string) ([]larkcli.DriveItem, error) {
	p.reads++
	return p.aiNamespaceProofCloud.List(ctx, parent)
}

func (p *creationReceiptProbe) FetchDoc(ctx context.Context, token, revision string) (cloud.Document, error) {
	p.reads++
	return p.aiNamespaceProofCloud.FetchDoc(ctx, token, revision)
}

func (p *creationReceiptProbe) ObserveFile(ctx context.Context, token string) (ObservedFile, error) {
	p.reads++
	return p.aiNamespaceProofCloud.ObserveFile(ctx, token)
}

func TestAICreationObservationCrashHelper(t *testing.T) {
	root := os.Getenv("DRIVEBRIDGE_CREATION_OBSERVE_ROOT")
	if root == "" {
		t.Skip("controlled subprocess only")
	}
	raw, err := os.ReadFile(filepath.Join(root, "controlled-creation-observe.json"))
	if err != nil {
		t.Fatal(err)
	}
	var f aiCreationCrashFixture
	if err = json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.BindScope(bg, f.Scope); err != nil {
		t.Fatal(err)
	}
	settings := directoryRecoverySettings(f.Scope.MountID)
	var e *Engine
	e, err = New(Dependencies{Store: s, Source: &fixtureCloud{xml: f.XML, revision: f.Revision, file: f.File, items: f.Items, grants: true}, Publisher: PublisherFunc(func(context.Context, model.PublishCandidate) error { return nil }), AISettings: func(context.Context) (config.AISettings, error) { return settings, nil }, AIAdmission: func(ctx context.Context, admit func() error) error {
		if err := admit(); err != nil {
			return err
		}
		if os.Getenv("DRIVEBRIDGE_CREATION_OBSERVE_PHASE") != "before_read" {
			en, err := s.Entry(ctx, f.Request.Expected.Target.EntryID)
			if err != nil {
				return err
			}
			if _, err = e.observeAIPending(ctx, en, f.Request.Expected.Target.JobID, f.Request.ActionID); err != nil {
				return err
			}
		}
		os.Exit(directoryRecoveryCrashExit)
		return nil
	}}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = e.ExecuteAIRecovery(bg, f.Request); err != nil {
		t.Fatal(err)
	}
	t.Fatal("creation observation crash checkpoint not reached")
}

func TestAICreationObservationCommitsOriginalReceiptBeforeCrashWithoutOwnership(t *testing.T) {
	for _, kind := range []model.Kind{model.KindFile, model.KindDocx} {
		for _, scenario := range []string{"after_read", "before_read", "ai_off", "canceled", "new_save", "content_changed_after_read"} {
			t.Run(string(kind)+"/"+scenario, func(t *testing.T) {
				var s *store.Store
				var e *Engine
				var source *fixtureCloud
				var en model.Entry
				var job model.Job
				if kind == model.KindFile {
					s, e, source, en, job, _ = unknownCreateFixture(t)
				} else {
					s, e, source, _ = setup(t, model.KindDocx)
					var err error
					en, err = s.EnsureEntry(bg, "controlled-new.md", model.KindDocx)
					if err != nil {
						t.Fatal(err)
					}
					en = stageContent(t, s, en, "alpha created\n\nbeta created\n")
					source.loseResponse = true
					if err = e.SyncEntry(bg, en.ID); !errors.Is(err, model.ErrUnknownResult) {
						t.Fatal("original creation did not lose response", err)
					}
					jobs, err := s.Pending(bg)
					if err != nil {
						t.Fatal(err)
					}
					for _, candidate := range jobs {
						if candidate.EntryID == en.ID {
							job = candidate
						}
					}
				}
				settings := directoryRecoverySettings(en.MountID)
				e.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }
				capture, err := e.CaptureAI(bg, model.AITarget{MountID: en.MountID, EntryID: en.ID, JobID: job.ID})
				if err != nil {
					t.Fatal(err)
				}
				r := model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: capture.Expected, FailureCause: capture.Failure.Cause, Action: model.AIRecoveryAction{DescriptorID: "observe_pending_operation", DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: en.ID}}}
				r.ActionHash = ai.RecoveryHash(r)
				scope, err := s.Scope(bg)
				if err != nil {
					t.Fatal(err)
				}
				fixture := aiCreationCrashFixture{aiReadCrashFixture: aiReadCrashFixture{Scope: scope, Request: r, XML: source.xml, Revision: source.revision, File: source.file}, Items: source.items}
				raw, _ := json.Marshal(fixture)
				if err = os.WriteFile(filepath.Join(source.directory, "controlled-creation-observe.json"), raw, 0600); err != nil {
					t.Fatal(err)
				}
				if err = s.Close(); err != nil {
					t.Fatal(err)
				}
				cmd := exec.Command(os.Args[0], "-test.run=^TestAICreationObservationCrashHelper$")
				cmd.Env = append(os.Environ(), "DRIVEBRIDGE_CREATION_OBSERVE_ROOT="+source.directory, "DRIVEBRIDGE_CREATION_OBSERVE_PHASE="+scenario)
				output, err := cmd.CombinedOutput()
				var exited *exec.ExitError
				if !errors.As(err, &exited) || exited.ExitCode() != directoryRecoveryCrashExit {
					t.Fatalf("wrong creation crash: %v %s", err, output)
				}
				s, err = store.Open(source.directory)
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				if err = s.BindScope(bg, scope); err != nil {
					t.Fatal(err)
				}
				e.store, e.deps.Store = s, s
				e.publisher = PublisherFunc(func(ctx context.Context, c model.PublishCandidate) error {
					_, err := s.CommitPublication(ctx, c)
					return err
				})
				probe := &creationReceiptProbe{aiNamespaceProofCloud: &aiNamespaceProofCloud{namespaceRecoveryCloud: &namespaceRecoveryCloud{fixtureCloud: source}}}
				e.source = phasedSource{probe}
				switch scenario {
				case "ai_off":
					settings.Mode = "off"
				case "canceled":
					if err = s.CancelAIRequest(bg, r.ActionID); err != nil {
						t.Fatal(err)
					}
				case "new_save":
					if _, _, err = s.Stage(bg, en.ID, nil, strings.NewReader("new human version")); err != nil {
						t.Fatal(err)
					}
				case "content_changed_after_read":
					source.file = []byte("changed after verified read")
					source.xml = `<title id="doc">Changed</title><p id="different">changed</p>`
					source.revision++
				}
				proof, err := e.AIRecoveryReceipt(bg, r.ActionID)
				if probe.reads != 0 || probe.renames != 0 || source.writes+source.creates != 1 {
					t.Fatal("receipt lookup performed a source operation", probe.reads, probe.renames, source.writes, source.creates)
				}
				if scenario == "before_read" {
					if err == nil {
						t.Fatal("unobserved creation invented receipt")
					}
					return
				}
				if err != nil || !ai.RecoveryReceiptMatches(r, proof) {
					t.Fatal("verified creation observation lost original receipt", err)
				}
				current, err := s.Entry(bg, en.ID)
				if err != nil || current.Token != "" || current.Status == model.StatusSynced || probe.renames != 0 || source.writes+source.creates != 1 {
					t.Fatal("observation acquired ownership, completed job or recreated resource", err)
				}
				if scenario != "after_read" {
					return
				}
				progress, err := e.AIRecoveryProgress(bg, r.Expected)
				if err != nil || progress.Done || progress.NextAction != "resume_dependency" || progress.Capture == nil {
					t.Fatal("original creation cannot continue", progress, err)
				}
				resume := model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: progress.Capture.Expected, FailureCause: progress.Capture.Failure.Cause, Action: model.AIRecoveryAction{DescriptorID: progress.NextAction, DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: en.ID}}}
				resume.ActionHash = ai.RecoveryHash(resume)
				if _, err = e.ExecuteAIRecovery(bg, resume); err != nil {
					t.Fatal(err)
				}
				if err = e.SyncEntry(bg, en.ID); err != nil {
					t.Fatal(err)
				}
				final, err := e.AIRecoveryReceipt(bg, resume.ActionID)
				if err != nil || !ai.RecoveryReceiptMatches(resume, final) || source.writes+source.creates != 1 || probe.renames != 1 {
					t.Fatal("original creation did not finish once", err, source.writes, source.creates, probe.renames)
				}
			})
		}
	}
}
