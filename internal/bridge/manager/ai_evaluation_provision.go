package manager

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"time"

	"github.com/rclone/rclone/internal/bridge/ai"
	"github.com/rclone/rclone/internal/bridge/cloud"
	"github.com/rclone/rclone/internal/bridge/markdown"
	"github.com/rclone/rclone/internal/bridge/model"
	"github.com/rclone/rclone/internal/bridge/platform"
	"github.com/rclone/rclone/lib/larkcli"
)

type evaluationProvisionIPCRequest struct {
	SourceCommit   string                      `json:"source_commit"`
	AccountSHA256  string                      `json:"account_sha256"`
	ManifestSHA256 string                      `json:"manifest_sha256"`
	Run            AIEvaluationFilePreparation `json:"run"`
	Base           string                      `json:"base"`
	Kind           model.Kind                  `json:"kind,omitempty"`
}

type AIEvaluationProvisionedBase struct {
	File         model.FileIdentity             `json:"file,omitzero"`
	Document     model.AIEvaluationDocumentRead `json:"document,omitzero"`
	ObjectSHA256 string                         `json:"object_sha256"`
	ParentSHA256 string                         `json:"parent_sha256"`
}

func (b AIEvaluationProvisionedBase) ContentObservation() (model.AIEvaluationContentObservation, bool) {
	return model.AIEvaluationObservedContent(b.File, b.Document)
}

type evaluationProvisionResult struct {
	State string                       `json:"state"`
	Proof *AIEvaluationProvisionedBase `json:"proof,omitempty"`
}

type AIEvaluationFixtureProvision struct {
	Run           AIEvaluationFilePreparation     `json:"run"`
	State         string                          `json:"state"`
	Base          *AIEvaluationProvisionedBase    `json:"base,omitempty"`
	MountBaseline *model.AIEvaluationFileBaseline `json:"mount_baseline,omitempty"`
}

func (m *Manager) provisionAIEvaluationFile(ctx context.Context, options AIEvaluationResumeOptions, manifest ai.AutonomyManifest,
	account mountSpec, run AIEvaluationFilePreparation, j *aiEvaluationJournal) (string, error) {
	if !validID(run.ExecutionID) || !eligibleAIEvaluationSlot(manifest, run.Slot) {
		return "", ErrConfig
	}
	if j.Preparation != nil || j.Provision != nil && j.Provision.Run != run {
		return "", ErrPending
	}
	if j.Provision != nil && j.Provision.Base != nil {
		if j.Provision.MountBaseline != nil {
			return j.Provision.State, nil
		}
		return m.captureEvaluationMountedBase(ctx, options, account, j)
	}
	values, err := evaluationMountedInputs(manifest, options.ManifestPath, run.Slot.CaseID)
	if err != nil {
		return "", err
	}
	runner, key, err := m.readAIEndpoint(ctx)
	if err != nil {
		return "", err
	}
	var build string
	if err := callEndpoint(ctx, runner, key, "/evaluation-build", nil, &build); err != nil {
		return "", err
	}
	if build != options.SourceCommit {
		return "", ErrInstanceChanged
	}
	var budget ai.BudgetUsage
	if err := callEndpoint(ctx, runner, key, "/budget-usage", nil, &budget); err != nil {
		return "budget_unavailable", nil
	}
	if !validEvaluationBudget(budget, j.Budget, time.Now()) {
		return "", ErrInstanceChanged
	}
	j.Budget = &budget
	if budget.Remaining == 0 {
		return "waiting_daily_budget", atomicJSON(options.JournalPath, j)
	}
	if j.Provision == nil {
		j.Provision = &AIEvaluationFixtureProvision{Run: run, State: "awaiting_fixture_provision"}
		if err := atomicJSON(options.JournalPath, j); err != nil {
			return "", err
		}
	}
	in := evaluationProvisionIPCRequest{SourceCommit: build, AccountSHA256: j.Header.AccountSHA256,
		ManifestSHA256: j.Header.ManifestSHA256, Run: run, Base: *values.Base}
	if values.Kind == string(model.KindDocx) {
		in.Kind = model.KindDocx
	}
	var out evaluationProvisionResult
	if err := m.call(ctx, account.Mount.ID, "/ai/evaluation-provision", in, &out); err != nil {
		return "", err
	}
	if !validEvaluationProvisionResult(out, digestEvaluationBytes([]byte(in.Base))) ||
		out.Proof != nil && ((out.Proof.Document != (model.AIEvaluationDocumentRead{})) != (in.Kind == model.KindDocx)) {
		return "", ErrInstanceChanged
	}
	j.Provision.State, j.Provision.Base = out.State, out.Proof
	return out.State, atomicJSON(options.JournalPath, j)
}

