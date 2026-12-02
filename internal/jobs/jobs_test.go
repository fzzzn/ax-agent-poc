package jobs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fzzzn/ax-agent-poc/internal/axclient"
	"github.com/fzzzn/ax-agent-poc/internal/db"
	"github.com/fzzzn/ax-agent-poc/internal/storage"
)

type memCredits struct {
	mu       sync.Mutex
	balances map[string]int
}

var errNoCredits = errors.New("no credits")

func (c *memCredits) DeductCredit(_ context.Context, userID, _ string, n int, _ string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.balances[userID] < n {
		return errNoCredits
	}
	c.balances[userID] -= n
	return nil
}

func (c *memCredits) RefundCredit(_ context.Context, userID, _ string, n int, _ string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.balances[userID] += n
	return nil
}

func (c *memCredits) balance(userID string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.balances[userID]
}

type fakeRunner struct {
	mu          sync.Mutex
	inflight    int
	maxInflight int
	runDelay    time.Duration
	failRun     bool
	artifact    string
	lastSpec    axclient.TaskSpec
	seedHasFile bool
	exported    []string
	deleted     []string
}

var _ axclient.Runner = (*fakeRunner)(nil)

func (f *fakeRunner) RunTask(ctx context.Context, spec axclient.TaskSpec) error {
	var seedFound bool
	if spec.SeedDir != "" {
		if _, err := os.Stat(filepath.Join(spec.SeedDir, "index.html")); err == nil {
			seedFound = true
		}
	}
	f.mu.Lock()
	f.lastSpec = spec
	f.seedHasFile = seedFound
	if f.failRun {
		f.mu.Unlock()
		return errors.New("sandbox refused task")
	}
	f.inflight++
	if f.inflight > f.maxInflight {
		f.maxInflight = f.inflight
	}
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.inflight--
		f.mu.Unlock()
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(f.runDelay):
	}
	return nil
}

func (f *fakeRunner) CheckDone(ctx context.Context, atespace, name string) (bool, int, error) {
	return true, 0, nil
}

func (f *fakeRunner) ReadLogs(ctx context.Context, atespace, name string) ([]string, error) {
	return []string{"fake log line"}, nil
}

func (f *fakeRunner) ExportArtifacts(ctx context.Context, atespace, name, destDir string) ([]string, error) {
	f.mu.Lock()
	f.exported = append(f.exported, name)
	f.mu.Unlock()
	if f.artifact == "" {
		return nil, nil
	}
	dst := filepath.Join(destDir, f.artifact)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(dst, []byte("<!doctype html><title>fixture</title>"), 0o644); err != nil {
		return nil, err
	}
	return []string{f.artifact}, nil
}

func (f *fakeRunner) DeleteTask(ctx context.Context, atespace, name string) error {
	f.mu.Lock()
	f.deleted = append(f.deleted, name)
	f.mu.Unlock()
	return nil
}

func newTestDeps(t *testing.T) (*db.DB, storage.Store) {
	t.Helper()
	dir := t.TempDir()
	database, err := db.Open("", dir)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if err := database.Migrate(context.Background()); err != nil {
		t.Fatalf("db.Migrate: %v", err)
	}
	// Seed test users so foreign keys on jobs pass.
	now := time.Now().UTC().Format(time.RFC3339Nano)
	for _, uid := range []string{"u1", "u2"} {
		_, err := database.ExecContext(context.Background(),
			`INSERT INTO users (id, email, name, atespace, credits, role, created_at, updated_at) VALUES (?, ?, ?, 'default', 10, 'user', ?, ?)`,
			uid, uid+"@example.com", uid, now, now)
		if err != nil {
			t.Fatalf("seed user %s: %v", uid, err)
		}
	}
	store, err := storage.NewLocal(dir)
	if err != nil {
		t.Fatalf("storage.NewLocal: %v", err)
	}
	return database, store
}

