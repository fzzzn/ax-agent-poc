// Package web exposes the AgentForge HTTP API, auth endpoints, SSE stream, and static frontend.
package web

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/fzzzn/ax-agent-poc/internal/agents"
	"github.com/fzzzn/ax-agent-poc/internal/auth"
	"github.com/fzzzn/ax-agent-poc/internal/axclient"
	"github.com/fzzzn/ax-agent-poc/internal/db"
	"github.com/fzzzn/ax-agent-poc/internal/jobs"
	"github.com/fzzzn/ax-agent-poc/internal/llm"
	"github.com/fzzzn/ax-agent-poc/internal/storage"
	"github.com/fzzzn/ax-agent-poc/internal/substrate"
	"github.com/fzzzn/ax-agent-poc/internal/threads"
)

//go:embed static/*
var staticFiles embed.FS

const (
	sessionCookieName    = "af_session"
	oauthStateCookieName = "af_oauth_state"
	maxEditableBytes     = 2 << 20
	previewTokenTTL      = time.Hour
)

// ServerConfig holds runtime HTTP and security settings.
type ServerConfig struct {
	PublicURL      string
	PreviewOrigin  string
	CookieSecure   bool
	TrustProxy     bool
	StorageBackend string
	Logger         *slog.Logger
	Threads        *threads.Manager
	LLM            *llm.Registry
	Agents         *agents.Manager
	AX             axclient.ControlPlane
	Substrate      substrate.Inspector
	DefaultAXImage string
}

// Server wires auth, jobs, storage, and DB into HTTP handlers.
type Server struct {
	auth               *auth.Service
	github             *auth.GitHubOAuth
	jobs               *jobs.Manager
	storage            storage.Store
	db                 *db.DB
	cfg                ServerConfig
	staticFS           fs.FS
	apiLimiter         *rateLimiter
	authLimiter        *rateLimiter
	previewSecret      []byte
	previewHost        string
	crossOriginPreview bool
	publicOrigin       string
}

// New builds the HTTP layer.
func New(authSvc *auth.Service, gh *auth.GitHubOAuth, mgr *jobs.Manager, store storage.Store, database *db.DB, cfg ServerConfig) *Server {
	sub, err := fs.Sub(staticFiles, "static")
	if err != nil {
		panic("web: embedded static files: " + err.Error())
	}
	if cfg.StorageBackend == "" {
		cfg.StorageBackend = "volume"
	}
	cfg.PreviewOrigin = strings.TrimRight(strings.TrimSpace(cfg.PreviewOrigin), "/")
	cfg.PublicURL = strings.TrimRight(strings.TrimSpace(cfg.PublicURL), "/")

	var previewHost, publicHost, publicOrigin string
	if u, err := url.Parse(cfg.PreviewOrigin); err == nil && u.Host != "" {
		previewHost = strings.ToLower(stripPort(u.Host))
	}
	if u, err := url.Parse(cfg.PublicURL); err == nil && u.Host != "" {
		publicHost = strings.ToLower(stripPort(u.Host))
		publicOrigin = u.Scheme + "://" + u.Host
	}
	crossOrigin := previewHost != "" && previewHost != publicHost

	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		panic("web: preview secret: " + err.Error())
	}
	return &Server{
		auth:               authSvc,
		github:             gh,
		jobs:               mgr,
		storage:            store,
		db:                 database,
		cfg:                cfg,
		staticFS:           sub,
		apiLimiter:         newRateLimiter(120, 40),
		authLimiter:        newRateLimiter(10, 15),
		previewSecret:      secret,
		previewHost:        previewHost,
		crossOriginPreview: crossOrigin,
		publicOrigin:       publicOrigin,
	}
}

