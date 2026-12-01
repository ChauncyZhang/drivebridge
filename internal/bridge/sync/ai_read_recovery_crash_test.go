package syncer

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/cloud"
	"github.com/rclone/rclone/internal/bridge/config"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/store"
)

type aiReadCrashFixture struct {
	Scope    store.Scope
	Request  model.AIRecoveryRequest
	XML      string
	Revision int
	File     []byte
	Binary   bool
}

type aiReadCrashSource struct {
	*fixtureCloud
	crashOnClose bool
	reads        int
}

type aiReadCrashCloser struct{ io.ReadCloser }

func (r aiReadCrashCloser) Close() error { os.Exit(directoryRecoveryCrashExit); return nil }

func (s *aiReadCrashSource) FetchDoc(ctx context.Context, token, revision string) (cloud.Document, error) {
	s.reads++
	return s.fixtureCloud.FetchDoc(ctx, token, revision)
}

func (s *aiReadCrashSource) ObserveFile(ctx context.Context, token string) (ObservedFile, error) {
	s.reads++
	o, err := s.fixtureCloud.ObserveFile(ctx, token)
	if s.crashOnClose && err == nil {
		o.Reader = aiReadCrashCloser{o.Reader}
	}
	return o, err
}

func TestAIReadRecoveryCrashHelper(t *testing.T) {
	root := os.Getenv("DRIVEBRIDGE_READ_CRASH_ROOT")
	if root == "" {
		t.Skip("controlled subprocess fixture only")
	}
	raw, err := os.ReadFile(filepath.Join(root, "controlled-read-recovery.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fixture aiReadCrashFixture
	if err = json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.BindScope(bg, fixture.Scope); err != nil {
		t.Fatal(err)
	}
	settings := directoryRecoverySettings(fixture.Scope.MountID)
	source := &aiReadCrashSource{fixtureCloud: &fixtureCloud{xml: fixture.XML, revision: fixture.Revision, file: fixture.File}, crashOnClose: fixture.Binary && os.Getenv("DRIVEBRIDGE_READ_CRASH_PHASE") == "after_read"}
	e, err := New(Dependencies{Store: s, Source: source, Publisher: PublisherFunc(func(context.Context, model.PublishCandidate) error { return nil }), AISettings: func(context.Context) (config.AISettings, error) { return settings, nil }, AIAdmission: func(ctx context.Context, admit func() error) error {
		if err := admit(); err != nil {
			return err
		}
		// A doc/markdown read is already complete in the fresh capture. A binary
		// read happens after admission; before_read exits before that source call.
		if !fixture.Binary || os.Getenv("DRIVEBRIDGE_READ_CRASH_PHASE") == "before_read" {
			os.Exit(directoryRecoveryCrashExit)
		}
		return nil
	}}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = e.ExecuteAIRecovery(bg, fixture.Request); err != nil {
		t.Fatal(err)
	}
	t.Fatal("controlled crash checkpoint not reached")
}

func TestAIReadRecoveryCrashKeepsOriginalObservationAndContinuation(t *testing.T) {
	for _, kind := range []string{"document", "markdown", "binary"} {
		for _, scenario := range []string{"after_read", "after_read_ai_off", "after_read_canceled", "after_read_new_save", "before_read", "before_read_ai_off", "before_read_canceled", "before_read_new_save", "before_read_wrong_identity", "before_read_cooldown", "before_read_manager_canceled", "before_read_policy_changed"} {
			if kind != "binary" && strings.HasPrefix(scenario, "before_read") {
				continue
			}
			t.Run(kind+"/"+scenario, func(t *testing.T) {
				entryKind := model.KindFile
				if kind == "document" {
					entryKind = model.KindDocx
				}
				s, e, base, en := setup(t, entryKind)
				if kind == "binary" {
					var err error
					en, err = s.ObserveEntry(bg, store.Observation{Remote: "controlled.bin", Kind: model.KindFile, Token: "controlled-binary"})
					if err != nil {
						t.Fatal(err)
					}
					sn, err := e.observeFile(bg, en.Token)
					if err != nil {
						t.Fatal(err)
					}
					en, err = s.AdoptFileSnapshot(bg, en.ID, en.Generation, sn.ID)
					if err != nil {
						t.Fatal(err)
					}
				}
				_, job, err := s.Stage(bg, en.ID, nil, strings.NewReader("alpha desired\n\nbeta two\n"))
				if err != nil {
					t.Fatal(err)
				}
				if _, _, err = s.Prepare(bg, job.ID); err != nil {
					t.Fatal(err)
				}
				if err = s.PauseJob(bg, job.ID, model.StatusBlocked, "permission_denied"); err != nil {
					t.Fatal(err)
				}
				settings := directoryRecoverySettings(en.MountID)
				e.deps.AISettings = func(context.Context) (config.AISettings, error) { return settings, nil }
				capture, err := e.CaptureAI(bg, model.AITarget{MountID: en.MountID, EntryID: en.ID, JobID: job.ID})
				if err != nil {
					t.Fatal(err)
				}
				r := model.AIRecoveryRequest{ActionID: uuid.NewString(), Expected: capture.Expected, FailureCause: capture.Failure.Cause, Action: model.AIRecoveryAction{DescriptorID: "refresh_metadata", DescriptorVersion: 1, Arguments: model.AIActionArgs{EntryID: en.ID}}}
				if kind == "document" {
					r.Action.DescriptorID = "refresh_document"
				}
				r.ActionHash = ai.RecoveryHash(r)
				scope, err := s.Scope(bg)
				if err != nil {
					t.Fatal(err)
				}
				raw, err := json.Marshal(aiReadCrashFixture{Scope: scope, Request: r, XML: base.xml, Revision: base.revision, File: base.file, Binary: kind == "binary"})
				if err != nil {
					t.Fatal(err)
				}
				if err = os.WriteFile(filepath.Join(base.directory, "controlled-read-recovery.json"), raw, 0600); err != nil {
					t.Fatal(err)
				}
				if err = s.Close(); err != nil {
					t.Fatal(err)
				}
				phase := "after_read"
				if strings.HasPrefix(scenario, "before_read") {
					phase = "before_read"
				}
				cmd := exec.Command(os.Args[0], "-test.run=^TestAIReadRecoveryCrashHelper$")
				cmd.Env = append(os.Environ(), "DRIVEBRIDGE_READ_CRASH_ROOT="+base.directory, "DRIVEBRIDGE_READ_CRASH_PHASE="+phase)
				output, err := cmd.CombinedOutput()
				var exited *exec.ExitError
				if !errors.As(err, &exited) || exited.ExitCode() != directoryRecoveryCrashExit {
					t.Fatalf("child did not reach intended durable crash boundary: %v %s", err, output)
				}
				reopened, err := store.Open(base.directory)
				if err != nil {
					t.Fatal(err)
				}
				defer reopened.Close()
				if err = reopened.BindScope(bg, scope); err != nil {
					t.Fatal(err)
				}
				e.store, e.deps.Store = reopened, reopened
				source := &aiReadCrashSource{fixtureCloud: base}
				e.source = phasedSource{source}
				if strings.HasSuffix(scenario, "ai_off") {
					settings.Mode, settings.PolicyRevision = "off", 2
				}
				if scenario == "after_read_canceled" || scenario == "before_read_canceled" {
					if err = reopened.CancelAIRequest(bg, r.ActionID); err != nil {
						t.Fatal(err)
					}
				}
				if strings.HasSuffix(scenario, "new_save") {
					if _, _, err = reopened.Stage(bg, en.ID, nil, strings.NewReader("new human version\n")); err != nil {
						t.Fatal(err)
					}
				}
				if strings.HasSuffix(scenario, "wrong_identity") {
					e.deps.CheckIdentity = func(context.Context) error { return model.ErrIdentityChanged }
				}
				if scenario == "before_read_cooldown" {
					if err = reopened.RecordJobOnlineFailure(bg, job.ID, model.OnlineFailure{SchemaVersion: 1, ID: uuid.NewString(), Cause: "rate_limited", Outcome: "not_dispatched", At: time.Now().UTC(), RetryAfterSeconds: 600}); err != nil {
						t.Fatal(err)
					}
				}
				if scenario == "before_read_manager_canceled" {
					e.deps.AIRequestAllowed = func(context.Context, string) error { return model.ErrVersionChanged }
				}
				if scenario == "before_read_policy_changed" {
					settings.PolicyRevision++
				}
				proof, err := e.AIRecoveryReceipt(bg, r.ActionID)
				receiptReads := source.reads
				complete := phase == "after_read" || scenario == "before_read"
				if complete {
					if err != nil || !ai.RecoveryReceiptMatches(r, proof) {
						t.Fatal("original completed read still requires manual intervention", err)
					}
					if scenario == "after_read" || scenario == "before_read" {
						progress, err := e.AIRecoveryProgress(bg, r.Expected)
						if err != nil || progress.Done || progress.Capture == nil {
							t.Fatal("read receipt falsely completed blocked original job", progress, err)
						}
					}
				} else if err == nil {
					t.Fatal("unobserved read was invented after disable/cancel/input/identity change")
				}
				wantReads := 0
				if scenario == "before_read" {
					wantReads = 1
				}
				if receiptReads != wantReads {
					t.Fatal("receipt repeated an already completed read or read after revocation", receiptReads, wantReads)
				}
				if base.writes != 0 {
					t.Fatal("readonly recovery dispatched a mutation", base.writes)
				}
				intent, err := reopened.AIRecoveryIntent(bg, r.ActionID)
				if err != nil || intent != r {
					t.Fatal("crash replaced original action request", err)
				}
			})
		}
	}
}
