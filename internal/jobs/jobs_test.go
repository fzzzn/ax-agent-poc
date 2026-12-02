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
)

type memCredits struct {
	mu       sync.Mutex
	balances map[string]int
}

var errNoCredits = errors.New("no credits")

func (c *memCredits) DeductCredit(key string, n int) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.balances[key] < n {
		return errNoCredits
	}
	c.balances[key] -= n
	return nil
}

func (c *memCredits) RefundCredit(key string, n int) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.balances[key] += n
	return nil
}

func (c *memCredits) balance(key string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.balances[key]
}

type fakeRunner struct {
	mu          sync.Mutex
	inflight    int
	maxInflight int
	runDelay    time.Duration
	failRun     bool
	artifact    string
	lastSpec    axclient.TaskSpec
	exported    []string
	deleted     []string
}

var _ axclient.Runner = (*fakeRunner)(nil)

func (f *fakeRunner) RunTask(ctx context.Context, spec axclient.TaskSpec) error {
	f.mu.Lock()
	f.lastSpec = spec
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

func newManager(t *testing.T, dir string, runner axclient.Runner, credits CreditStore, max int) *Manager {
	t.Helper()
	mgr, err := New(Config{
		DataDir:       dir,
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
		job, ok := mgr.Get(id)
		if ok && job.Status == want {
			return job
		}
		time.Sleep(5 * time.Millisecond)
	}
	job, _ := mgr.Get(id)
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
	dir := t.TempDir()
	credits := &memCredits{balances: map[string]int{"key": 10}}
	runner := &fakeRunner{runDelay: 80 * time.Millisecond, artifact: "index.html"}
	mgr := newManager(t, dir, runner, credits, 2)

	var ids []string
	for range 4 {
		job, err := mgr.Submit("key", "demo", "default", "landing-page", "make a page", "")
		if err != nil {
			t.Fatalf("Submit: %v", err)
		}
		ids = append(ids, job.ID)
	}
	for _, id := range ids {
		job := waitStatus(t, mgr, id, StatusCompleted)
		if job.ExitCode != 0 {
			t.Fatalf("exit code = %d, want 0", job.ExitCode)
		}
		if len(job.Logs) == 0 {
			t.Fatal("missing logs")
		}
		if len(job.Files) != 1 || job.Files[0] != "index.html" {
			t.Fatalf("files = %v, want [index.html]", job.Files)
		}
		if _, err := os.Stat(filepath.Join(dir, "artifacts", id, "index.html")); err != nil {
			t.Fatalf("artifact not exported: %v", err)
		}
	}
	if got := credits.balance("key"); got != 6 {
		t.Fatalf("credits = %d, want 6", got)
	}
	for _, id := range ids {
		waitDeleted(t, runner, id)
	}

	runner.mu.Lock()
	maxInflight := runner.maxInflight
	deleted := append([]string(nil), runner.deleted...)
	runner.mu.Unlock()
	if maxInflight > 2 {
		t.Fatalf("max inflight = %d, want <= 2", maxInflight)
	}
	if maxInflight != 2 {
		t.Fatalf("max inflight = %d, want 2 workers busy", maxInflight)
	}
	if len(deleted) != len(ids) {
		t.Fatalf("DeleteTask calls = %d, want %d", len(deleted), len(ids))
	}
	seen := make(map[string]bool, len(deleted))
	for _, id := range deleted {
		seen[id] = true
	}
	for _, id := range ids {
		if !seen[id] {
			t.Fatalf("DeleteTask missing for %s", id)
		}
	}
}

func TestRunTaskFailureRefunds(t *testing.T) {
	dir := t.TempDir()
	credits := &memCredits{balances: map[string]int{"key": 3}}
	runner := &fakeRunner{failRun: true}
	mgr := newManager(t, dir, runner, credits, 1)

	job, err := mgr.Submit("key", "demo", "default", "custom-task", "hello", "")
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if got := credits.balance("key"); got != 2 {
		t.Fatalf("credits after submit = %d, want 2", got)
	}
	finished := waitStatus(t, mgr, job.ID, StatusFailed)
	if finished.Error == "" {
		t.Fatal("failure reason missing")
	}
	if got := credits.balance("key"); got != 3 {
		t.Fatalf("credits after failure = %d, want 3 (refunded)", got)
	}
	waitDeleted(t, runner, job.ID)
	runner.mu.Lock()
	deleted := len(runner.deleted)
	runner.mu.Unlock()
	if deleted != 1 {
		t.Fatalf("DeleteTask calls = %d, want 1", deleted)
	}
}

func TestSubmitRejectsInsufficientCredits(t *testing.T) {
	mgr := newManager(t, t.TempDir(), &fakeRunner{}, &memCredits{balances: map[string]int{"key": 0}}, 1)
	if _, err := mgr.Submit("key", "demo", "default", "custom-task", "hi", ""); !errors.Is(err, errNoCredits) {
		t.Fatalf("Submit error = %v, want errNoCredits", err)
	}
}

func TestRejectsInvalidRepoURL(t *testing.T) {
	mgr := newManager(t, t.TempDir(), &fakeRunner{}, &memCredits{balances: map[string]int{"key": 5}}, 1)
	if _, err := mgr.Submit("key", "demo", "default", "repo-review", "fix", "http://example.com/repo.git"); !errors.Is(err, ErrInvalidRepoURL) {
		t.Fatalf("Submit error = %v, want ErrInvalidRepoURL", err)
	}
	if got := mgr.List("demo"); len(got) != 0 {
		t.Fatalf("jobs = %d, want 0", len(got))
	}
}

func TestPersistenceReload(t *testing.T) {
	dir := t.TempDir()
	credits := &memCredits{balances: map[string]int{"key": 2}}
	first := newManager(t, dir, &fakeRunner{artifact: "index.html"}, credits, 1)

	job, err := first.Submit("key", "demo", "default", "landing-page", "page", "")
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	waitStatus(t, first, job.ID, StatusCompleted)
	first.Close()

	second, err := New(Config{
		DataDir:       dir,
		MaxConcurrent: 1,
		Timeout:       time.Second,
		PollInterval:  time.Millisecond,
		Runner:        &fakeRunner{},
		Credits:       credits,
	})
	if err != nil {
		t.Fatalf("reload New: %v", err)
	}
	t.Cleanup(second.Close)

	reloaded, ok := second.Get(job.ID)
	if !ok {
		t.Fatal("job missing after reload")
	}
	if reloaded.Status != StatusCompleted {
		t.Fatalf("reloaded status = %q, want %q", reloaded.Status, StatusCompleted)
	}
	if len(second.List("demo")) != 1 {
		t.Fatalf("listed jobs = %d, want 1", len(second.List("demo")))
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
	dir := t.TempDir()
	credits := &memCredits{balances: map[string]int{"key": 5}}
	runner := &fakeRunner{runDelay: 60 * time.Millisecond, artifact: "index.html"}
	mgr := newManager(t, dir, runner, credits, 1)

	parent, err := mgr.Submit("key", "demo", "default", "landing-page", "initial site", "")
	if err != nil {
		t.Fatalf("Submit parent: %v", err)
	}
	if _, err := mgr.SubmitFollowUp("key", "demo", "default", parent.ID, "while active"); !errors.Is(err, ErrParentActive) {
		t.Fatalf("SubmitFollowUp while active = %v, want ErrParentActive", err)
	}
	if _, err := mgr.SubmitFollowUp("key", "other-tenant", "default", parent.ID, "wrong tenant"); !errors.Is(err, ErrParentNotFound) {
		t.Fatalf("SubmitFollowUp cross-tenant = %v, want ErrParentNotFound", err)
	}
	if _, err := mgr.SubmitFollowUp("key", "demo", "default", "af-missing", "nope"); !errors.Is(err, ErrParentNotFound) {
		t.Fatalf("SubmitFollowUp missing = %v, want ErrParentNotFound", err)
	}

	waitStatus(t, mgr, parent.ID, StatusCompleted)

	child, err := mgr.SubmitFollowUp("key", "demo", "default", parent.ID, "make header blue")
	if err != nil {
		t.Fatalf("SubmitFollowUp: %v", err)
	}
	if child.ParentJobID != parent.ID {
		t.Fatalf("child.ParentJobID = %q, want %q", child.ParentJobID, parent.ID)
	}
	doneChild := waitStatus(t, mgr, child.ID, StatusCompleted)
	if doneChild.ParentJobID != parent.ID {
		t.Fatalf("completed child.ParentJobID = %q, want %q", doneChild.ParentJobID, parent.ID)
	}

	runner.mu.Lock()
	lastSpec := runner.lastSpec
	runner.mu.Unlock()

	wantSeed := filepath.Join(dir, "artifacts", parent.ID)
	if lastSpec.SeedDir != wantSeed {
		t.Fatalf("SeedDir = %q, want %q", lastSpec.SeedDir, wantSeed)
	}
	if !strings.Contains(lastSpec.Prompt, "previous iteration") || !strings.Contains(lastSpec.Prompt, "make header blue") {
		t.Fatalf("follow-up prompt = %q, missing expected iteration instructions", lastSpec.Prompt)
	}
	if got := credits.balance("key"); got != 3 {
		t.Fatalf("credits = %d, want 3", got)
	}
}
