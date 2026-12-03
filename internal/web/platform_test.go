package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fzzzn/ax-agent-poc/internal/agents"
	"github.com/fzzzn/ax-agent-poc/internal/auth"
	"github.com/fzzzn/ax-agent-poc/internal/axclient"
	"github.com/fzzzn/ax-agent-poc/internal/db"
	"github.com/fzzzn/ax-agent-poc/internal/jobs"
	"github.com/fzzzn/ax-agent-poc/internal/storage"
	"github.com/fzzzn/ax-agent-poc/internal/substrate"
	"github.com/fzzzn/ax-agent-poc/internal/threads"
)

type stubControlPlane struct {
	workspaces []axclient.AXWorkspace
	gateways   []axclient.AXGateway
	models     []axclient.AXModel
	tasks      []axclient.AXTaskSummary
}

func (s *stubControlPlane) ListWorkspaces(_ context.Context, _ string) ([]axclient.AXWorkspace, error) {
	return s.workspaces, nil
}
func (s *stubControlPlane) GetWorkspace(_ context.Context, _, name string) (axclient.AXWorkspace, error) {
	return axclient.AXWorkspace{Name: name, Atespace: "default", Phase: "Ready"}, nil
}
func (s *stubControlPlane) ApplyWorkspace(_ context.Context, ws axclient.AXWorkspace) (axclient.AXWorkspace, error) {
	s.workspaces = append(s.workspaces, ws)
	return ws, nil
}
func (s *stubControlPlane) DeleteWorkspace(_ context.Context, _, _ string) error { return nil }
func (s *stubControlPlane) ListGateways(_ context.Context, _ string) ([]axclient.AXGateway, error) {
	return s.gateways, nil
}
func (s *stubControlPlane) GetGateway(_ context.Context, _, name string) (axclient.AXGateway, error) {
	return axclient.AXGateway{Name: name, Atespace: "default"}, nil
}
func (s *stubControlPlane) ApplyGateway(_ context.Context, gw axclient.AXGateway) (axclient.AXGateway, error) {
	s.gateways = append(s.gateways, gw)
	return gw, nil
}
func (s *stubControlPlane) DeleteGateway(_ context.Context, _, _ string) error { return nil }
func (s *stubControlPlane) ListModels(_ context.Context, _ string) ([]axclient.AXModel, error) {
	return s.models, nil
}
func (s *stubControlPlane) GetModel(_ context.Context, _, name string) (axclient.AXModel, error) {
	return axclient.AXModel{Name: name, Atespace: "default"}, nil
}
func (s *stubControlPlane) ApplyModel(_ context.Context, m axclient.AXModel) (axclient.AXModel, error) {
	s.models = append(s.models, m)
	return m, nil
}
func (s *stubControlPlane) DeleteModel(_ context.Context, _, _ string) error { return nil }
func (s *stubControlPlane) ListTasks(_ context.Context, _ string) ([]axclient.AXTaskSummary, error) {
	return s.tasks, nil
}
func (s *stubControlPlane) GetTaskDetail(_ context.Context, _, name string) (axclient.AXTaskDetail, error) {
	return axclient.AXTaskDetail{Name: name, Atespace: "default", Actor: name, SPIFFEID: "spiffe://substrate-actor.local/worker-for-actor/default/" + name}, nil
}

type stubSubstrateInspector struct{}

func (s *stubSubstrateInspector) Overview(_ context.Context) (substrate.ClusterOverview, error) {
	return substrate.ClusterOverview{
		Available: true,
		WorkerPools: []substrate.WorkerPoolInfo{
			{Name: "ax-workers", Namespace: "ate-workers", Replicas: 2, ReadyReplicas: 2, Ready: true},
		},
		Credentials: []substrate.CredentialSecretRef{
			{Name: "nine-router-creds", Namespace: "ax-system", Keys: []string{"OPENAI_API_KEY"}, URIs: []string{"ate-secret://k8s.io/default/ax-system/nine-router-creds/OPENAI_API_KEY"}},
		},
	}, nil
}
func (s *stubSubstrateInspector) EgressAudit(_ context.Context, atespace, actor string, _ int) ([]substrate.EgressEvent, error) {
	return []substrate.EgressEvent{
		{Leg: "mitm", Atespace: atespace, Actor: actor, SNI: "ai-api.local.my.id", Status: "200", Allowed: true},
	}, nil
}
func (s *stubSubstrateInspector) CredentialSecrets(_ context.Context) ([]substrate.CredentialSecretRef, error) {
	return nil, nil
}