// Handler returns the root HTTP handler wrapped with security, rate-limit, and logging middleware.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.handleIndex)
	mux.Handle("GET /static/{path...}", http.StripPrefix("/static/", http.FileServerFS(s.staticFS)))
	mux.HandleFunc("GET /healthz", s.handleHealth)
	mux.HandleFunc("GET /readyz", s.handleReady)

	mux.HandleFunc("GET /api/auth/providers", s.handleAuthProviders)
	mux.HandleFunc("POST /api/auth/register", s.handleRegister)
	mux.HandleFunc("POST /api/auth/login", s.handleLogin)
	mux.HandleFunc("POST /api/auth/logout", s.handleLogout)
	mux.HandleFunc("GET /api/auth/github/start", s.handleGitHubStart)
	mux.HandleFunc("GET /api/auth/github/callback", s.handleGitHubCallback)

	mux.HandleFunc("GET /api/me", s.withUser(s.handleMe))
	mux.HandleFunc("GET /api/ledger", s.withUser(s.handleLedger))
	mux.HandleFunc("GET /api/keys", s.withUser(s.handleListKeys))
	mux.HandleFunc("POST /api/keys", s.withUser(s.handleCreateKey))
	mux.HandleFunc("DELETE /api/keys/{id}", s.withUser(s.handleRevokeKey))

	mux.HandleFunc("GET /api/templates", s.withUser(s.handleTemplates))
	mux.HandleFunc("GET /api/jobs", s.withUser(s.handleListJobs))
	mux.HandleFunc("POST /api/jobs", s.withUser(s.handleCreateJob))
	mux.HandleFunc("GET /api/jobs/{id}", s.withUser(s.handleGetJob))
	mux.HandleFunc("GET /api/jobs/{id}/events", s.withUser(s.handleEvents))
	mux.HandleFunc("GET /api/jobs/{id}/files/{filepath...}", s.withUser(s.handleGetFile))
	mux.HandleFunc("PUT /api/jobs/{id}/files/{filepath...}", s.withUser(s.handlePutFile))
	mux.HandleFunc("GET /jobs/{id}/preview", s.withUser(s.handlePreview))
	mux.HandleFunc("GET /jobs/{id}/preview/{filepath...}", s.withUser(s.handlePreview))
	mux.HandleFunc("GET /p/{token}/{id}", s.handleSignedPreview)
	mux.HandleFunc("GET /p/{token}/{id}/{filepath...}", s.handleSignedPreview)
	mux.HandleFunc("GET /jobs/{id}/download", s.withUser(s.handleDownload))

	mux.HandleFunc("GET /api/admin/stats", s.withAdmin(s.handleAdminStats))
	mux.HandleFunc("GET /api/admin/users", s.withAdmin(s.handleAdminListUsers))
	mux.HandleFunc("POST /api/admin/users/{id}/credits", s.withAdmin(s.handleAdminAdjustCredits))
	mux.HandleFunc("PATCH /api/admin/users/{id}", s.withAdmin(s.handleAdminUpdateUser))
	mux.HandleFunc("GET /api/admin/jobs", s.withAdmin(s.handleAdminListJobs))
	mux.HandleFunc("GET /api/admin/ledger", s.withAdmin(s.handleAdminLedger))

	mux.HandleFunc("GET /api/models", s.withUser(s.handleListModels))
	mux.HandleFunc("GET /api/admin/providers", s.withAdmin(s.handleAdminListProviders))
	mux.HandleFunc("POST /api/admin/providers", s.withAdmin(s.handleAdminCreateProvider))
	mux.HandleFunc("PATCH /api/admin/providers/{id}", s.withAdmin(s.handleAdminUpdateProvider))
	mux.HandleFunc("DELETE /api/admin/providers/{id}", s.withAdmin(s.handleAdminDeleteProvider))
	mux.HandleFunc("POST /api/admin/providers/{id}/test", s.withAdmin(s.handleAdminTestProvider))

	mux.HandleFunc("GET /api/threads", s.withUser(s.handleListThreads))
	mux.HandleFunc("POST /api/threads", s.withUser(s.handleCreateThread))
	mux.HandleFunc("GET /api/threads/{id}", s.withUser(s.handleGetThread))
	mux.HandleFunc("PATCH /api/threads/{id}", s.withUser(s.handleUpdateThread))
	mux.HandleFunc("DELETE /api/threads/{id}", s.withUser(s.handleDeleteThread))
	mux.HandleFunc("POST /api/threads/{id}/messages", s.withUser(s.handleSendThreadMessage))
	mux.HandleFunc("POST /api/threads/{id}/retry", s.withUser(s.handleRetryThread))
	mux.HandleFunc("GET /api/threads/{id}/events", s.withUser(s.handleThreadEvents))
	mux.HandleFunc("POST /api/threads/{id}/wake", s.withUser(s.handleWakeThread))
	mux.HandleFunc("POST /api/threads/{id}/suspend", s.withUser(s.handleSuspendThread))
	mux.HandleFunc("POST /api/threads/{id}/cancel", s.withUser(s.handleCancelThread))

	mux.HandleFunc("GET /api/threads/{id}/files", s.withUser(s.handleListThreadFiles))
	mux.HandleFunc("GET /api/threads/{id}/files/{filepath...}", s.withUser(s.handleGetThreadFile))
	mux.HandleFunc("PUT /api/threads/{id}/files/{filepath...}", s.withUser(s.handlePutThreadFile))
	mux.HandleFunc("POST /api/threads/{id}/files/{filepath...}", s.withUser(s.handlePutThreadFile))
	mux.HandleFunc("DELETE /api/threads/{id}/files/{filepath...}", s.withUser(s.handleDeleteThreadFile))
	mux.HandleFunc("GET /threads/{id}/preview", s.withUser(s.handleThreadPreview))
	mux.HandleFunc("GET /threads/{id}/preview/{filepath...}", s.withUser(s.handleThreadPreview))
	mux.HandleFunc("GET /pt/{token}/{id}", s.handleSignedThreadPreview)
	mux.HandleFunc("GET /pt/{token}/{id}/{filepath...}", s.handleSignedThreadPreview)
	mux.HandleFunc("GET /threads/{id}/download", s.withUser(s.handleThreadDownload))

	mux.HandleFunc("GET /api/agents", s.withUser(s.handleListAgents))
	mux.HandleFunc("POST /api/agents", s.withUser(s.handleCreateAgent))
	mux.HandleFunc("PATCH /api/agents/{id}", s.withUser(s.handleUpdateAgent))
	mux.HandleFunc("DELETE /api/agents/{id}", s.withUser(s.handleDeleteAgent))

	mux.HandleFunc("GET /api/ax/workspaces", s.withUser(s.handleListAXWorkspaces))
	mux.HandleFunc("GET /api/ax/workspaces/{name}", s.withUser(s.handleGetAXWorkspace))
	mux.HandleFunc("POST /api/ax/workspaces", s.withUser(s.handleApplyAXWorkspace))
	mux.HandleFunc("DELETE /api/ax/workspaces/{name}", s.withUser(s.handleDeleteAXWorkspace))

	mux.HandleFunc("GET /api/ax/gateways", s.withUser(s.handleListAXGateways))
	mux.HandleFunc("GET /api/ax/gateways/{name}", s.withUser(s.handleGetAXGateway))
	mux.HandleFunc("POST /api/ax/gateways", s.withUser(s.handleApplyAXGateway))
	mux.HandleFunc("DELETE /api/ax/gateways/{name}", s.withUser(s.handleDeleteAXGateway))

	mux.HandleFunc("GET /api/ax/models", s.withUser(s.handleListAXModels))
	mux.HandleFunc("POST /api/ax/models", s.withUser(s.handleApplyAXModel))
	mux.HandleFunc("DELETE /api/ax/models/{name}", s.withUser(s.handleDeleteAXModel))

	mux.HandleFunc("GET /api/ax/tasks", s.withUser(s.handleListAXTasks))
	mux.HandleFunc("GET /api/ax/tasks/{name}", s.withUser(s.handleGetAXTask))

	mux.HandleFunc("GET /api/substrate/overview", s.withUser(s.handleSubstrateOverview))
	mux.HandleFunc("GET /api/substrate/egress", s.withUser(s.handleSubstrateEgress))
	mux.HandleFunc("GET /api/threads/{id}/runtime", s.withUser(s.handleThreadRuntime))

	return s.withMiddleware(mux)
}

