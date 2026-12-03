package threads

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/fzzzn/ax-agent-poc/internal/auth"
	"github.com/fzzzn/ax-agent-poc/internal/axclient"
	"github.com/fzzzn/ax-agent-poc/internal/db"
	"github.com/fzzzn/ax-agent-poc/internal/llm"
	"github.com/fzzzn/ax-agent-poc/internal/storage"
)

type stubSandbox struct {
	mu        sync.Mutex
	ensured   []string
	suspended []string
	resumed   []string
	deleted   []string
	synced    []string
}

func (s *stubSandbox) EnsureIdleTask(_ context.Context, spec axclient.IdleTaskSpec) error {
	s.mu.Lock()
	s.ensured = append(s.ensured, spec.Name)
	s.mu.Unlock()
	return nil
}
func (s *stubSandbox) SuspendTask(_ context.Context, _, name string) error {
	s.mu.Lock()
	s.suspended = append(s.suspended, name)
	s.mu.Unlock()
	return nil
}
func (s *stubSandbox) ResumeTask(_ context.Context, _, name string) error {
	s.mu.Lock()
	s.resumed = append(s.resumed, name)
	s.mu.Unlock()
	return nil
}
func (s *stubSandbox) GetTaskState(_ context.Context, _, _ string) (string, error) {
	return "Running", nil
}
func (s *stubSandbox) ExecTool(_ context.Context, _, _ string, req axclient.ToolRPCRequest) (axclient.ToolRPCResponse, error) {
	return axclient.ToolRPCResponse{OK: true, Output: req.Path}, nil
}
func (s *stubSandbox) RunOMPTurn(_ context.Context, _, _, _, _ string, _ func(string)) (string, error) {
	return "", nil
}
func (s *stubSandbox) SyncFilesToWorkspace(_ context.Context, _, name, _ string) error {
	s.mu.Lock()
	s.synced = append(s.synced, name)
	s.mu.Unlock()
	return nil
}
func (s *stubSandbox) ExportArtifacts(_ context.Context, _, _ string, destDir string) ([]string, error) {
	if err := os.WriteFile(filepath.Join(destDir, "index.html"), []byte("<h1>hi</h1>"), 0o644); err != nil {
		return nil, err
	}
	return []string{"index.html"}, nil
}
func (s *stubSandbox) DeleteTask(_ context.Context, _, name string) error {
	s.mu.Lock()
	s.deleted = append(s.deleted, name)
	s.mu.Unlock()
	return nil
}

func setupThreadsTest(t *testing.T, maxConcurrent, idleSuspendSec int) (*Manager, *auth.Service, *stubSandbox, auth.User) {
	t.Helper()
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
	user, err := authSvc.Register(ctx, "dev@example.com", "password123", "Dev")
	if err != nil {
		t.Fatal(err)
	}

	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Hello back!\"}}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":3}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(mockLLM.Close)

	reg := llm.NewRegistry(llm.RegistryConfig{
		DB: database,
		EnvProviders: []llm.ProviderConfig{
			{ID: "openai", Name: "OpenAI", Kind: llm.KindOpenAI, BaseURL: mockLLM.URL, APIKey: "k", Models: []string{"m1"}, Enabled: true},
		},
		DefaultModel: "openai/m1",
	})
	sb := &stubSandbox{}
	mgr, err := New(Config{
		DB:             database,
		Storage:        store,
		Sandbox:        sb,
		Registry:       reg,
		Credits:        authSvc,
		MaxConcurrent:  maxConcurrent,
		IdleSuspendSec: idleSuspendSec,
		IdleCheckSec:   60,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Close)
	return mgr, authSvc, sb, user
}

