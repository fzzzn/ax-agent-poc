// Package web exposes the AgentForge HTTP API, SSE stream, and static frontend.
package web

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/fzzzn/ax-agent-poc/internal/auth"
	"github.com/fzzzn/ax-agent-poc/internal/jobs"
)

//go:embed static/*
var staticFiles embed.FS

// Server wires tenants, jobs, and artifact storage into HTTP handlers.
type Server struct {
	tenants  *auth.Store
	jobs     *jobs.Manager
	dataDir  string
	staticFS fs.FS
}

// New builds the HTTP layer. Concurrency is read from the job manager.
func New(tenants *auth.Store, mgr *jobs.Manager, dataDir string) *Server {
	sub, err := fs.Sub(staticFiles, "static")
	if err != nil {
		panic("web: embedded static files: " + err.Error())
	}
	return &Server{tenants: tenants, jobs: mgr, dataDir: dataDir, staticFS: sub}
}

// Handler returns the root mux.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.handleIndex)
	mux.Handle("GET /static/{path...}", http.StripPrefix("/static/", http.FileServerFS(s.staticFS)))
	mux.HandleFunc("GET /healthz", s.handleHealth)
	mux.HandleFunc("GET /api/me", s.withTenant(s.handleMe))
	mux.HandleFunc("GET /api/templates", s.withTenant(s.handleTemplates))
	mux.HandleFunc("GET /api/jobs", s.withTenant(s.handleListJobs))
	mux.HandleFunc("POST /api/jobs", s.withTenant(s.handleCreateJob))
	mux.HandleFunc("GET /api/jobs/{id}", s.withTenant(s.handleGetJob))
	mux.HandleFunc("GET /api/jobs/{id}/events", s.withTenant(s.handleEvents))
	mux.HandleFunc("GET /api/jobs/{id}/files/{filepath...}", s.withTenant(s.handleGetFile))
	mux.HandleFunc("PUT /api/jobs/{id}/files/{filepath...}", s.withTenant(s.handlePutFile))
	mux.HandleFunc("GET /jobs/{id}/preview", s.withTenant(s.handlePreview))
	mux.HandleFunc("GET /jobs/{id}/preview/{filepath...}", s.withTenant(s.handlePreview))
	mux.HandleFunc("GET /jobs/{id}/download", s.withTenant(s.handleDownload))
	return mux
}

type tenantHandler func(http.ResponseWriter, *http.Request, auth.Tenant)

// withTenant authenticates via X-API-Key or the api_key query parameter.
func (s *Server) withTenant(next tenantHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("X-API-Key")
		if key == "" {
			key = r.URL.Query().Get("api_key")
		}
		tenant, ok := s.tenants.GetByKey(key)
		if !ok {
			writeError(w, http.StatusUnauthorized, "invalid or missing api key")
			return
		}
		next(w, r, tenant)
	}
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	raw, err := fs.ReadFile(s.staticFS, "index.html")
	if err != nil {
		writeError(w, http.StatusNotFound, "frontend not found")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(raw)
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request, tenant auth.Tenant) {
	current, ok := s.tenants.GetByKey(tenant.APIKey)
	if !ok {
		writeError(w, http.StatusUnauthorized, "invalid or missing api key")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"tenant":        current.Tenant,
		"apiKey":        current.APIKey,
		"credits":       current.Credits,
		"atespace":      current.Atespace,
		"maxConcurrent": s.jobs.MaxConcurrent(),
	})
}

func (s *Server) handleTemplates(w http.ResponseWriter, r *http.Request, tenant auth.Tenant) {
	writeJSON(w, http.StatusOK, jobs.Templates())
}

func (s *Server) handleListJobs(w http.ResponseWriter, r *http.Request, tenant auth.Tenant) {
	writeJSON(w, http.StatusOK, s.jobs.List(tenant.Tenant))
}

func (s *Server) handleGetJob(w http.ResponseWriter, r *http.Request, tenant auth.Tenant) {
	job, ok := s.ownedJob(tenant, r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusNotFound, "job not found")
		return
	}
	writeJSON(w, http.StatusOK, job)
}