type userHandler func(http.ResponseWriter, *http.Request, auth.User)

func (s *Server) withUser(next userHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rawKey := ""
		if hdr := strings.TrimSpace(r.Header.Get("Authorization")); strings.HasPrefix(strings.ToLower(hdr), "bearer ") {
			rawKey = strings.TrimSpace(hdr[7:])
		} else if k := strings.TrimSpace(r.Header.Get("X-API-Key")); k != "" {
			rawKey = k
		}
		if rawKey != "" {
			user, err := s.auth.ValidateAPIKey(r.Context(), rawKey)
			if err != nil {
				writeError(w, http.StatusUnauthorized, "invalid api key")
				return
			}
			next(w, r, user)
			return
		}

		c, err := r.Cookie(sessionCookieName)
		if err != nil || c.Value == "" {
			writeError(w, http.StatusUnauthorized, "authentication required")
			return
		}
		if !s.verifyCSRF(r) {
			writeError(w, http.StatusForbidden, "cross-origin request blocked")
			return
		}
		user, err := s.auth.ValidateSession(r.Context(), c.Value)
		if err != nil {
			writeError(w, http.StatusUnauthorized, "session expired or invalid")
			return
		}
		next(w, r, user)
	}
}

func (s *Server) withAdmin(next userHandler) http.HandlerFunc {
	return s.withUser(func(w http.ResponseWriter, r *http.Request, user auth.User) {
		if user.Role != "admin" {
			writeError(w, http.StatusForbidden, "admin access required")
			return
		}
		next(w, r, user)
	})
}

