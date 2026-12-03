package web

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fzzzn/ax-agent-poc/internal/auth"
	"github.com/fzzzn/ax-agent-poc/internal/axclient"
	"github.com/fzzzn/ax-agent-poc/internal/crypto"
	"github.com/fzzzn/ax-agent-poc/internal/db"
	"github.com/fzzzn/ax-agent-poc/internal/jobs"
	"github.com/fzzzn/ax-agent-poc/internal/llm"
	"github.com/fzzzn/ax-agent-poc/internal/storage"
	"github.com/fzzzn/ax-agent-poc/internal/threads"
)

type stubThreadSandbox struct{}

func (s *stubThreadSandbox) EnsureIdleTask(_ context.Context, _ axclient.IdleTaskSpec) error {
	return nil
}
func (s *stubThreadSandbox) SuspendTask(_ context.Context, _, _ string) error { return nil }
func (s *stubThreadSandbox) ResumeTask(_ context.Context, _, _ string) error  { return nil }
func (s *stubThreadSandbox) GetTaskState(_ context.Context, _, _ string) (string, error) {
	return "Running", nil
}
func (s *stubThreadSandbox) ExecTool(_ context.Context, _, _ string, req axclient.ToolRPCRequest) (axclient.ToolRPCResponse, error) {
	return axclient.ToolRPCResponse{OK: true, Output: req.Path}, nil
}
func (s *stubThreadSandbox) RunOMPTurn(_ context.Context, _, _, _, _ string, _ func(string)) (string, error) {
	return "", nil
}
func (s *stubThreadSandbox) SyncFilesToWorkspace(_ context.Context, _, _, _ string) error {
	return nil
}
func (s *stubThreadSandbox) ExportArtifacts(_ context.Context, _, _ string, destDir string) ([]string, error) {
	if err := os.MkdirAll(filepath.Join(destDir, "assets"), 0o755); err != nil {
		return nil, err
	}
	_ = os.WriteFile(filepath.Join(destDir, "index.html"), []byte(`<link rel="stylesheet" href="assets/site.css"><h1>Thread App</h1>`), 0o644)
	_ = os.WriteFile(filepath.Join(destDir, "assets", "site.css"), []byte(`body{margin:0}`), 0o644)
	return []string{"assets/site.css", "index.html"}, nil
}
func (s *stubThreadSandbox) DeleteTask(_ context.Context, _, _ string) error { return nil }

