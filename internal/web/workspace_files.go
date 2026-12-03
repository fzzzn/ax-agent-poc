package web

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"time"
	"unicode/utf8"

	"github.com/fzzzn/ax-agent-poc/internal/auth"
	"github.com/fzzzn/ax-agent-poc/internal/storage"
	"github.com/fzzzn/ax-agent-poc/internal/threads"
)

func (s *Server) ownedThread(r *http.Request, user auth.User, id string) (threads.Thread, bool) {
	if s.cfg.Threads == nil {
		return threads.Thread{}, false
	}
	th, ok := s.cfg.Threads.Get(r.Context(), id)
	if !ok || th.UserID != user.ID {
		return threads.Thread{}, false
	}
	return th, true
}

func (s *Server) handleListThreadFiles(w http.ResponseWriter, r *http.Request, user auth.User) {
	th, ok := s.ownedThread(r, user, r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusNotFound, "thread not found")
		return
	}
	files, err := s.storage.ListFiles(r.Context(), th.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not list files")
		return
	}
	if files == nil {
		files = []string{}
	}
	tree := threads.BuildFileTree(files)
	if tree == nil {
		tree = []*threads.FileNode{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"files": files,
		"tree":  tree,
	})
}

func (s *Server) handleGetThreadFile(w http.ResponseWriter, r *http.Request, user auth.User) {
	th, ok := s.ownedThread(r, user, r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusNotFound, "thread not found")
		return
	}
	clean, err := storage.CleanRelPath(r.PathValue("filepath"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid path")
		return
	}
	raw, err := s.storage.ReadFile(r.Context(), th.ID, clean)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			writeError(w, http.StatusNotFound, "file not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "could not read file")
		return
	}
	if len(raw) > maxEditableBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "file exceeds 2 MiB inline edit limit")
		return
	}
	if bytes.IndexByte(raw, 0) >= 0 || !utf8.Valid(raw) {
		writeError(w, http.StatusUnsupportedMediaType, "binary files cannot be edited inline")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"path":    clean,
		"content": string(raw),
		"size":    len(raw),
	})
}

func (s *Server) handlePutThreadFile(w http.ResponseWriter, r *http.Request, user auth.User) {
	th, ok := s.ownedThread(r, user, r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusNotFound, "thread not found")
		return
	}
	if th.ActiveTurn {
		writeError(w, http.StatusConflict, "cannot edit files while a turn is running")
		return
	}
	clean, err := storage.CleanRelPath(r.PathValue("filepath"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid path")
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
	if err := s.storage.WriteFile(r.Context(), th.ID, clean, []byte(req.Content)); err != nil {
		writeError(w, http.StatusInternalServerError, "could not save file")
		return
	}
	s.cfg.Threads.SyncFileToSandbox(r.Context(), th.ID, clean, []byte(req.Content))
	writeJSON(w, http.StatusOK, map[string]any{
		"path": clean,
		"size": len(req.Content),
	})
}

func (s *Server) handleDeleteThreadFile(w http.ResponseWriter, r *http.Request, user auth.User) {
	th, ok := s.ownedThread(r, user, r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusNotFound, "thread not found")
		return
	}
	if th.ActiveTurn {
		writeError(w, http.StatusConflict, "cannot delete files while a turn is running")
		return
	}
	clean, err := storage.CleanRelPath(r.PathValue("filepath"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid path")
		return
	}
	if err := s.storage.DeleteFile(r.Context(), th.ID, clean); err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			writeError(w, http.StatusNotFound, "file not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "could not delete file")
		return
	}
	s.cfg.Threads.DeleteFileInSandbox(r.Context(), th.ID, clean)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleThreadPreview(w http.ResponseWriter, r *http.Request, user auth.User) {
	th, ok := s.ownedThread(r, user, r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusNotFound, "thread not found")
		return
	}
	name := r.PathValue("filepath")
	if name == "" {
		name = "index.html"
	}
	clean, err := storage.CleanRelPath(name)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid path")
		return
	}
	tok := s.signPreviewToken(th.ID, time.Now().Add(previewTokenTTL))
	target := "/pt/" + tok + "/" + url.PathEscape(th.ID) + "/" + clean
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, target, http.StatusFound)
}

func (s *Server) handleSignedThreadPreview(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	threadID := r.PathValue("id")
	if !s.verifyPreviewToken(token, threadID, time.Now()) {
		writeError(w, http.StatusUnauthorized, "invalid or expired preview token")
		return
	}
	name := r.PathValue("filepath")
	if name == "" {
		w.Header().Set("Cache-Control", "no-store")
		http.Redirect(w, r, "/pt/"+token+"/"+url.PathEscape(threadID)+"/index.html", http.StatusFound)
		return
	}
	clean, err := storage.CleanRelPath(name)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid path")
		return
	}
	raw, err := s.storage.ReadFile(r.Context(), threadID, clean)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			writeError(w, http.StatusNotFound, "file not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "could not read file")
		return
	}
	ct := mime.TypeByExtension(filepath.Ext(clean))
	if ct == "" {
		ct = http.DetectContentType(raw)
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Content-Security-Policy", "sandbox allow-scripts")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

func (s *Server) handleThreadDownload(w http.ResponseWriter, r *http.Request, user auth.User) {
	th, ok := s.ownedThread(r, user, r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusNotFound, "thread not found")
		return
	}
	var buf bytes.Buffer
	count, err := s.storage.WriteArchive(r.Context(), th.ID, &buf)
	if errors.Is(err, storage.ErrNotFound) || count == 0 {
		writeError(w, http.StatusNotFound, "no exported files for this thread")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not build archive")
		return
	}
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", path.Base(th.ID)+".tar.gz"))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}