func (s *Server) handleCreateJob(w http.ResponseWriter, r *http.Request, tenant auth.Tenant) {
	var req struct {
		TemplateID  string `json:"templateId"`
		Prompt      string `json:"prompt"`
		RepoURL     string `json:"repoUrl"`
		ParentJobID string `json:"parentJobId"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	req.TemplateID = strings.TrimSpace(req.TemplateID)
	req.Prompt = strings.TrimSpace(req.Prompt)
	req.RepoURL = strings.TrimSpace(req.RepoURL)
	req.ParentJobID = strings.TrimSpace(req.ParentJobID)

	if req.Prompt == "" {
		writeError(w, http.StatusBadRequest, "prompt is required")
		return
	}

	var (
		job *jobs.Job
		err error
	)
	if req.ParentJobID != "" {
		job, err = s.jobs.SubmitFollowUp(tenant.APIKey, tenant.Tenant, tenant.Atespace, req.ParentJobID, req.Prompt)
	} else {
		tpl, ok := jobs.TemplateByID(req.TemplateID)
		if !ok {
			writeError(w, http.StatusBadRequest, "unknown templateId")
			return
		}
		if tpl.ID == "repo-review" && !strings.HasPrefix(req.RepoURL, "https://github.com/") {
			writeError(w, http.StatusBadRequest, "repoUrl must start with https://github.com/")
			return
		}
		if tpl.ID != "repo-review" {
			req.RepoURL = ""
		}
		job, err = s.jobs.Submit(tenant.APIKey, tenant.Tenant, tenant.Atespace, tpl.ID, req.Prompt, req.RepoURL)
	}
	if err != nil {
		switch {
		case errors.Is(err, jobs.ErrParentNotFound):
			writeError(w, http.StatusNotFound, "parent job not found")
		case errors.Is(err, jobs.ErrParentActive):
			writeError(w, http.StatusConflict, "parent job is still running")
		case errors.Is(err, auth.ErrInsufficientCredits):
			writeError(w, http.StatusPaymentRequired, "insufficient credits")
		case errors.Is(err, jobs.ErrUnknownTemplate), errors.Is(err, jobs.ErrInvalidRepoURL):
			writeError(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, jobs.ErrQueueFull):
			writeError(w, http.StatusServiceUnavailable, "job queue is full, retry shortly")
		default:
			writeError(w, http.StatusInternalServerError, "could not create job")
		}
		return
	}
	writeJSON(w, http.StatusCreated, job)
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request, tenant auth.Tenant) {
	id := r.PathValue("id")
	if _, ok := s.ownedJob(tenant, id); !ok {
		writeError(w, http.StatusNotFound, "job not found")
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	last := ""
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		job, ok := s.jobs.Get(id)
		if !ok {
			return
		}
		if raw, err := json.Marshal(job); err == nil {
			snapshot := string(raw)
			if snapshot != last {
				last = snapshot
				fmt.Fprintf(w, "event: update\ndata: %s\n\n", snapshot)
				flusher.Flush()
			}
		}
		if job.Status == jobs.StatusCompleted || job.Status == jobs.StatusFailed {
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Server) handlePreview(w http.ResponseWriter, r *http.Request, tenant auth.Tenant) {
	job, ok := s.ownedJob(tenant, r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusNotFound, "job not found")
		return
	}
	name := r.PathValue("filepath")
	if name == "" {
		name = "index.html"
	}
	root := filepath.Join(s.dataDir, "artifacts", job.ID)
	file, err := safePath(root, name)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid path")
		return
	}
	info, err := os.Lstat(file)
	if err != nil || !info.Mode().IsRegular() {
		writeError(w, http.StatusNotFound, "file not found")
		return
	}
	f, err := os.Open(file)
	if err != nil {
		writeError(w, http.StatusNotFound, "file not found")
		return
	}
	defer f.Close()
	w.Header().Set("Content-Security-Policy", "sandbox allow-scripts")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeContent(w, r, info.Name(), info.ModTime(), f)
}

func (s *Server) handleDownload(w http.ResponseWriter, r *http.Request, tenant auth.Tenant) {
	job, ok := s.ownedJob(tenant, r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusNotFound, "job not found")
		return
	}
	root := filepath.Join(s.dataDir, "artifacts", job.ID)
	if info, err := os.Stat(root); err != nil || !info.IsDir() {
		writeError(w, http.StatusNotFound, "no exported files for this job")
		return
	}

	type archiveEntry struct {
		path string
		info fs.FileInfo
		rel  string
	}
	var entries []archiveEntry
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		entries = append(entries, archiveEntry{
			path: p,
			info: info,
			rel:  filepath.ToSlash(rel),
		})
		return nil
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not read artifacts")
		return
	}
	if len(entries) == 0 {
		writeError(w, http.StatusNotFound, "no exported files for this job")
		return
	}

	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", job.ID+".tar.gz"))

	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	for _, entry := range entries {
		hdr, err := tar.FileInfoHeader(entry.info, "")
		if err != nil {
			fmt.Fprintf(os.Stderr, "web: archive header %s: %v\n", job.ID, err)
			break
		}
		hdr.Name = entry.rel
		if err := tw.WriteHeader(hdr); err != nil {
			fmt.Fprintf(os.Stderr, "web: archive write header %s: %v\n", job.ID, err)
			break
		}
		f, err := os.Open(entry.path)
		if err != nil {
			fmt.Fprintf(os.Stderr, "web: archive open %s: %v\n", job.ID, err)
			break
		}
		_, copyErr := io.Copy(tw, f)
		if closeErr := f.Close(); copyErr == nil {
			copyErr = closeErr
		}
		if copyErr != nil {
			fmt.Fprintf(os.Stderr, "web: archive copy %s: %v\n", job.ID, copyErr)
			break
		}
	}
	_ = tw.Close()
	_ = gz.Close()
}

const maxEditableBytes = 2 << 20

func (s *Server) handleGetFile(w http.ResponseWriter, r *http.Request, tenant auth.Tenant) {
	job, ok := s.ownedJob(tenant, r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusNotFound, "job not found")
		return
	}
	root := filepath.Join(s.dataDir, "artifacts", job.ID)
	rel := r.PathValue("filepath")
	dst, err := safePath(root, rel)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid path")
		return
	}
	info, err := os.Lstat(dst)
	if err != nil || !info.Mode().IsRegular() {
		writeError(w, http.StatusNotFound, "file not found")
		return
	}
	if info.Size() > maxEditableBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "file exceeds 2 MiB inline edit limit")
		return
	}
	raw, err := os.ReadFile(dst)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not read file")
		return
	}
	if bytes.IndexByte(raw, 0) >= 0 || !utf8.Valid(raw) {
		writeError(w, http.StatusUnsupportedMediaType, "binary files cannot be edited inline")
		return
	}
	cleanRel, _ := filepath.Rel(root, dst)
	writeJSON(w, http.StatusOK, map[string]any{
		"path":    filepath.ToSlash(cleanRel),
		"content": string(raw),
		"size":    len(raw),
	})
}

func (s *Server) handlePutFile(w http.ResponseWriter, r *http.Request, tenant auth.Tenant) {
	job, ok := s.ownedJob(tenant, r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusNotFound, "job not found")
		return
	}
	if job.Status == jobs.StatusQueued || job.Status == jobs.StatusRunning {
		writeError(w, http.StatusConflict, "cannot edit files while job is running")
		return
	}
	root := filepath.Join(s.dataDir, "artifacts", job.ID)
	rel := r.PathValue("filepath")
	dst, err := safePath(root, rel)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid path")
		return
	}
	info, err := os.Lstat(dst)
	if err != nil || !info.Mode().IsRegular() {
		writeError(w, http.StatusNotFound, "file not found")
		return
	}
	var req struct {
		Content string `json:"content"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxEditableBytes+4096))
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	if len(req.Content) > maxEditableBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "file exceeds 2 MiB inline edit limit")
		return
	}
	tmp := dst + ".tmp"
	if err := os.WriteFile(tmp, []byte(req.Content), 0o644); err != nil {
		writeError(w, http.StatusInternalServerError, "could not write file")
		return
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		writeError(w, http.StatusInternalServerError, "could not save file")
		return
	}
	cleanRel, _ := filepath.Rel(root, dst)
	writeJSON(w, http.StatusOK, map[string]any{
		"path": filepath.ToSlash(cleanRel),
		"size": len(req.Content),
	})
}

func (s *Server) ownedJob(tenant auth.Tenant, id string) (jobs.Job, bool) {
	job, ok := s.jobs.Get(id)
	if !ok || job.Tenant != tenant.Tenant {
		return jobs.Job{}, false
	}
	return job, true
}

func safePath(root, name string) (string, error) {
	if name == "" || strings.ContainsRune(name, 0) {
		return "", errors.New("web: empty path")
	}
	name = strings.ReplaceAll(name, `\`, "/")
	if path.IsAbs(name) {
		return "", errors.New("web: absolute path")
	}
	clean := path.Clean(name)
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return "", errors.New("web: path traversal")
	}
	dst := filepath.Join(root, filepath.FromSlash(clean))
	rel, err := filepath.Rel(root, dst)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", errors.New("web: path traversal")
	}
	return dst, nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		fmt.Fprintf(os.Stderr, "web: write json: %v\n", err)
	}
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
