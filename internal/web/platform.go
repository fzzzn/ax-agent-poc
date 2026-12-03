package web

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/fzzzn/ax-agent-poc/internal/agents"
	"github.com/fzzzn/ax-agent-poc/internal/auth"
	"github.com/fzzzn/ax-agent-poc/internal/axclient"
	"github.com/fzzzn/ax-agent-poc/internal/substrate"
)

func userAtespace(user auth.User) string {
	a := strings.TrimSpace(user.Atespace)
	if a == "" {
		return "default"
	}
	return a
}

func canMutateAX(user auth.User) bool {
	if user.Role == "admin" {
		return true
	}
	a := strings.TrimSpace(user.Atespace)
	return a != "" && a != "default"
}

func (s *Server) handleListAgents(w http.ResponseWriter, r *http.Request, user auth.User) {
	if s.cfg.Agents == nil {
		writeJSON(w, http.StatusOK, []agents.Agent{})
		return
	}
	list, err := s.cfg.Agents.List(r.Context(), user.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not list agents")
		return
	}
	if list == nil {
		list = []agents.Agent{}
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) handleCreateAgent(w http.ResponseWriter, r *http.Request, user auth.User) {
	if s.cfg.Agents == nil {
		writeError(w, http.StatusServiceUnavailable, "agents unavailable")
		return
	}
	var req agents.CreateInput
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	ag, err := s.cfg.Agents.Create(r.Context(), user, req)
	if err != nil {
		if errors.Is(err, agents.ErrInvalidInput) {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, "could not create agent")
		return
	}
	writeJSON(w, http.StatusCreated, ag)
}

func (s *Server) handleUpdateAgent(w http.ResponseWriter, r *http.Request, user auth.User) {
	if s.cfg.Agents == nil {
		writeError(w, http.StatusServiceUnavailable, "agents unavailable")
		return
	}
	var req agents.PatchInput
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	ag, err := s.cfg.Agents.Update(r.Context(), user, r.PathValue("id"), req)
	if err != nil {
		switch {
		case errors.Is(err, agents.ErrAgentNotFound):
			writeError(w, http.StatusNotFound, err.Error())
		case errors.Is(err, agents.ErrForbidden):
			writeError(w, http.StatusForbidden, err.Error())
		case errors.Is(err, agents.ErrInvalidInput):
			writeError(w, http.StatusBadRequest, err.Error())
		default:
			writeError(w, http.StatusInternalServerError, "could not update agent")
		}
		return
	}
	writeJSON(w, http.StatusOK, ag)
}

func (s *Server) handleDeleteAgent(w http.ResponseWriter, r *http.Request, user auth.User) {
	if s.cfg.Agents == nil {
		writeError(w, http.StatusServiceUnavailable, "agents unavailable")
		return
	}
	if err := s.cfg.Agents.Delete(r.Context(), user, r.PathValue("id")); err != nil {
		switch {
		case errors.Is(err, agents.ErrAgentNotFound):
			writeError(w, http.StatusNotFound, err.Error())
		case errors.Is(err, agents.ErrForbidden):
			writeError(w, http.StatusForbidden, err.Error())
		default:
			writeError(w, http.StatusInternalServerError, "could not delete agent")
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

func (s *Server) handleListAXWorkspaces(w http.ResponseWriter, r *http.Request, user auth.User) {
	if s.cfg.AX == nil {
		writeJSON(w, http.StatusOK, []axclient.AXWorkspace{})
		return
	}
	list, err := s.cfg.AX.ListWorkspaces(r.Context(), userAtespace(user))
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	if list == nil {
		list = []axclient.AXWorkspace{}
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) handleGetAXWorkspace(w http.ResponseWriter, r *http.Request, user auth.User) {
	if s.cfg.AX == nil {
		writeError(w, http.StatusServiceUnavailable, "ax unavailable")
		return
	}
	ws, err := s.cfg.AX.GetWorkspace(r.Context(), userAtespace(user), r.PathValue("name"))
	if err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, ws)
}

func (s *Server) handleApplyAXWorkspace(w http.ResponseWriter, r *http.Request, user auth.User) {
	if !canMutateAX(user) {
		writeError(w, http.StatusForbidden, "admin or dedicated atespace required to modify AX workspaces")
		return
	}
	if s.cfg.AX == nil {
		writeError(w, http.StatusServiceUnavailable, "ax unavailable")
		return
	}
	var req axclient.AXWorkspace
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 128<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	req.Atespace = userAtespace(user)
	if strings.TrimSpace(req.Image) == "" {
		req.Image = s.cfg.DefaultAXImage
	}
	ws, err := s.cfg.AX.ApplyWorkspace(r.Context(), req)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, ws)
}

func (s *Server) handleDeleteAXWorkspace(w http.ResponseWriter, r *http.Request, user auth.User) {
	if !canMutateAX(user) {
		writeError(w, http.StatusForbidden, "admin or dedicated atespace required to delete AX workspaces")
		return
	}
	if s.cfg.AX == nil {
		writeError(w, http.StatusServiceUnavailable, "ax unavailable")
		return
	}
	if err := s.cfg.AX.DeleteWorkspace(r.Context(), userAtespace(user), r.PathValue("name")); err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

func (s *Server) handleListAXGateways(w http.ResponseWriter, r *http.Request, user auth.User) {
	if s.cfg.AX == nil {
		writeJSON(w, http.StatusOK, []axclient.AXGateway{})
		return
	}
	list, err := s.cfg.AX.ListGateways(r.Context(), userAtespace(user))
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	if list == nil {
		list = []axclient.AXGateway{}
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) handleGetAXGateway(w http.ResponseWriter, r *http.Request, user auth.User) {
	if s.cfg.AX == nil {
		writeError(w, http.StatusServiceUnavailable, "ax unavailable")
		return
	}
	gw, err := s.cfg.AX.GetGateway(r.Context(), userAtespace(user), r.PathValue("name"))
	if err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, gw)
}

func (s *Server) handleApplyAXGateway(w http.ResponseWriter, r *http.Request, user auth.User) {
	if !canMutateAX(user) {
		writeError(w, http.StatusForbidden, "admin or dedicated atespace required to modify AX gateways")
		return
	}
	if s.cfg.AX == nil {
		writeError(w, http.StatusServiceUnavailable, "ax unavailable")
		return
	}
	var req axclient.AXGateway
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 128<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	req.Atespace = userAtespace(user)
	gw, err := s.cfg.AX.ApplyGateway(r.Context(), req)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, gw)
}

func (s *Server) handleDeleteAXGateway(w http.ResponseWriter, r *http.Request, user auth.User) {
	if !canMutateAX(user) {
		writeError(w, http.StatusForbidden, "admin or dedicated atespace required to delete AX gateways")
		return
	}
	if s.cfg.AX == nil {
		writeError(w, http.StatusServiceUnavailable, "ax unavailable")
		return
	}
	if err := s.cfg.AX.DeleteGateway(r.Context(), userAtespace(user), r.PathValue("name")); err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

func (s *Server) handleListAXModels(w http.ResponseWriter, r *http.Request, user auth.User) {
	if s.cfg.AX == nil {
		writeJSON(w, http.StatusOK, []axclient.AXModel{})
		return
	}
	list, err := s.cfg.AX.ListModels(r.Context(), userAtespace(user))
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	if list == nil {
		list = []axclient.AXModel{}
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) handleApplyAXModel(w http.ResponseWriter, r *http.Request, user auth.User) {
	if !canMutateAX(user) {
		writeError(w, http.StatusForbidden, "admin or dedicated atespace required to modify AX models")
		return
	}
	if s.cfg.AX == nil {
		writeError(w, http.StatusServiceUnavailable, "ax unavailable")
		return
	}
	var req axclient.AXModel
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	req.Atespace = userAtespace(user)
	m, err := s.cfg.AX.ApplyModel(r.Context(), req)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, m)
}

func (s *Server) handleDeleteAXModel(w http.ResponseWriter, r *http.Request, user auth.User) {
	if !canMutateAX(user) {
		writeError(w, http.StatusForbidden, "admin or dedicated atespace required to delete AX models")
		return
	}
	if s.cfg.AX == nil {
		writeError(w, http.StatusServiceUnavailable, "ax unavailable")
		return
	}
	if err := s.cfg.AX.DeleteModel(r.Context(), userAtespace(user), r.PathValue("name")); err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

func (s *Server) handleListAXTasks(w http.ResponseWriter, r *http.Request, user auth.User) {
	if s.cfg.AX == nil {
		writeJSON(w, http.StatusOK, []axclient.AXTaskSummary{})
		return
	}
	list, err := s.cfg.AX.ListTasks(r.Context(), userAtespace(user))
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	if list == nil {
		list = []axclient.AXTaskSummary{}
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) handleGetAXTask(w http.ResponseWriter, r *http.Request, user auth.User) {
	if s.cfg.AX == nil {
		writeError(w, http.StatusServiceUnavailable, "ax unavailable")
		return
	}
	td, err := s.cfg.AX.GetTaskDetail(r.Context(), userAtespace(user), r.PathValue("name"))
	if err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, td)
}

func (s *Server) handleSubstrateOverview(w http.ResponseWriter, r *http.Request, _ auth.User) {
	if s.cfg.Substrate == nil {
		writeJSON(w, http.StatusOK, substrate.ClusterOverview{Available: false})
		return
	}
	ov, err := s.cfg.Substrate.Overview(r.Context())
	if err != nil {
		writeJSON(w, http.StatusOK, substrate.ClusterOverview{Available: false, Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, ov)
}

func (s *Server) handleSubstrateEgress(w http.ResponseWriter, r *http.Request, user auth.User) {
	if s.cfg.Substrate == nil {
		writeJSON(w, http.StatusOK, []substrate.EgressEvent{})
		return
	}
	actor := strings.TrimSpace(r.URL.Query().Get("actor"))
	ate := userAtespace(user)
	if user.Role == "admin" {
		if qAte := strings.TrimSpace(r.URL.Query().Get("atespace")); qAte != "" {
			ate = qAte
		} else if actor == "" {
			ate = "" // cluster-wide view for admin
		}
	}
	limit := 50
	if rawLim := strings.TrimSpace(r.URL.Query().Get("limit")); rawLim != "" {
		if n, err := strconv.Atoi(rawLim); err == nil && n > 0 && n <= 200 {
			limit = n
		}
	}
	evs, err := s.cfg.Substrate.EgressAudit(r.Context(), ate, actor, limit)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	if evs == nil {
		evs = []substrate.EgressEvent{}
	}
	writeJSON(w, http.StatusOK, evs)
}

func (s *Server) handleThreadRuntime(w http.ResponseWriter, r *http.Request, user auth.User) {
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
	ate := userAtespace(user)
	resp := map[string]any{
		"thread": th,
	}
	if th.AgentID != "" && s.cfg.Agents != nil {
		if ag, err := s.cfg.Agents.Get(r.Context(), user.ID, th.AgentID); err == nil {
			resp["agent"] = ag
		}
	}
	if s.cfg.AX != nil {
		if th.AXTaskName != "" {
			if td, err := s.cfg.AX.GetTaskDetail(r.Context(), ate, th.AXTaskName); err == nil {
				resp["task"] = td
			}
		}
		if th.AXGateway != "" {
			if gw, err := s.cfg.AX.GetGateway(r.Context(), ate, th.AXGateway); err == nil {
				resp["gateway"] = gw
			}
		}
	}
	if s.cfg.Substrate != nil && th.AXTaskName != "" {
		if evs, err := s.cfg.Substrate.EgressAudit(r.Context(), ate, th.AXTaskName, 30); err == nil {
			resp["egress"] = evs
		}
	}
	writeJSON(w, http.StatusOK, resp)
}