func TestThreadLifecycleLRUEvictionAndLease(t *testing.T) {
	ctx := context.Background()
	mgr, authSvc, sb, user := setupThreadsTest(t, 2, 1)

	th1, err := mgr.Create(ctx, user.ID, CreateInput{Title: "First"})
	if err != nil {
		t.Fatal(err)
	}
	th2, err := mgr.Create(ctx, user.ID, CreateInput{Title: "Second"})
	if err != nil {
		t.Fatal(err)
	}
	th3, err := mgr.Create(ctx, user.ID, CreateInput{Title: "Third"})
	if err != nil {
		t.Fatal(err)
	}

	// Send turn on th1 -> wakes th1, deducts 1 credit, stores assistant reply + exported index.html.
	_, asst, err := mgr.SendMessage(ctx, user, th1.ID, SendMessageInput{Content: "Build page"})
	if err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		msgs, _ := mgr.ListMessages(ctx, th1.ID)
		if len(msgs) == 2 && msgs[1].ID == asst.ID && msgs[1].Status == "completed" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	msgs, _ := mgr.ListMessages(ctx, th1.ID)
	if len(msgs) != 2 || msgs[1].Content != "Hello back!" || msgs[1].InputTokens != 5 {
		t.Fatalf("unexpected messages: %+v", msgs)
	}
	updatedUser, _ := authSvc.GetUserByID(ctx, user.ID)
	if updatedUser.Credits != 9 {
		t.Fatalf("credits = %d, want 9", updatedUser.Credits)
	}

	// Wake th2 (now 2/2 slots full: th1, th2), then wake th3 -> LRU th1 must be suspended!
	if _, err := mgr.Wake(ctx, user.ID, th2.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Wake(ctx, user.ID, th3.ID); err != nil {
		t.Fatal(err)
	}
	sb.mu.Lock()
	sus := slices.Clone(sb.suspended)
	sb.mu.Unlock()
	if !slices.Contains(sus, th1.ID) {
		t.Fatalf("expected LRU %s to be suspended, got %v", th1.ID, sus)
	}

	// Terminal lease protects th2 from idle auto-suspend while th3 suspends.
	mgr.AcquireTerminalLease(th2.ID)
	time.Sleep(1100 * time.Millisecond)
	mgr.suspendIdleOnce()

	g2, _ := mgr.Get(ctx, th2.ID)
	g3, _ := mgr.Get(ctx, th3.ID)
	if g2.SandboxState != SandboxRunning {
		t.Fatalf("leased thread th2 state = %q, want running", g2.SandboxState)
	}
	if g3.SandboxState != SandboxSuspended {
		t.Fatalf("idle thread th3 state = %q, want suspended", g3.SandboxState)
	}
	mgr.ReleaseTerminalLease(th2.ID)
}

func TestFailedTurnRefundsAndRetryTurn(t *testing.T) {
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
	authSvc := auth.New(database, auth.Config{SignupCredits: 5, SessionTTL: time.Hour})
	user, err := authSvc.Register(ctx, "retry@example.com", "password123", "Retry")
	if err != nil {
		t.Fatal(err)
	}

	calls := 0
	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, `{"error":"upstream rejected"}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Recovered!\"}}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":4,\"completion_tokens\":2}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(mockLLM.Close)

	reg := llm.NewRegistry(llm.RegistryConfig{
		DB: database,
		EnvProviders: []llm.ProviderConfig{
			{ID: "openai", Name: "OpenAI", Kind: llm.KindOpenAI, BaseURL: mockLLM.URL, APIKey: "k", Models: []string{"m1"}, Enabled: true},
		},
		DefaultModel: "openai/m1",
	})
	mgr, err := New(Config{
		DB: database, Storage: store, Sandbox: &stubSandbox{}, Registry: reg, Credits: authSvc, MaxConcurrent: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Close)

	th, err := mgr.Create(ctx, user.ID, CreateInput{Title: "Retryable"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := mgr.SendMessage(ctx, user, th.ID, SendMessageInput{Content: "fix bug"}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		msgs, _ := mgr.ListMessages(ctx, th.ID)
		if len(msgs) == 2 && msgs[1].Status == "failed" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Failed turn must refund the credit back to 5.
	uAfterFail, _ := authSvc.GetUserByID(ctx, user.ID)
	if uAfterFail.Credits != 5 {
		t.Fatalf("credits after failed turn = %d, want 5", uAfterFail.Credits)
	}

	// RetryTurn replaces the failed assistant message without duplicating user message.
	if _, _, err := mgr.RetryTurn(ctx, uAfterFail, th.ID, SendMessageInput{}); err != nil {
		t.Fatalf("RetryTurn: %v", err)
	}
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		msgs, _ := mgr.ListMessages(ctx, th.ID)
		if len(msgs) == 2 && msgs[1].Status == "completed" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	msgs, _ := mgr.ListMessages(ctx, th.ID)
	if len(msgs) != 2 || msgs[0].Content != "fix bug" || msgs[1].Content != "Recovered!" {
		t.Fatalf("unexpected messages after retry: %+v", msgs)
	}
	uAfterRetry, _ := authSvc.GetUserByID(ctx, user.ID)
	if uAfterRetry.Credits != 4 {
		t.Fatalf("credits after retry = %d, want 4", uAfterRetry.Credits)
	}
}