func newManager(t *testing.T, database *db.DB, store storage.Store, runner axclient.Runner, credits CreditStore, max int) *Manager {
	t.Helper()
	mgr, err := New(Config{
		DB:            database,
		Storage:       store,
		MaxConcurrent: max,
		Timeout:       5 * time.Second,
		PollInterval:  10 * time.Millisecond,
		Workspace:     "omp-9router",
		Gateway:       "nine-router",
		Model:         "test-model",
		Runner:        runner,
		Credits:       credits,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(mgr.Close)
	return mgr
}

func waitStatus(t *testing.T, mgr *Manager, id string, want Status) Job {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		job, ok := mgr.Get(context.Background(), id)
		if ok && job.Status == want {
			return job
		}
		time.Sleep(5 * time.Millisecond)
	}
	job, _ := mgr.Get(context.Background(), id)
	t.Fatalf("job %s status = %q, want %q", id, job.Status, want)
	return Job{}
}

func waitDeleted(t *testing.T, runner *fakeRunner, id string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		runner.mu.Lock()
		found := false
		for _, name := range runner.deleted {
			if name == id {
				found = true
				break
			}
		}
		runner.mu.Unlock()
		if found {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("DeleteTask not called for %s", id)
}

func TestQueueConcurrencyLifecycle(t *testing.T) {
	database, store := newTestDeps(t)
	credits := &memCredits{balances: map[string]int{"u1": 10}}
	runner := &fakeRunner{runDelay: 80 * time.Millisecond, artifact: "index.html"}
	mgr := newManager(t, database, store, runner, credits, 2)
	ctx := context.Background()

	var ids []string
	for range 4 {
		job, err := mgr.Submit(ctx, "u1", "default", "landing-page", "make a page", "")
		if err != nil {
			t.Fatalf("Submit: %v", err)
		}
		ids = append(ids, job.ID)
	}
	for _, id := range ids {
		job := waitStatus(t, mgr, id, StatusCompleted)
		if job.ExitCode != 0 || len(job.Logs) == 0 || len(job.Files) != 1 || job.Files[0] != "index.html" {
			t.Fatalf("unexpected job: %+v", job)
		}
		if ok, err := store.Exists(ctx, id, "index.html"); err != nil || !ok {
			t.Fatalf("artifact not stored: %v, %v", ok, err)
		}
	}
	if got := credits.balance("u1"); got != 6 {
		t.Fatalf("credits = %d, want 6", got)
	}
	for _, id := range ids {
		waitDeleted(t, runner, id)
	}

	runner.mu.Lock()
	maxInflight := runner.maxInflight
	runner.mu.Unlock()
	if maxInflight != 2 {
		t.Fatalf("max inflight = %d, want 2", maxInflight)
	}
}

func TestRunTaskFailureRefunds(t *testing.T) {
	database, store := newTestDeps(t)
	credits := &memCredits{balances: map[string]int{"u1": 3}}
	runner := &fakeRunner{failRun: true}
	mgr := newManager(t, database, store, runner, credits, 1)

	job, err := mgr.Submit(context.Background(), "u1", "default", "custom-task", "hello", "")
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	finished := waitStatus(t, mgr, job.ID, StatusFailed)
	if finished.Error == "" {
		t.Fatal("failure reason missing")
	}
	if got := credits.balance("u1"); got != 3 {
		t.Fatalf("credits after failure = %d, want 3 (refunded)", got)
	}
	waitDeleted(t, runner, job.ID)
}

func TestSubmitRejectsInsufficientCreditsAndInvalidRepo(t *testing.T) {
	database, store := newTestDeps(t)
	mgr := newManager(t, database, store, &fakeRunner{}, &memCredits{balances: map[string]int{"u1": 0}}, 1)
	if _, err := mgr.Submit(context.Background(), "u1", "default", "custom-task", "hi", ""); !errors.Is(err, errNoCredits) {
		t.Fatalf("Submit error = %v, want errNoCredits", err)
	}

	database2, store2 := newTestDeps(t)
	mgr2 := newManager(t, database2, store2, &fakeRunner{}, &memCredits{balances: map[string]int{"u1": 5}}, 1)
	if _, err := mgr2.Submit(context.Background(), "u1", "default", "repo-review", "fix", "http://example.com/repo.git"); !errors.Is(err, ErrInvalidRepoURL) {
		t.Fatalf("Submit error = %v, want ErrInvalidRepoURL", err)
	}
}

func TestRecoveryRefundsInterruptedJobs(t *testing.T) {
	database, store := newTestDeps(t)
	ctx := context.Background()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := database.ExecContext(ctx,
		`INSERT INTO jobs (id, user_id, template_id, status, prompt, credits_charged, created_at) VALUES ('af-stale', 'u1', 'landing-page', 'running', 'p', 1, ?)`,
		now)
	if err != nil {
		t.Fatal(err)
	}
	credits := &memCredits{balances: map[string]int{"u1": 4}}
	mgr := newManager(t, database, store, &fakeRunner{}, credits, 1)

	got, ok := mgr.Get(ctx, "af-stale")
	if !ok || got.Status != StatusFailed || got.CreditsCharged != 0 {
		t.Fatalf("recovered job = %+v, ok=%v", got, ok)
	}
	if credits.balance("u1") != 5 {
		t.Fatalf("credits = %d, want 5 after crash refund", credits.balance("u1"))
	}
}

func TestBuildPromptTemplates(t *testing.T) {
	cases := []struct {
		name string
		item queuedJob
		want []string
	}{
		{
			name: "landing-page",
			item: queuedJob{templateID: "landing-page", prompt: "coffee shop site"},
			want: []string{"/workspace/index.html", "coffee shop site"},
		},
		{
			name: "repo-review",
			item: queuedJob{templateID: "repo-review", repoURL: "https://github.com/org/repo.git", prompt: "fix bug"},
			want: []string{"https://github.com/org/repo.git", "/workspace/repo", "/workspace/changes.patch", "fix bug"},
		},
		{
			name: "custom-task",
			item: queuedJob{templateID: "custom-task", prompt: "write script"},
			want: []string{"/workspace", "write script"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := buildPrompt(tc.item)
			for _, sub := range tc.want {
				if !strings.Contains(got, sub) {
					t.Fatalf("buildPrompt(%q) = %q, missing %q", tc.name, got, sub)
				}
			}
		})
	}
}

func TestSubmitFollowUpSeedsFromParent(t *testing.T) {
	database, store := newTestDeps(t)
	credits := &memCredits{balances: map[string]int{"u1": 5}}
	runner := &fakeRunner{runDelay: 60 * time.Millisecond, artifact: "index.html"}
	mgr := newManager(t, database, store, runner, credits, 1)
	ctx := context.Background()

	parent, err := mgr.Submit(ctx, "u1", "default", "landing-page", "initial site", "")
	if err != nil {
		t.Fatalf("Submit parent: %v", err)
	}
	if _, err := mgr.SubmitFollowUp(ctx, "u1", "default", parent.ID, "while active"); !errors.Is(err, ErrParentActive) {
		t.Fatalf("SubmitFollowUp while active = %v, want ErrParentActive", err)
	}
	if _, err := mgr.SubmitFollowUp(ctx, "u2", "default", parent.ID, "wrong user"); !errors.Is(err, ErrParentNotFound) {
		t.Fatalf("SubmitFollowUp cross-user = %v, want ErrParentNotFound", err)
	}

	waitStatus(t, mgr, parent.ID, StatusCompleted)

	child, err := mgr.SubmitFollowUp(ctx, "u1", "default", parent.ID, "make header blue")
	if err != nil {
		t.Fatalf("SubmitFollowUp: %v", err)
	}
	waitStatus(t, mgr, child.ID, StatusCompleted)

	runner.mu.Lock()
	seedHasFile := runner.seedHasFile
	lastSpec := runner.lastSpec
	runner.mu.Unlock()

	if !seedHasFile {
		t.Fatal("expected SeedDir to contain parent index.html")
	}
	if !strings.Contains(lastSpec.Prompt, "previous iteration") || !strings.Contains(lastSpec.Prompt, "make header blue") {
		t.Fatalf("follow-up prompt = %q", lastSpec.Prompt)
	}
	if got := credits.balance("u1"); got != 3 {
		t.Fatalf("credits = %d, want 3", got)
	}
}
