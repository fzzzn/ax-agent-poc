package web

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/fzzzn/ax-agent-poc/internal/auth"
	"github.com/fzzzn/ax-agent-poc/internal/crypto"
	"github.com/fzzzn/ax-agent-poc/internal/llm"
)

func (s *Server) handleListModels(w http.ResponseWriter, r *http.Request, _ auth.User) {
	if s.cfg.LLM == nil {
		writeJSON(w, http.StatusOK, map[string]any{"models": []llm.ModelInfo{}, "defaultModel": ""})
		return
	}
	models, err := s.cfg.LLM.ListModels(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not list models")
		return
	}
	if models == nil {
		models = []llm.ModelInfo{}
	}
	def, _ := s.cfg.LLM.DefaultModel(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{
		"models":       models,
		"defaultModel": def,
	})
}

func (s *Server) handleAdminListProviders(w http.ResponseWriter, r *http.Request, _ auth.User) {
	if s.cfg.LLM == nil {
		writeJSON(w, http.StatusOK, []llm.ProviderView{})
		return
	}
	list, err := s.cfg.LLM.ListProviders(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not list providers")
		return
	}
	if list == nil {
		list = []llm.ProviderView{}
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) handleAdminCreateProvider(w http.ResponseWriter, r *http.Request, _ auth.User) {
	if s.cfg.LLM == nil {
		writeError(w, http.StatusServiceUnavailable, "llm registry unavailable")
		return
	}
	var req llm.ProviderConfig
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	view, err := s.cfg.LLM.CreateProvider(r.Context(), req)
	if err != nil {
		switch {
		case errors.Is(err, llm.ErrInvalidProvider):
			writeError(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, crypto.ErrEncryptionKeyRequired):
			writeError(w, http.StatusBadRequest, "ENCRYPTION_KEY must be configured to store API keys")
		default:
			writeError(w, http.StatusInternalServerError, "could not create provider")
		}
		return
	}
	writeJSON(w, http.StatusCreated, view)
}

func (s *Server) handleAdminUpdateProvider(w http.ResponseWriter, r *http.Request, _ auth.User) {
	if s.cfg.LLM == nil {
		writeError(w, http.StatusServiceUnavailable, "llm registry unavailable")
		return
	}
	var patch llm.ProviderPatch
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&patch); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	view, err := s.cfg.LLM.UpdateProvider(r.Context(), r.PathValue("id"), patch)
	if err != nil {
		switch {
		case errors.Is(err, llm.ErrProviderNotFound):
			writeError(w, http.StatusNotFound, "provider not found")
		case errors.Is(err, llm.ErrInvalidProvider):
			writeError(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, crypto.ErrEncryptionKeyRequired):
			writeError(w, http.StatusBadRequest, "ENCRYPTION_KEY must be configured to store API keys")
		default:
			writeError(w, http.StatusInternalServerError, "could not update provider")
		}
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) handleAdminDeleteProvider(w http.ResponseWriter, r *http.Request, _ auth.User) {
	if s.cfg.LLM == nil {
		writeError(w, http.StatusServiceUnavailable, "llm registry unavailable")
		return
	}
	if err := s.cfg.LLM.DeleteProvider(r.Context(), r.PathValue("id")); err != nil {
		if errors.Is(err, llm.ErrProviderNotFound) {
			writeError(w, http.StatusNotFound, "provider not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "could not delete provider")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleAdminTestProvider(w http.ResponseWriter, r *http.Request, _ auth.User) {
	if s.cfg.LLM == nil {
		writeError(w, http.StatusServiceUnavailable, "llm registry unavailable")
		return
	}
	out, err := s.cfg.LLM.TestProvider(r.Context(), r.PathValue("id"))
	if err != nil {
		if errors.Is(err, llm.ErrProviderNotFound) {
			writeError(w, http.StatusNotFound, "provider not found")
			return
		}
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "output": out})
}