func TestPlatformAgentsAXAndSubstrateEndpoints(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	database, err := db.Open("", dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if err := database.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	store, err := storage.NewLocal(dir)
	if err != nil {
		t.Fatal(err)
	}
	authSvc := auth.New(database, auth.Config{SignupCredits: 10, SessionTTL: time.Hour, DefaultAtespace: "default"})
	jobMgr, err := jobs.New(jobs.Config{DB: database, Storage: store, MaxConcurrent: 1, Timeout: 5 * time.Second, Runner: &stubRunner{}, Credits: authSvc})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(jobMgr.Close)

	agMgr := agents.NewManager(database)
	if err := agMgr.EnsureDefaults(ctx, "omp-9router", "nine-router", ""); err != nil {
		t.Fatal(err)
	}
	thMgr, err := threads.New(threads.Config{
		DB: database, Storage: store, Sandbox: &stubThreadSandbox{}, Agents: agMgr, Credits: authSvc,
		MaxConcurrent: 2, DefaultWorkspace: "omp-9router", DefaultGateway: "nine-router",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(thMgr.Close)

	srv := New(authSvc, nil, jobMgr, store, database, ServerConfig{
		PublicURL:      "http://example.test",
		Threads:        thMgr,
		Agents:         agMgr,
		AX:             &stubControlPlane{workspaces: []axclient.AXWorkspace{{Name: "omp-9router", Phase: "Ready"}}},
		Substrate:      &stubSubstrateInspector{},
		DefaultAXImage: "ghcr.io/google/ax/ax-runner:latest",
	})
	h := srv.Handler()

	adminCookie := registerUserCookie(t, h, "admin@example.com")
	userCookie := registerUserCookie(t, h, "user@example.com")

	// List seeded agents.
	req := httptest.NewRequest(http.MethodGet, "/api/agents", nil)
	req.AddCookie(userCookie)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "ag-sys-auditor") {
		t.Fatalf("GET /api/agents = %d (%s)", rec.Code, rec.Body.String())
	}

	// Non-admin on default atespace cannot mutate AX workspaces.
	wsReq := httptest.NewRequest(http.MethodPost, "/api/ax/workspaces", strings.NewReader(`{"name":"custom-ws"}`))
	wsReq.Host = "example.test"
	wsReq.Header.Set("Origin", "http://example.test")
	wsReq.AddCookie(userCookie)
	wsRec := httptest.NewRecorder()
	h.ServeHTTP(wsRec, wsReq)
	if wsRec.Code != http.StatusForbidden {
		t.Fatalf("user POST /api/ax/workspaces = %d, want 403", wsRec.Code)
	}

	// Admin can mutate AX workspaces.
	admWsReq := httptest.NewRequest(http.MethodPost, "/api/ax/workspaces", strings.NewReader(`{"name":"custom-ws"}`))
	admWsReq.Host = "example.test"
	admWsReq.Header.Set("Origin", "http://example.test")
	admWsReq.AddCookie(adminCookie)
	admWsRec := httptest.NewRecorder()
	h.ServeHTTP(admWsRec, admWsReq)
	if admWsRec.Code != http.StatusCreated {
		t.Fatalf("admin POST /api/ax/workspaces = %d (%s)", admWsRec.Code, admWsRec.Body.String())
	}

	// Create thread bound to system agent and fetch /runtime.
	thReq := httptest.NewRequest(http.MethodPost, "/api/threads", strings.NewReader(`{"agentId":"ag-sys-auditor"}`))
	thReq.Host = "example.test"
	thReq.Header.Set("Origin", "http://example.test")
	thReq.AddCookie(userCookie)
	thRec := httptest.NewRecorder()
	h.ServeHTTP(thRec, thReq)
	if thRec.Code != http.StatusCreated {
		t.Fatalf("POST /api/threads = %d (%s)", thRec.Code, thRec.Body.String())
	}
	var th threads.Thread
	_ = json.Unmarshal(thRec.Body.Bytes(), &th)
	if th.AgentID != "ag-sys-auditor" || th.AXWorkspace != "omp-9router" || th.MemoryLimit != "1Gi" {
		t.Fatalf("unexpected agent-bound thread: %+v", th)
	}

	rtReq := httptest.NewRequest(http.MethodGet, "/api/threads/"+th.ID+"/runtime", nil)
	rtReq.AddCookie(userCookie)
	rtRec := httptest.NewRecorder()
	h.ServeHTTP(rtRec, rtReq)
	if rtRec.Code != http.StatusOK || !strings.Contains(rtRec.Body.String(), "spiffe://substrate-actor.local") {
		t.Fatalf("GET /api/threads/{id}/runtime = %d (%s)", rtRec.Code, rtRec.Body.String())
	}

	// Substrate overview.
	ovReq := httptest.NewRequest(http.MethodGet, "/api/substrate/overview", nil)
	ovReq.AddCookie(userCookie)
	ovRec := httptest.NewRecorder()
	h.ServeHTTP(ovRec, ovReq)
	if ovRec.Code != http.StatusOK || !strings.Contains(ovRec.Body.String(), "ax-workers") {
		t.Fatalf("GET /api/substrate/overview = %d (%s)", ovRec.Code, ovRec.Body.String())
	}
}