type evaluationProvisionSource interface {
	List(context.Context, string) ([]larkcli.DriveItem, error)
	CreateFolder(context.Context, string, string) (string, error)
	UploadFile(context.Context, string, string, string, io.Reader) (larkcli.UploadResult, error)
}

type evaluationProvisionObserve func(context.Context, string, string, string, string) (model.FileIdentity, error)

type evaluationDocumentSource interface {
	evaluationProvisionSource
	CreateDoc(context.Context, string, string, []byte) (cloud.Document, error)
}

type evaluationResourceProvision struct {
	name, kind string
	create     func(context.Context, string) (string, error)
	read       func(context.Context, string, string, string, string) (AIEvaluationProvisionedBase, error)
}

var errEvaluationUploadBusy = errors.New("foreground upload queue is active")

// Sample again after the credential lock is acquired and upload bytes are
// prepared. The early queue check can become stale before the CLI starts.
func evaluationProviderMutationContext(ctx context.Context, idle func(context.Context) (bool, error)) context.Context {
	return larkcli.WithCommandLaunchAdmission(ctx, func(ctx context.Context, start func() error) error {
		ready, err := idle(ctx)
		if err != nil {
			return err
		}
		if !ready {
			return errEvaluationUploadBusy
		}
		return start()
	})
}

type evaluationProviderJournal struct {
	RequestSHA256 string                       `json:"request_sha256"`
	FolderSent    bool                         `json:"folder_sent"`
	FolderToken   string                       `json:"folder_token,omitempty"`
	UploadSent    bool                         `json:"upload_sent"`
	FileToken     string                       `json:"file_token,omitempty"`
	Proof         *AIEvaluationProvisionedBase `json:"proof,omitempty"`
	Remote        *evaluationProviderRemote    `json:"remote,omitempty"`
}

func provisionAIEvaluationBase(ctx context.Context, path string, req evaluationProvisionIPCRequest, source evaluationProvisionSource,
	observe evaluationProvisionObserve, idle func(context.Context) (bool, error)) (evaluationProvisionResult, error) {
	if req.Kind != "" {
		return evaluationProvisionResult{}, ErrConfig
	}
	return provisionEvaluationResource(ctx, path, req, source, evaluationResourceProvision{
		name: model.AIEvaluationFileName, kind: "file",
		create: func(ctx context.Context, parent string) (string, error) {
			result, err := source.UploadFile(ctx, parent, "", model.AIEvaluationFileName, strings.NewReader(req.Base))
			return result.FileToken, err
		},
		read: func(ctx context.Context, execution, parent, token, hash string) (AIEvaluationProvisionedBase, error) {
			file, err := observe(ctx, execution, parent, token, hash)
			return AIEvaluationProvisionedBase{File: file}, err
		},
	}, idle)
}

func provisionAIEvaluationDocument(ctx context.Context, path string, req evaluationProvisionIPCRequest, source evaluationDocumentSource,
	observe func(context.Context, string, string, string, string) (model.AIEvaluationDocumentRead, error),
	idle func(context.Context) (bool, error)) (evaluationProvisionResult, error) {
	if req.Kind != model.KindDocx || len(req.Base) > markdown.MaxMarkdownBytes {
		return evaluationProvisionResult{}, ErrConfig
	}
	codec, err := markdown.NewCodec(markdown.StartupRuleBundle())
	if err != nil {
		return evaluationProvisionResult{}, err
	}
	base := []byte(req.Base)
	xml, err := codec.Encode(base)
	if err != nil {
		return evaluationProvisionResult{}, err
	}
	if err := markdown.ValidateCreateXML(xml); err != nil {
		return evaluationProvisionResult{}, err
	}
	view, err := codec.Decode(xml, "evaluation-fixture", markdown.Options{})
	if err != nil || !bytes.Equal(view.Markdown, base) {
		return evaluationProvisionResult{}, model.ErrUnsupportedContent
	}
	return provisionEvaluationResource(ctx, path, req, source, evaluationResourceProvision{
		name: model.AIEvaluationDocumentName, kind: "docx",
		create: func(ctx context.Context, parent string) (string, error) {
			doc, err := source.CreateDoc(ctx, parent, model.AIEvaluationDocumentName, xml)
			return doc.Token, err
		},
		read: func(ctx context.Context, execution, parent, token, hash string) (AIEvaluationProvisionedBase, error) {
			doc, err := observe(ctx, execution, parent, token, hash)
			return AIEvaluationProvisionedBase{Document: doc}, err
		},
	}, idle)
}

