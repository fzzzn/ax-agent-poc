package web

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fzzzn/ax-agent-poc/internal/auth"
	"github.com/fzzzn/ax-agent-poc/internal/axclient"
	"github.com/fzzzn/ax-agent-poc/internal/jobs"
)

type stubRunner struct {
	artifact string
}

func (r *stubRunner) RunTask(ctx context.Context, spec axclient.TaskSpec) error { return nil }
func (r *stubRunner) CheckDone(ctx context.Context, atespace, name string) (bool, int, error) {
	return true, 0, nil
}
func (r *stubRunner) ReadLogs(ctx context.Context, atespace, name string) ([]string, error) {
	return []string{"ok"}, nil
}
func (r *stubRunner) ExportArtifacts(ctx context.Context, atespace, name, destDir string) ([]string, error) {
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return nil, err
	}
	if r.artifact == "" {
		return nil, nil
	}
	dst := filepath.Join(destDir, r.artifact)
	if err := os.WriteFile(dst, []byte("hello"), 0o644); err != nil {
		return nil, err
	}
	return []string{r.artifact}, nil
}
func (r *stubRunner) DeleteTask(ctx context.Context, atespace, name string) error { return nil }

func setupWebTest(t *testing.T, artifact string) (*Server, string) {
	t.Helper()
	dir := t.TempDir()
	tenants, err := auth.Open(dir)
	if err != nil {
		t.Fatalf("auth.Open: %v", err)
	}
	mgr, err := jobs.New(jobs.Config{
		DataDir:       dir,
		MaxConcurrent: 1,
		Timeout:       5 * time.Second,
		PollInterval:  5 * time.Millisecond,
		Workspace:     "omp-9router",
		Gateway:       "nine-router",
		Model:         "test-model",
		Runner:        &stubRunner{artifact: artifact},
		Credits:       tenants,
	})
	if err != nil {
		t.Fatalf("jobs.New: %v", err)
	}
	t.Cleanup(mgr.Close)

	job, err := mgr.Submit("af_demo_key_001", "demo", "default", "landing-page", "make a page", "")
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		got, ok := mgr.Get(job.ID)
		if ok && got.Status == jobs.StatusCompleted {
			return New(tenants, mgr, dir), job.ID
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("job %s did not complete", job.ID)
	return nil, ""
}

func TestDownloadEmptyArtifactsReturns404(t *testing.T) {
	srv, jobID := setupWebTest(t, "")
	req := httptest.NewRequest(http.MethodGet, "/jobs/"+jobID+"/download", nil)
	req.Header.Set("X-API-Key", "af_demo_key_001")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (body=%s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "no exported files") {
		t.Fatalf("body = %q, want error mentioning no exported files", rec.Body.String())
	}
}

func TestDownloadReturnsTarGzWhenFilesExist(t *testing.T) {
	srv, jobID := setupWebTest(t, "index.html")
	req := httptest.NewRequest(http.MethodGet, "/jobs/"+jobID+"/download", nil)
	req.Header.Set("X-API-Key", "af_demo_key_001")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/gzip" {
		t.Fatalf("Content-Type = %q, want application/gzip", ct)
	}
	gz, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	var names []string
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("tar.Next: %v", err)
		}
		names = append(names, hdr.Name)
	}
	if len(names) != 1 || names[0] != "index.html" {
		t.Fatalf("archive entries = %v, want [index.html]", names)
	}
}