func TestThreadsProvidersAndWorkspaceFilesAPI(t *testing.T) {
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
	authSvc := auth.New(database, auth.Config{SignupCredits: 10, SessionTTL: time.Hour})

	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Built app.\"}}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":8,\"completion_tokens\":4}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(mockLLM.Close)

	key := make([]byte, 32)
	_, _ = rand.Read(key)
	box, _ := crypto.New(key)

	reg := llm.NewRegistry(llm.RegistryConfig{
		DB:  database,
		Box: box,
		EnvProviders: []llm.ProviderConfig{
			{ID: "openai", Name: "OpenAI", Kind: llm.KindOpenAI, BaseURL: mockLLM.URL, APIKey: "k", Models: []string{"m1"}, Enabled: true},
		},
		DefaultModel: "openai/m1",
	})

	jobMgr, err := jobs.New(jobs.Config{
		DB: database, Storage: store, MaxConcurrent: 1, Timeout: 5 * time.Second,
		Runner: &stubRunner{}, Credits: authSvc,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(jobMgr.Close)

	thMgr, err := threads.New(threads.Config{
		DB: database, Storage: store, Sandbox: &stubThreadSandbox{}, Registry: reg, Credits: authSvc, MaxConcurrent: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(thMgr.Close)

	srv := New(authSvc, nil, jobMgr, store, database, ServerConfig{
		PublicURL:      "http://example.test",
		StorageBackend: "volume",
		Threads:        thMgr,
		LLM:            reg,
	})
	h := srv.Handler()

	// First registered user is auto-admin.
	adminCookie := registerUserCookie(t, h, "admin@example.com")
	bobCookie := registerUserCookie(t, h, "bob@example.com")

	// Admin creates a DB provider; Bob gets 403.
	provBody := `{"id":"local","name":"Local LLM","kind":"openai","baseUrl":"` + mockLLM.URL + `","apiKey":"sk-local","models":["qwen"],"enabled":true}`
	bobProvReq := httptest.NewRequest(http.MethodPost, "/api/admin/providers", strings.NewReader(provBody))
	bobProvReq.Host = "example.test"
	bobProvReq.Header.Set("Origin", "http://example.test")
	bobProvReq.AddCookie(bobCookie)
	bobProvRec := httptest.NewRecorder()
	h.ServeHTTP(bobProvRec, bobProvReq)
	if bobProvRec.Code != http.StatusForbidden {
		t.Fatalf("bob POST /api/admin/providers = %d, want 403", bobProvRec.Code)
	}

	admProvReq := httptest.NewRequest(http.MethodPost, "/api/admin/providers", strings.NewReader(provBody))
	admProvReq.Host = "example.test"
	admProvReq.Header.Set("Origin", "http://example.test")
	admProvReq.AddCookie(adminCookie)
	admProvRec := httptest.NewRecorder()
	h.ServeHTTP(admProvRec, admProvReq)
	if admProvRec.Code != http.StatusCreated {
		t.Fatalf("admin POST /api/admin/providers = %d (%s)", admProvRec.Code, admProvRec.Body.String())
	}

	// /api/models lists both env & DB models.
	modReq := httptest.NewRequest(http.MethodGet, "/api/models", nil)
	modReq.AddCookie(adminCookie)
	modRec := httptest.NewRecorder()
	h.ServeHTTP(modRec, modReq)
	if modRec.Code != http.StatusOK || !strings.Contains(modRec.Body.String(), "local/qwen") {
		t.Fatalf("GET /api/models = %d %s", modRec.Code, modRec.Body.String())
	}

	// Create thread & send message.
	crReq := httptest.NewRequest(http.MethodPost, "/api/threads", strings.NewReader(`{"title":"My App","engine":"builtin"}`))
	crReq.Host = "example.test"
	crReq.Header.Set("Origin", "http://example.test")
	crReq.AddCookie(adminCookie)
	crRec := httptest.NewRecorder()
	h.ServeHTTP(crRec, crReq)
	if crRec.Code != http.StatusCreated {
		t.Fatalf("POST /api/threads = %d (%s)", crRec.Code, crRec.Body.String())
	}
	var th threads.Thread
	_ = json.Unmarshal(crRec.Body.Bytes(), &th)

	msgReq := httptest.NewRequest(http.MethodPost, "/api/threads/"+th.ID+"/messages", strings.NewReader(`{"content":"build app"}`))
	msgReq.Host = "example.test"
	msgReq.Header.Set("Origin", "http://example.test")
	msgReq.AddCookie(adminCookie)
	msgRec := httptest.NewRecorder()
	h.ServeHTTP(msgRec, msgReq)
	if msgRec.Code != http.StatusCreated {
		t.Fatalf("POST /api/threads/{id}/messages = %d (%s)", msgRec.Code, msgRec.Body.String())
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		msgs, _ := thMgr.ListMessages(ctx, th.ID)
		if len(msgs) == 2 && msgs[1].Status == "completed" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Workspace file tree & CRUD.
	treeReq := httptest.NewRequest(http.MethodGet, "/api/threads/"+th.ID+"/files", nil)
	treeReq.AddCookie(adminCookie)
	treeRec := httptest.NewRecorder()
	h.ServeHTTP(treeRec, treeReq)
	if treeRec.Code != http.StatusOK || !strings.Contains(treeRec.Body.String(), `"assets/site.css"`) {
		t.Fatalf("GET /api/threads/{id}/files = %d %s", treeRec.Code, treeRec.Body.String())
	}

	// Signed thread preview redirect + cookie-less CSS load.
	prevReq := httptest.NewRequest(http.MethodGet, "/threads/"+th.ID+"/preview/index.html", nil)
	prevReq.AddCookie(adminCookie)
	prevRec := httptest.NewRecorder()
	h.ServeHTTP(prevRec, prevReq)
	if prevRec.Code != http.StatusFound {
		t.Fatalf("thread preview redirect = %d, want 302", prevRec.Code)
	}
	loc := prevRec.Header().Get("Location")
	cssReq := httptest.NewRequest(http.MethodGet, strings.TrimSuffix(loc, "index.html")+"assets/site.css", nil)
	cssRec := httptest.NewRecorder()
	h.ServeHTTP(cssRec, cssReq)
	if cssRec.Code != http.StatusOK || cssRec.Body.String() != "body{margin:0}" {
		t.Fatalf("signed thread css = %d %q", cssRec.Code, cssRec.Body.String())
	}

	// Put + Delete file.
	putReq := httptest.NewRequest(http.MethodPut, "/api/threads/"+th.ID+"/files/notes.txt", bytes.NewBufferString(`{"content":"hi"}`))
	putReq.Host = "example.test"
	putReq.Header.Set("Origin", "http://example.test")
	putReq.AddCookie(adminCookie)
	putRec := httptest.NewRecorder()
	h.ServeHTTP(putRec, putReq)
	if putRec.Code != http.StatusOK {
		t.Fatalf("PUT thread file = %d (%s)", putRec.Code, putRec.Body.String())
	}
	delReq := httptest.NewRequest(http.MethodDelete, "/api/threads/"+th.ID+"/files/notes.txt", nil)
	delReq.Host = "example.test"
	delReq.Header.Set("Origin", "http://example.test")
	delReq.AddCookie(adminCookie)
	delRec := httptest.NewRecorder()
	h.ServeHTTP(delRec, delReq)
	if delRec.Code != http.StatusOK {
		t.Fatalf("DELETE thread file = %d (%s)", delRec.Code, delRec.Body.String())
	}

	// Retry on a completed turn returns 400.
	retryReq := httptest.NewRequest(http.MethodPost, "/api/threads/"+th.ID+"/retry", nil)
	retryReq.Host = "example.test"
	retryReq.Header.Set("Origin", "http://example.test")
	retryReq.AddCookie(adminCookie)
	retryRec := httptest.NewRecorder()
	h.ServeHTTP(retryRec, retryReq)
	if retryRec.Code != http.StatusBadRequest {
		t.Fatalf("POST /api/threads/{id}/retry on completed = %d, want 400", retryRec.Code)
	}
}