func provisionEvaluationResource(ctx context.Context, path string, req evaluationProvisionIPCRequest, source evaluationProvisionSource,
	resource evaluationResourceProvision, idle func(context.Context) (bool, error)) (evaluationProvisionResult, error) {
	dir, err := model.AIEvaluationDirectory(req.Run.ExecutionID)
	if err != nil || len(req.Base) > markdown.MaxMarkdownBytes {
		return evaluationProvisionResult{}, ErrConfig
	}
	lock, err := privateLock(path + ".lock")
	if err != nil {
		return evaluationProvisionResult{}, err
	}
	locked, err := lock.TryLockContext(ctx, 15*time.Millisecond)
	if err != nil || !locked {
		return evaluationProvisionResult{}, errors.Join(ErrPending, err)
	}
	defer lock.Unlock()
	baseSHA := digestEvaluationBytes([]byte(req.Base))
	j, err := readEvaluationProviderJournal(path, evaluationDigest(req), baseSHA)
	if err != nil {
		return evaluationProvisionResult{}, err
	}
	if j.Proof != nil {
		if (j.Proof.Document != (model.AIEvaluationDocumentRead{})) != (req.Kind == model.KindDocx) {
			return evaluationProvisionResult{}, ErrInstanceChanged
		}
		return evaluationProvisionResult{State: "awaiting_fixture_base_mount", Proof: j.Proof}, nil
	}
	if !j.FolderSent {
		present, err := evaluationProviderPlacement(ctx, source, "", dir, "folder", "")
		if err != nil {
			return evaluationProvisionResult{}, err
		}
		if present {
			return evaluationProvisionResult{}, model.ErrIdentityChanged
		}
		ready, err := idle(ctx)
		if err != nil || !ready {
			return evaluationProvisionResult{State: "waiting_upload_queue"}, err
		}
		if err := ctx.Err(); err != nil {
			return evaluationProvisionResult{}, err
		}
		j.FolderSent = true
		if err = atomicJSON(path, j); err != nil {
			return evaluationProvisionResult{}, err
		}
		created, sendErr := source.CreateFolder(evaluationProviderMutationContext(ctx, idle), "", dir)
		j.FolderToken = created
		if created == "" && errors.Is(sendErr, cloud.ErrNotDispatched) {
			j.FolderSent = false
		}
		if err = atomicJSON(path, j); err != nil {
			return evaluationProvisionResult{}, errors.Join(err, sendErr)
		}
		if !j.FolderSent {
			if errors.Is(sendErr, errEvaluationUploadBusy) {
				return evaluationProvisionResult{State: "waiting_upload_queue"}, nil
			}
			return evaluationProvisionResult{}, sendErr
		}
	}
	if j.FolderToken == "" {
		return evaluationProvisionResult{State: "fixture_folder_unconfirmed"}, nil
	}
	folderVisible, err := evaluationProviderPlacement(ctx, source, "", dir, "folder", j.FolderToken)
	if err != nil || !folderVisible {
		return evaluationProvisionResult{State: "awaiting_fixture_folder_readback"}, err
	}
	if !j.UploadSent {
		present, err := evaluationProviderPlacement(ctx, source, j.FolderToken, resource.name, resource.kind, "")
		if err != nil {
			return evaluationProvisionResult{}, err
		}
		if present {
			return evaluationProvisionResult{}, model.ErrIdentityChanged
		}
		ready, err := idle(ctx)
		if err != nil || !ready {
			return evaluationProvisionResult{State: "waiting_upload_queue"}, err
		}
		if err := ctx.Err(); err != nil {
			return evaluationProvisionResult{}, err
		}
		j.UploadSent = true
		if err = atomicJSON(path, j); err != nil {
			return evaluationProvisionResult{}, err
		}
		token, sendErr := resource.create(evaluationProviderMutationContext(ctx, idle), j.FolderToken)
		j.FileToken = token
		if j.FileToken == "" && errors.Is(sendErr, cloud.ErrNotDispatched) {
			j.UploadSent = false
		}
		if err = atomicJSON(path, j); err != nil {
			return evaluationProvisionResult{}, errors.Join(err, sendErr)
		}
		if !j.UploadSent {
			if errors.Is(sendErr, errEvaluationUploadBusy) {
				return evaluationProvisionResult{State: "waiting_upload_queue"}, nil
			}
			return evaluationProvisionResult{}, sendErr
		}
	}
	if j.FileToken == "" {
		if req.Kind == model.KindDocx {
			return evaluationProvisionResult{State: "fixture_document_create_unconfirmed"}, nil
		}
		return evaluationProvisionResult{State: "fixture_base_upload_unconfirmed"}, nil
	}
	proof, err := resource.read(ctx, req.Run.ExecutionID, j.FolderToken, j.FileToken, baseSHA)
	if errors.Is(err, model.ErrUnknownResult) {
		return evaluationProvisionResult{State: "awaiting_fixture_base_readback"}, nil
	}
	if err != nil {
		return evaluationProvisionResult{}, err
	}
	proof.ObjectSHA256, proof.ParentSHA256 = evaluationDigest(j.FileToken), evaluationDigest(j.FolderToken)
	j.Proof = &proof
	if !validEvaluationProvisionedBase(*j.Proof, baseSHA) {
		return evaluationProvisionResult{}, ErrInstanceChanged
	}
	if err := atomicJSON(path, j); err != nil {
		return evaluationProvisionResult{}, err
	}
	return evaluationProvisionResult{State: "awaiting_fixture_base_mount", Proof: j.Proof}, nil
}

