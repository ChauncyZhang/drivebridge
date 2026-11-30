package manager

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAIEvaluationMountRejectsPortableWorker(t *testing.T) {
	w := &worker{ready: true, services: &workerServices{runtime: &fakeRuntime{}}}
	w.spec.Remote.AccountRoot = true
	// Bare platform labels or Ready in worker IPC cannot authenticate a mount.
	r := httptest.NewRequest(http.MethodPost, "/ai/evaluation-mount", strings.NewReader(`{"source_commit":"`+strings.Repeat("a", 40)+`","account_sha256":"`+evaluationAccountSHA256(w.spec)+`"}`))
	_, err := w.dispatch(r)
	require.ErrorIs(t, err, ErrDriver)
}

func TestAIEvaluationNativeVolumeRejectsOrdinaryDirectory(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "fixture.md")
	require.NoError(t, os.WriteFile(path, []byte("ordinary local file"), 0600))
	f, err := os.Open(path)
	require.NoError(t, err)
	defer f.Close()
	_, err = evaluationNativeFileVolume(f, root)
	require.ErrorIs(t, err, ErrDriver)
}
