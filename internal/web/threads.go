package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/fzzzn/ax-agent-poc/internal/agents"
	"github.com/fzzzn/ax-agent-poc/internal/auth"
	"github.com/fzzzn/ax-agent-poc/internal/llm"
	"github.com/fzzzn/ax-agent-poc/internal/threads"
)

func (s *Server) handleListThreads(w http.ResponseWriter, r *http.Request, user auth.User) {
	if s.cfg.Threads == nil {
		writeJSON(w, http.StatusOK, []threads.Thread{})
		return
	}
	list := s.cfg.Threads.List(r.Context(), user.ID)
	if list == nil {
		list = []threads.Thread{}
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) handleCreateThread(w http.ResponseWriter, r *http.Request, user auth.User) {
	if s.cfg.Threads == nil {
		writeError(w, http.StatusServiceUnavailable, "threads unavailable")
		return
	}
	var req struct {
		Title       string `json:"title"`
		Engine      string `json:"engine"`
		Model       string `json:"model"`
		AgentID     string `json:"agentId"`
		AXWorkspace string `json:"axWorkspace"`
		AXGateway   string `json:"axGateway"`
		CPULimit    string `json:"cpuLimit"`
		MemoryLimit string `json:"memoryLimit"`
		TemplateID  string `json:"templateId"`
		RepoURL     string `json:"repoUrl"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	th, err := s.cfg.Threads.Create(r.Context(), user.ID, threads.CreateInput{
		Title:       req.Title,
		Engine:      req.Engine,
		Model:       req.Model,
		AgentID:     req.AgentID,
		AXWorkspace: req.AXWorkspace,
		AXGateway:   req.AXGateway,
		CPULimit:    req.CPULimit,
		MemoryLimit: req.MemoryLimit,
		TemplateID:  req.TemplateID,
		RepoURL:     req.RepoURL,
	})
	if err != nil {
		if errors.Is(err, threads.ErrInvalidEngine) || errors.Is(err, agents.ErrAgentNotFound) {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, "could not create thread")
		return
	}
	writeJSON(w, http.StatusCreated, th)
}

func (s *Server) handleGetThread(w http.ResponseWriter, r *http.Request, user auth.User) {
	if s.cfg.Threads == nil {
		writeError(w, http.StatusServiceUnavailable, "threads unavailable")
		return
	}
	id := r.PathValue("id")
	th, ok := s.cfg.Threads.Get(r.Context(), id)
	if !ok || th.UserID != user.ID {
		writeError(w, http.StatusNotFound, "thread not found")
		return
	}
	msgs, err := s.cfg.Threads.ListMessages(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not load messages")
		return
	}
	if msgs == nil {
		msgs = []threads.Message{}
	}
	events, err := s.cfg.Threads.ListEvents(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not load events")
		return
	}
	if events == nil {
		events = []threads.ThreadEventRecord{}
	}
	files, _ := s.storage.ListFiles(r.Context(), id)
	if files == nil {
		files = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"thread":   th,
		"messages": msgs,
		"events":   events,
		"files":    files,
	})
}

func (s *Server) handleUpdateThread(w http.ResponseWriter, r *http.Request, user auth.User) {
	if s.cfg.Threads == nil {
		writeError(w, http.StatusServiceUnavailable, "threads unavailable")
		return
	}
	var patch threads.UpdatePatch
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&patch); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	th, err := s.cfg.Threads.Update(r.Context(), user.ID, r.PathValue("id"), patch)
	if err != nil {
		switch {
		case errors.Is(err, threads.ErrThreadNotFound):
			writeError(w, http.StatusNotFound, "thread not found")
		case errors.Is(err, threads.ErrInvalidEngine):
			writeError(w, http.StatusBadRequest, err.Error())
		default:
			writeError(w, http.StatusInternalServerError, "could not update thread")
		}
		return
	}
	writeJSON(w, http.StatusOK, th)
}

func (s *Server) handleDeleteThread(w http.ResponseWriter, r *http.Request, user auth.User) {
	if s.cfg.Threads == nil {
		writeError(w, http.StatusServiceUnavailable, "threads unavailable")
		return
	}
	if err := s.cfg.Threads.Delete(r.Context(), user.ID, r.PathValue("id")); err != nil {
		if errors.Is(err, threads.ErrThreadNotFound) {
			writeError(w, http.StatusNotFound, "thread not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "could not delete thread")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleSendThreadMessage(w http.ResponseWriter, r *http.Request, user auth.User) {
	if s.cfg.Threads == nil {
		writeError(w, http.StatusServiceUnavailable, "threads unavailable")
		return
	}
	var req struct {
		Content string `json:"content"`
		Model   string `json:"model"`
		Engine  string `json:"engine"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	uMsg, aMsg, err := s.cfg.Threads.SendMessage(r.Context(), user, r.PathValue("id"), threads.SendMessageInput{
		Content: req.Content,
		Model:   req.Model,
		Engine:  req.Engine,
	})
	if err != nil {
		switch {
		case errors.Is(err, threads.ErrThreadNotFound):
			writeError(w, http.StatusNotFound, "thread not found")
		case errors.Is(err, threads.ErrTurnActive):
			writeError(w, http.StatusConflict, err.Error())
		case errors.Is(err, auth.ErrInsufficientCredits):
			writeError(w, http.StatusPaymentRequired, "insufficient credits")
		case errors.Is(err, threads.ErrInvalidEngine), errors.Is(err, llm.ErrModelNotFound), errors.Is(err, llm.ErrNoProviderEnabled):
			writeError(w, http.StatusBadRequest, err.Error())
		default:
			writeError(w, http.StatusInternalServerError, err.Error())
		}
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"userMessage":      uMsg,
		"assistantMessage": aMsg,
	})
}

func (s *Server) handleRetryThread(w http.ResponseWriter, r *http.Request, user auth.User) {
	if s.cfg.Threads == nil {
		writeError(w, http.StatusServiceUnavailable, "threads unavailable")
		return
	}
	var req struct {
		Model  string `json:"model"`
		Engine string `json:"engine"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	uMsg, aMsg, err := s.cfg.Threads.RetryTurn(r.Context(), user, r.PathValue("id"), threads.SendMessageInput{
		Model:  req.Model,
		Engine: req.Engine,
	})
	if err != nil {
		switch {
		case errors.Is(err, threads.ErrThreadNotFound):
			writeError(w, http.StatusNotFound, "thread not found")
		case errors.Is(err, threads.ErrTurnActive):
			writeError(w, http.StatusConflict, err.Error())
		case errors.Is(err, auth.ErrInsufficientCredits):
			writeError(w, http.StatusPaymentRequired, "insufficient credits")
		case errors.Is(err, threads.ErrNothingToRetry), errors.Is(err, threads.ErrInvalidEngine), errors.Is(err, llm.ErrModelNotFound), errors.Is(err, llm.ErrNoProviderEnabled):
			writeError(w, http.StatusBadRequest, err.Error())
		default:
			writeError(w, http.StatusInternalServerError, err.Error())
		}
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"userMessage":      uMsg,
		"assistantMessage": aMsg,
	})
}

func (s *Server) handleThreadEvents(w http.ResponseWriter, r *http.Request, user auth.User) {
	if s.cfg.Threads == nil {
		writeError(w, http.StatusServiceUnavailable, "threads unavailable")
		return
	}
	id := r.PathValue("id")
	th, ok := s.cfg.Threads.Get(r.Context(), id)
	if !ok || th.UserID != user.ID {
		writeError(w, http.StatusNotFound, "thread not found")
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

	ch, unsub := s.cfg.Threads.Hub().Subscribe(id)
	defer unsub()

	pingTicker := time.NewTicker(20 * time.Second)
	defer pingTicker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case ev := <-ch:
			if raw, err := json.Marshal(ev.Data); err == nil {
				fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.Type, string(raw))
				flusher.Flush()
			}
		case <-pingTicker.C:
			fmt.Fprint(w, ": ping\n\n")
			flusher.Flush()
		}
	}
}

func (s *Server) handleWakeThread(w http.ResponseWriter, r *http.Request, user auth.User) {
	if s.cfg.Threads == nil {
		writeError(w, http.StatusServiceUnavailable, "threads unavailable")
		return
	}
	th, err := s.cfg.Threads.Wake(r.Context(), user.ID, r.PathValue("id"))
	if err != nil {
		if errors.Is(err, threads.ErrThreadNotFound) {
			writeError(w, http.StatusNotFound, "thread not found")
			return
		}
		if errors.Is(err, threads.ErrSandboxConflict) {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, th)
}

func (s *Server) handleSuspendThread(w http.ResponseWriter, r *http.Request, user auth.User) {
	if s.cfg.Threads == nil {
		writeError(w, http.StatusServiceUnavailable, "threads unavailable")
		return
	}
	th, err := s.cfg.Threads.Suspend(r.Context(), user.ID, r.PathValue("id"))
	if err != nil {
		if errors.Is(err, threads.ErrThreadNotFound) {
			writeError(w, http.StatusNotFound, "thread not found")
			return
		}
		if errors.Is(err, threads.ErrTurnActive) {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, th)
}

func (s *Server) handleCancelThread(w http.ResponseWriter, r *http.Request, user auth.User) {
	if s.cfg.Threads == nil {
		writeError(w, http.StatusServiceUnavailable, "threads unavailable")
		return
	}
	id := r.PathValue("id")
	th, ok := s.cfg.Threads.Get(r.Context(), id)
	if !ok || th.UserID != user.ID {
		writeError(w, http.StatusNotFound, "thread not found")
		return
	}
	cancelled := s.cfg.Threads.CancelTurn(id)
	writeJSON(w, http.StatusOK, map[string]bool{"cancelled": cancelled})
}