func readEvaluationProviderJournal(path, requestSHA, baseSHA string) (evaluationProviderJournal, error) {
	j := evaluationProviderJournal{RequestSHA256: requestSHA}
	stored, err := loadEvaluationProviderJournal(path)
	if os.IsNotExist(err) {
		return j, nil
	}
	if err != nil {
		return j, err
	}
	if stored.RequestSHA256 != requestSHA ||
		stored.FolderToken != "" && !stored.FolderSent || stored.UploadSent && stored.FolderToken == "" ||
		stored.FileToken != "" && !stored.UploadSent || stored.Proof != nil && (stored.FileToken == "" ||
		!validEvaluationProvisionedBase(*stored.Proof, baseSHA) || stored.Proof.ParentSHA256 != evaluationDigest(stored.FolderToken) ||
		stored.Proof.ObjectSHA256 != evaluationDigest(stored.FileToken)) || stored.Remote != nil && !validEvaluationProviderRemote(stored) {
		return j, ErrInstanceChanged
	}
	return stored, nil
}

const evaluationProviderJournalLimit = 8 << 10

func writeEvaluationProviderJournal(path string, j evaluationProviderJournal) error {
	data, err := json.Marshal(j)
	if err != nil {
		return err
	}
	if len(data)+1 > evaluationProviderJournalLimit {
		return model.ErrUnsupportedContent
	}
	return atomicJSON(path, json.RawMessage(data))
}

func loadEvaluationProviderJournal(path string) (j evaluationProviderJournal, err error) {
	if err := platform.CheckNoSymlinks(path); err != nil {
		return j, err
	}
	f, err := os.Open(path)
	if err != nil {
		return j, err
	}
	defer f.Close()
	var stored evaluationProviderJournal
	d := json.NewDecoder(io.LimitReader(f, evaluationProviderJournalLimit))
	d.DisallowUnknownFields()
	if err := d.Decode(&stored); err != nil {
		return j, err
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return j, ErrInstanceChanged
	}
	return stored, nil
}

func evaluationProviderPlacement(ctx context.Context, source evaluationProvisionSource, parent, name, kind, expectedToken string) (bool, error) {
	items, err := source.List(ctx, parent)
	if err != nil {
		return false, err
	}
	var found bool
	for _, item := range items {
		if item.Name != name && (expectedToken == "" || item.Token != expectedToken) {
			continue
		}
		if found || item.Name != name || item.Type != kind || item.Token == "" ||
			expectedToken != "" && item.Token != expectedToken || parent != "" && item.ParentToken != "" && item.ParentToken != parent {
			return false, model.ErrIdentityChanged
		}
		found = true
	}
	return found, nil
}

func validEvaluationProvisionedBase(b AIEvaluationProvisionedBase, baseSHA string) bool {
	content, valid := b.ContentObservation()
	return valid && (baseSHA == "" || content.SHA256 == baseSHA) &&
		evaluationHash(b.ObjectSHA256, 32) && evaluationHash(b.ParentSHA256, 32)
}

func validEvaluationProvisionResult(out evaluationProvisionResult, baseSHA string) bool {
	switch out.State {
	case "awaiting_fixture_base_mount":
		return out.Proof != nil && validEvaluationProvisionedBase(*out.Proof, baseSHA)
	case "waiting_upload_queue", "fixture_folder_unconfirmed", "awaiting_fixture_folder_readback", "fixture_base_upload_unconfirmed",
		"fixture_document_create_unconfirmed", "awaiting_fixture_base_readback":
		return out.Proof == nil
	default:
		return false
	}
}

func validAIEvaluationFixtureProvision(p AIEvaluationFixtureProvision) bool {
	if !validID(p.Run.ExecutionID) {
		return false
	}
	switch p.State {
	case "awaiting_fixture_provision":
		return p.Base == nil && p.MountBaseline == nil
	case "fixture_base_mounted":
		return p.Base != nil && p.MountBaseline != nil && validEvaluationProvisionedBase(*p.Base, "") && validAIEvaluationMountBaseline(*p.Base, *p.MountBaseline)
	default:
		return p.MountBaseline == nil && validEvaluationProvisionResult(evaluationProvisionResult{State: p.State, Proof: p.Base}, "")
	}
}