func (s *Server) setSessionCookie(w http.ResponseWriter, r *http.Request, token string, exp time.Time) {
	secure := s.cfg.CookieSecure || r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    token,
		Path:     "/",
		Expires:  exp,
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
	})
}

func (s *Server) clearSessionCookie(w http.ResponseWriter, r *http.Request) {
	secure := s.cfg.CookieSecure || r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
	})
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	raw, err := fs.ReadFile(s.staticFS, "index.html")
	if err != nil {
		writeError(w, http.StatusNotFound, "frontend not found")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(raw)
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleReady(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	if err := s.db.PingContext(ctx); err != nil {
		writeError(w, http.StatusServiceUnavailable, "database unavailable")
		return
	}
	if err := s.storage.Ping(ctx); err != nil {
		writeError(w, http.StatusServiceUnavailable, "storage unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "storage": s.cfg.StorageBackend})
}

func (s *Server) handleAuthProviders(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]bool{
		"emailPassword": true,
		"github":        s.github != nil && s.github.Enabled(),
	})
}

func (s *Server) handleRegister(w http.ResponseWriter, r *http.Request) {
	if !s.verifyCSRF(r) {
		writeError(w, http.StatusForbidden, "cross-origin request blocked")
		return
	}
	var req struct {
		Email    string `json:"email"`
		Password string `json:"password"`
		Name     string `json:"name"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	user, err := s.auth.Register(r.Context(), req.Email, req.Password, req.Name)
	if err != nil {
		switch {
		case errors.Is(err, auth.ErrInvalidEmail), errors.Is(err, auth.ErrWeakPassword):
			writeError(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, auth.ErrEmailTaken):
			writeError(w, http.StatusConflict, "an account with that email already exists")
		default:
			writeError(w, http.StatusInternalServerError, "could not create account")
		}
		return
	}
	tok, exp, err := s.auth.CreateSession(r.Context(), user.ID, r.UserAgent(), clientIP(r, s.cfg.TrustProxy))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not create session")
		return
	}
	s.setSessionCookie(w, r, tok, exp)
	writeJSON(w, http.StatusCreated, map[string]any{"user": user})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if !s.verifyCSRF(r) {
		writeError(w, http.StatusForbidden, "cross-origin request blocked")
		return
	}
	var req struct {
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	user, err := s.auth.AuthenticatePassword(r.Context(), req.Email, req.Password)
	if err != nil {
		if errors.Is(err, auth.ErrInvalidCredentials) {
			writeError(w, http.StatusUnauthorized, "invalid email or password")
			return
		}
		writeError(w, http.StatusInternalServerError, "login failed")
		return
	}
	tok, exp, err := s.auth.CreateSession(r.Context(), user.ID, r.UserAgent(), clientIP(r, s.cfg.TrustProxy))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not create session")
		return
	}
	s.setSessionCookie(w, r, tok, exp)
	writeJSON(w, http.StatusOK, map[string]any{"user": user})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if !s.verifyCSRF(r) {
		writeError(w, http.StatusForbidden, "cross-origin request blocked")
		return
	}
	if c, err := r.Cookie(sessionCookieName); err == nil && c.Value != "" {
		_ = s.auth.DeleteSession(r.Context(), c.Value)
	}
	s.clearSessionCookie(w, r)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleGitHubStart(w http.ResponseWriter, r *http.Request) {
	if s.github == nil || !s.github.Enabled() {
		writeError(w, http.StatusNotFound, "github oauth is not configured")
		return
	}
	var b [24]byte
	_, _ = rand.Read(b[:])
	state := base64.RawURLEncoding.EncodeToString(b[:])
	secure := s.cfg.CookieSecure || r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
	http.SetCookie(w, &http.Cookie{
		Name:     oauthStateCookieName,
		Value:    state,
		Path:     "/api/auth/github",
		MaxAge:   600,
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
	})
	http.Redirect(w, r, s.github.AuthorizeURL(state), http.StatusFound)
}

func (s *Server) handleGitHubCallback(w http.ResponseWriter, r *http.Request) {
	if s.github == nil || !s.github.Enabled() {
		writeError(w, http.StatusNotFound, "github oauth is not configured")
		return
	}
	stateCookie, err := r.Cookie(oauthStateCookieName)
	http.SetCookie(w, &http.Cookie{Name: oauthStateCookieName, Value: "", Path: "/api/auth/github", MaxAge: -1, HttpOnly: true})
	if err != nil || stateCookie.Value == "" || r.URL.Query().Get("state") != stateCookie.Value {
		http.Redirect(w, r, "/?auth_error=invalid_oauth_state", http.StatusFound)
		return
	}
	code := r.URL.Query().Get("code")
	if code == "" {
		http.Redirect(w, r, "/?auth_error=oauth_denied", http.StatusFound)
		return
	}
	prof, err := s.github.ExchangeAndFetchUser(r.Context(), code)
	if err != nil {
		http.Redirect(w, r, "/?auth_error=github_exchange_failed", http.StatusFound)
		return
	}
	user, err := s.auth.UpsertGitHubUser(r.Context(), prof.ID, prof.Email, prof.Name)
	if err != nil {
		http.Redirect(w, r, "/?auth_error=account_link_failed", http.StatusFound)
		return
	}
	tok, exp, err := s.auth.CreateSession(r.Context(), user.ID, r.UserAgent(), clientIP(r, s.cfg.TrustProxy))
	if err != nil {
		http.Redirect(w, r, "/?auth_error=session_failed", http.StatusFound)
		return
	}
	s.setSessionCookie(w, r, tok, exp)
	http.Redirect(w, r, "/", http.StatusFound)
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request, user auth.User) {
	writeJSON(w, http.StatusOK, map[string]any{
		"id":             user.ID,
		"email":          user.Email,
		"name":           user.Name,
		"atespace":       user.Atespace,
		"credits":        user.Credits,
		"role":           user.Role,
		"maxConcurrent":  s.jobs.MaxConcurrent(),
		"storageBackend": s.cfg.StorageBackend,
		"previewOrigin":  s.cfg.PreviewOrigin,
	})
}

func (s *Server) handleLedger(w http.ResponseWriter, r *http.Request, user auth.User) {
	entries, err := s.auth.ListLedger(r.Context(), user.ID, 50)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not load credit ledger")
		return
	}
	if entries == nil {
		entries = []auth.LedgerEntry{}
	}
	writeJSON(w, http.StatusOK, entries)
}

func (s *Server) handleListKeys(w http.ResponseWriter, r *http.Request, user auth.User) {
	keys, err := s.auth.ListAPIKeys(r.Context(), user.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not list api keys")
		return
	}
	if keys == nil {
		keys = []auth.APIKeyInfo{}
	}
	writeJSON(w, http.StatusOK, keys)
}

func (s *Server) handleCreateKey(w http.ResponseWriter, r *http.Request, user auth.User) {
	var req struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	rawKey, info, err := s.auth.CreateAPIKey(r.Context(), user.ID, req.Name)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not create api key")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"key":  rawKey,
		"info": info,
	})
}

func (s *Server) handleRevokeKey(w http.ResponseWriter, r *http.Request, user auth.User) {
	if err := s.auth.RevokeAPIKey(r.Context(), user.ID, r.PathValue("id")); err != nil {
		if errors.Is(err, auth.ErrKeyNotFound) {
			writeError(w, http.StatusNotFound, "api key not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "could not revoke api key")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleTemplates(w http.ResponseWriter, r *http.Request, _ auth.User) {
	writeJSON(w, http.StatusOK, jobs.Templates())
}

func (s *Server) handleListJobs(w http.ResponseWriter, r *http.Request, user auth.User) {
	list := s.jobs.List(r.Context(), user.ID)
	if list == nil {
		list = []jobs.Job{}
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) handleGetJob(w http.ResponseWriter, r *http.Request, user auth.User) {
	job, ok := s.ownedJob(r.Context(), user, r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusNotFound, "job not found")
		return
	}
	writeJSON(w, http.StatusOK, job)
}

func (s *Server) handleCreateJob(w http.ResponseWriter, r *http.Request, user auth.User) {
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
		job, err = s.jobs.SubmitFollowUp(r.Context(), user.ID, user.Atespace, req.ParentJobID, req.Prompt)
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
		job, err = s.jobs.Submit(r.Context(), user.ID, user.Atespace, tpl.ID, req.Prompt, req.RepoURL)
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

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request, user auth.User) {
	id := r.PathValue("id")
	if _, ok := s.ownedJob(r.Context(), user, id); !ok {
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
	idleTicks := 0
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		job, ok := s.jobs.Get(r.Context(), id)
		if !ok {
			return
		}
		sent := false
		if raw, err := json.Marshal(job); err == nil {
			snapshot := string(raw)
			if snapshot != last {
				last = snapshot
				fmt.Fprintf(w, "event: update\ndata: %s\n\n", snapshot)
				flusher.Flush()
				sent = true
			}
		}
		if sent {
			idleTicks = 0
		} else {
			idleTicks++
			if idleTicks >= 15 {
				fmt.Fprint(w, ": keepalive\n\n")
				flusher.Flush()
				idleTicks = 0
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

func (s *Server) signPreviewToken(jobID string, exp time.Time) string {
	expHex := strconv.FormatInt(exp.Unix(), 16)
	mac := hmac.New(sha256.New, s.previewSecret)
	mac.Write([]byte(jobID + ":" + expHex))
	return expHex + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (s *Server) verifyPreviewToken(token, jobID string, now time.Time) bool {
	expHex, sigB64, ok := strings.Cut(token, ".")
	if !ok || expHex == "" || sigB64 == "" || jobID == "" {
		return false
	}
	expUnix, err := strconv.ParseInt(expHex, 16, 64)
	if err != nil || now.Unix() > expUnix {
		return false
	}
	gotMAC, err := base64.RawURLEncoding.DecodeString(sigB64)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, s.previewSecret)
	mac.Write([]byte(jobID + ":" + expHex))
	return hmac.Equal(gotMAC, mac.Sum(nil))
}

func (s *Server) previewCSP() string {
	if s.crossOriginPreview {
		ancestors := "'self'"
		if s.publicOrigin != "" {
			ancestors = s.publicOrigin
		}
		return "sandbox allow-scripts allow-same-origin allow-forms allow-modals allow-popups; frame-ancestors " + ancestors
	}
	return "sandbox allow-scripts allow-forms"
}

func (s *Server) previewRedirectURL(prefix, token, id, cleanPath, rawQuery string) string {
	target := "/" + prefix + "/" + token + "/" + url.PathEscape(id) + "/" + cleanPath
	if rawQuery != "" {
		target += "?" + rawQuery
	}
	if s.crossOriginPreview {
		return s.cfg.PreviewOrigin + target
	}
	return target
}

func (s *Server) handlePreview(w http.ResponseWriter, r *http.Request, user auth.User) {
	job, ok := s.ownedJob(r.Context(), user, r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusNotFound, "job not found")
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
	tok := s.signPreviewToken(job.ID, time.Now().Add(previewTokenTTL))
	target := s.previewRedirectURL("p", tok, job.ID, clean, r.URL.RawQuery)
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, target, http.StatusFound)
}

func (s *Server) handleSignedPreview(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	jobID := r.PathValue("id")
	if !s.verifyPreviewToken(token, jobID, time.Now()) {
		writeError(w, http.StatusUnauthorized, "invalid or expired preview token")
		return
	}
	name := r.PathValue("filepath")
	if name == "" {
		w.Header().Set("Cache-Control", "no-store")
		http.Redirect(w, r, "/p/"+token+"/"+url.PathEscape(jobID)+"/index.html", http.StatusFound)
		return
	}
	clean, err := storage.CleanRelPath(name)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid path")
		return
	}
	raw, err := s.storage.ReadFile(r.Context(), jobID, clean)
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
	w.Header().Set("Content-Security-Policy", s.previewCSP())
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

func (s *Server) handleGetFile(w http.ResponseWriter, r *http.Request, user auth.User) {
	job, ok := s.ownedJob(r.Context(), user, r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusNotFound, "job not found")
		return
	}
	clean, err := storage.CleanRelPath(r.PathValue("filepath"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid path")
		return
	}
	raw, err := s.storage.ReadFile(r.Context(), job.ID, clean)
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

func (s *Server) handlePutFile(w http.ResponseWriter, r *http.Request, user auth.User) {
	job, ok := s.ownedJob(r.Context(), user, r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusNotFound, "job not found")
		return
	}
	if job.Status == jobs.StatusQueued || job.Status == jobs.StatusRunning {
		writeError(w, http.StatusConflict, "cannot edit files while job is running")
		return
	}
	clean, err := storage.CleanRelPath(r.PathValue("filepath"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid path")
		return
	}
	exists, err := s.storage.Exists(r.Context(), job.ID, clean)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not inspect file")
		return
	}
	if !exists {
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
	if err := s.storage.WriteFile(r.Context(), job.ID, clean, []byte(req.Content)); err != nil {
		writeError(w, http.StatusInternalServerError, "could not save file")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"path": clean,
		"size": len(req.Content),
	})
}

func (s *Server) handleDownload(w http.ResponseWriter, r *http.Request, user auth.User) {
	job, ok := s.ownedJob(r.Context(), user, r.PathValue("id"))
	if !ok {
		writeError(w, http.StatusNotFound, "job not found")
		return
	}
	var buf bytes.Buffer
	count, err := s.storage.WriteArchive(r.Context(), job.ID, &buf)
	if errors.Is(err, storage.ErrNotFound) || count == 0 {
		writeError(w, http.StatusNotFound, "no exported files for this job")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not build archive")
		return
	}
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", path.Base(job.ID)+".tar.gz"))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}

func (s *Server) ownedJob(ctx context.Context, user auth.User, id string) (jobs.Job, bool) {
	job, ok := s.jobs.Get(ctx, id)
	if !ok || job.UserID != user.ID {
		return jobs.Job{}, false
	}
	return job, true
}

func (s *Server) handleAdminStats(w http.ResponseWriter, r *http.Request, _ auth.User) {
	userStats, err := s.auth.GetAdminStats(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not load user stats")
		return
	}
	jobStats, err := s.jobs.Stats(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not load job stats")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"users":          userStats,
		"jobs":           jobStats,
		"dbDialect":      s.db.Dialect,
		"storageBackend": s.cfg.StorageBackend,
		"maxConcurrent":  s.jobs.MaxConcurrent(),
	})
}

func (s *Server) handleAdminListUsers(w http.ResponseWriter, r *http.Request, _ auth.User) {
	users, err := s.auth.ListUsers(r.Context(), 200)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not list users")
		return
	}
	if users == nil {
		users = []auth.AdminUser{}
	}
	writeJSON(w, http.StatusOK, users)
}

func (s *Server) handleAdminAdjustCredits(w http.ResponseWriter, r *http.Request, _ auth.User) {
	var req struct {
		Delta  int    `json:"delta"`
		Reason string `json:"reason"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	if req.Delta == 0 {
		writeError(w, http.StatusBadRequest, "delta must be non-zero")
		return
	}
	updated, err := s.auth.AdjustCredits(r.Context(), r.PathValue("id"), req.Delta, req.Reason)
	if err != nil {
		switch {
		case errors.Is(err, auth.ErrUserNotFound):
			writeError(w, http.StatusNotFound, "user not found")
		case errors.Is(err, auth.ErrInsufficientCredits):
			writeError(w, http.StatusBadRequest, "insufficient credits for deduction")
		default:
			writeError(w, http.StatusInternalServerError, "could not adjust credits")
		}
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

func (s *Server) handleAdminUpdateUser(w http.ResponseWriter, r *http.Request, _ auth.User) {
	var req struct {
		Role     *string `json:"role"`
		Atespace *string `json:"atespace"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	updated, err := s.auth.UpdateUserAdmin(r.Context(), r.PathValue("id"), req.Role, req.Atespace)
	if err != nil {
		switch {
		case errors.Is(err, auth.ErrUserNotFound):
			writeError(w, http.StatusNotFound, "user not found")
		case errors.Is(err, auth.ErrLastAdmin), errors.Is(err, auth.ErrInvalidRole), errors.Is(err, auth.ErrInvalidAtespace):
			writeError(w, http.StatusBadRequest, err.Error())
		default:
			writeError(w, http.StatusInternalServerError, "could not update user")
		}
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

func (s *Server) handleAdminListJobs(w http.ResponseWriter, r *http.Request, _ auth.User) {
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	list, err := s.jobs.ListAll(r.Context(), status, 100)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not list jobs")
		return
	}
	if list == nil {
		list = []jobs.AdminJob{}
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) handleAdminLedger(w http.ResponseWriter, r *http.Request, _ auth.User) {
	entries, err := s.auth.ListAllLedger(r.Context(), 100)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not load ledger")
		return
	}
	if entries == nil {
		entries = []auth.AdminLedgerEntry{}
	}
	writeJSON(w, http.StatusOK, entries)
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
