package web

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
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

func TestGetAndPutArtifactFile(t *testing.T) {
	srv, jobID := setupWebTest(t, "index.html")
	h := srv.Handler()

	// Cross-tenant access must return 404.
	crossReq := httptest.NewRequest(http.MethodGet, "/api/jobs/"+jobID+"/files/index.html", nil)
	crossReq.Header.Set("X-API-Key", "af_pro_key_002")
	crossRec := httptest.NewRecorder()
	h.ServeHTTP(crossRec, crossReq)
	if crossRec.Code != http.StatusNotFound {
		t.Fatalf("cross-tenant GET status = %d, want 404", crossRec.Code)
	}

	// Path traversal must return 400.
	travReq := httptest.NewRequest(http.MethodGet, "/api/jobs/"+jobID+"/files/..%5Ctenants.json", nil)
	travReq.Header.Set("X-API-Key", "af_demo_key_001")
	travRec := httptest.NewRecorder()
	h.ServeHTTP(travRec, travReq)
	if travRec.Code != http.StatusBadRequest {
		t.Fatalf("traversal GET status = %d, want 400", travRec.Code)
	}

	// Initial GET returns stub content ("hello").
	getReq := httptest.NewRequest(http.MethodGet, "/api/jobs/"+jobID+"/files/index.html", nil)
	getReq.Header.Set("X-API-Key", "af_demo_key_001")
	getRec := httptest.NewRecorder()
	h.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET status = %d, want 200 (body=%s)", getRec.Code, getRec.Body.String())
	}
	var got struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal(getRec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode GET: %v", err)
	}
	if got.Path != "index.html" || got.Content != "hello" {
		t.Fatalf("GET = %+v, want path=index.html content=hello", got)
	}

	// PUT updates file on disk.
	body, _ := json.Marshal(map[string]string{"content": "<h1>edited</h1>"})
	putReq := httptest.NewRequest(http.MethodPut, "/api/jobs/"+jobID+"/files/index.html", bytes.NewReader(body))
	putReq.Header.Set("X-API-Key", "af_demo_key_001")
	putRec := httptest.NewRecorder()
	h.ServeHTTP(putRec, putReq)
	if putRec.Code != http.StatusOK {
		t.Fatalf("PUT status = %d, want 200 (body=%s)", putRec.Code, putRec.Body.String())
	}

	// Preview serves updated content.
	prevReq := httptest.NewRequest(http.MethodGet, "/jobs/"+jobID+"/preview/index.html", nil)
	prevReq.Header.Set("X-API-Key", "af_demo_key_001")
	prevRec := httptest.NewRecorder()
	h.ServeHTTP(prevRec, prevReq)
	if prevRec.Code != http.StatusOK || prevRec.Body.String() != "<h1>edited</h1>" {
		t.Fatalf("preview = %d %q, want 200 <h1>edited</h1>", prevRec.Code, prevRec.Body.String())
	}
	if csp := prevRec.Header().Get("Content-Security-Policy"); csp != "sandbox allow-scripts" {
		t.Fatalf("preview CSP = %q, want sandbox allow-scripts", csp)
	}
	if cc := prevRec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("preview Cache-Control = %q, want no-store", cc)
	}

	// Download serves updated content inside tar.gz.
	dlReq := httptest.NewRequest(http.MethodGet, "/jobs/"+jobID+"/download", nil)
	dlReq.Header.Set("X-API-Key", "af_demo_key_001")
	dlRec := httptest.NewRecorder()
	h.ServeHTTP(dlRec, dlReq)
	if dlRec.Code != http.StatusOK {
		t.Fatalf("download status = %d, want 200", dlRec.Code)
	}
	gz, err := gzip.NewReader(dlRec.Body)
	if err != nil {
		t.Fatalf("gzip: %v", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	hdr, err := tr.Next()
	if err != nil {
		t.Fatalf("tar.Next: %v", err)
	}
	content, _ := io.ReadAll(tr)
	if hdr.Name != "index.html" || string(content) != "<h1>edited</h1>" {
		t.Fatalf("downloaded %q = %q, want index.html=<h1>edited</h1>", hdr.Name, string(content))
	}
}

func TestCreateFollowUpJob(t *testing.T) {
	srv, parentID := setupWebTest(t, "index.html")
	h := srv.Handler()

	payload, _ := json.Marshal(map[string]string{
		"parentJobId": parentID,
		"prompt":      "change title to v2",
	})
	req := httptest.NewRequest(http.MethodPost, "/api/jobs", bytes.NewReader(payload))
	req.Header.Set("X-API-Key", "af_demo_key_001")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("POST follow-up status = %d, want 201 (body=%s)", rec.Code, rec.Body.String())
	}
	var child jobs.Job
	if err := json.Unmarshal(rec.Body.Bytes(), &child); err != nil {
		t.Fatalf("decode child: %v", err)
	}
	if child.ParentJobID != parentID {
		t.Fatalf("child.ParentJobID = %q, want %q", child.ParentJobID, parentID)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		got, ok := srv.jobs.Get(child.ID)
		if ok && got.Status == jobs.StatusCompleted {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("follow-up job %s did not complete", child.ID)
}
