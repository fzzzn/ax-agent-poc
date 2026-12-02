// Package jobs implements templates, a persistent FIFO queue, and the sandbox
// job lifecycle (run, poll, export artifacts, clean up).
package jobs

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/fzzzn/ax-agent-poc/internal/axclient"
)

// Status is a job lifecycle state.
type Status string

const (
	StatusQueued    Status = "queued"
	StatusRunning   Status = "running"
	StatusCompleted Status = "completed"
	StatusFailed    Status = "failed"
)

// Field is one form input required by a template.
type Field struct {
	Name        string `json:"name"`
	Label       string `json:"label"`
	Placeholder string `json:"placeholder"`
	Required    bool   `json:"required"`
}

// Template describes a runnable job type.
type Template struct {
	ID          string  `json:"id"`
	Name        string  `json:"name"`
	Description string  `json:"description"`
	CreditCost  int     `json:"creditCost"`
	Fields      []Field `json:"fields"`
}

// Job is a persisted job record.
type Job struct {
	ID             string     `json:"id"`
	Tenant         string     `json:"tenant"`
	TemplateID     string     `json:"templateId"`
	ParentJobID    string     `json:"parentJobId,omitempty"`
	Status         Status     `json:"status"`
	Prompt         string     `json:"prompt"`
	RepoURL        string     `json:"repoUrl,omitempty"`
	AXTaskName     string     `json:"axTaskName,omitempty"`
	ExitCode       int        `json:"exitCode"`
	Error          string     `json:"error,omitempty"`
	Summary        string     `json:"summary,omitempty"`
	Logs           []string   `json:"logs"`
	Files          []string   `json:"files"`
	CreditsCharged int        `json:"creditsCharged"`
	DurationSec    float64    `json:"durationSec,omitempty"`
	CreatedAt      time.Time  `json:"createdAt"`
	StartedAt      *time.Time `json:"startedAt,omitempty"`
	FinishedAt     *time.Time `json:"finishedAt,omitempty"`
}

var templates = []Template{
	{
		ID:          "landing-page",
		Name:        "Landing Page Builder",
		Description: "Build a responsive single-file HTML/CSS landing page in /workspace/index.html",
		CreditCost:  1,
		Fields: []Field{
			{Name: "prompt", Label: "Business & page description", Placeholder: "...", Required: true},
		},
	},
	{
		ID:          "repo-review",
		Name:        "Public GitHub Repo Fixer",
		Description: "Clone a public GitHub repo, fix an issue or review code, and produce a git patch",
		CreditCost:  1,
		Fields: []Field{
			{Name: "repoUrl", Label: "Public GitHub URL", Placeholder: "https://github.com/org/repo.git", Required: true},
			{Name: "prompt", Label: "Task instructions", Placeholder: "...", Required: true},
		},
	},
	{
		ID:          "custom-task",
		Name:        "Custom Sandbox Task",
		Description: "Run any coding or scripting task in an isolated gVisor sandbox",
		CreditCost:  1,
		Fields: []Field{
			{Name: "prompt", Label: "Prompt", Placeholder: "...", Required: true},
		},
	},
}

var templatesByID = func() map[string]Template {
	m := make(map[string]Template, len(templates))
	for _, t := range templates {
		m[t.ID] = t
	}
	return m
}()

// Errors returned by Submit.
var (
	ErrUnknownTemplate = errors.New("jobs: unknown template")
	ErrInvalidRepoURL  = errors.New("jobs: repo url must start with https://github.com/")
	ErrQueueFull       = errors.New("jobs: queue is full")
	ErrParentNotFound  = errors.New("jobs: parent job not found")
	ErrParentActive    = errors.New("jobs: parent job is still running")
)

// CreditStore is the subset of auth.Store the manager needs.
type CreditStore interface {
	DeductCredit(key string, n int) error
	RefundCredit(key string, n int) error
}

// Config wires the manager dependencies and limits.
type Config struct {
	DataDir       string
	MaxConcurrent int
	Timeout       time.Duration
	PollInterval  time.Duration
	Workspace     string
	Gateway       string
	Model         string
	Runner        axclient.Runner
	Credits       CreditStore
}

type queuedJob struct {
	id          string
	apiKey      string
	tenant      string
	atespace    string
	templateID  string
	prompt      string
	repoURL     string
	parentJobID string
}

// Manager owns the queue, workers, and persisted job records.
type Manager struct {
	cfg           Config
	dataDir       string
	poll          time.Duration
	maxConcurrent int
	ctx           context.Context
	cancel        context.CancelFunc
	queue         chan queuedJob
	wg            sync.WaitGroup

	mu    sync.Mutex
	jobs  map[string]*Job
	order []string // creation order
}

// New loads persisted jobs, marks interrupted ones failed, and starts workers.
func New(cfg Config) (*Manager, error) {
	if cfg.Runner == nil {
		return nil, errors.New("jobs: nil runner")
	}
	if cfg.Credits == nil {
		return nil, errors.New("jobs: nil credit store")
	}
	if cfg.DataDir == "" {
		cfg.DataDir = "./data"
	}
	if cfg.MaxConcurrent < 1 {
		cfg.MaxConcurrent = 1
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 3 * time.Minute
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = 2 * time.Second
	}
	if err := os.MkdirAll(filepath.Join(cfg.DataDir, "artifacts"), 0o755); err != nil {
		return nil, fmt.Errorf("jobs: create data dir: %w", err)
	}
	m := &Manager{
		cfg:           cfg,
		dataDir:       cfg.DataDir,
		poll:          cfg.PollInterval,
		maxConcurrent: cfg.MaxConcurrent,
		queue:         make(chan queuedJob, 256),
		jobs:          make(map[string]*Job),
	}
	m.ctx, m.cancel = context.WithCancel(context.Background())
	if err := m.load(); err != nil {
		m.cancel()
		return nil, err
	}
	for range cfg.MaxConcurrent {
		m.wg.Add(1)
		go m.worker()
	}
	return m, nil
}

// Templates returns the built-in templates.
func Templates() []Template {
	return slices.Clone(templates)
}

// TemplateByID looks up a template.
func TemplateByID(id string) (Template, bool) {
	t, ok := templatesByID[id]
	return t, ok
}

// MaxConcurrent is the number of jobs that may run at once.
func (m *Manager) MaxConcurrent() int { return m.maxConcurrent }

// Submit deducts the template cost, records the job, and enqueues it.
func (m *Manager) Submit(apiKey, tenant, atespace, templateID, prompt, repoURL string) (*Job, error) {
	return m.submitJob(apiKey, tenant, atespace, templateID, prompt, repoURL, "")
}

// SubmitFollowUp creates a child job seeded with parentJobID's exported files.
func (m *Manager) SubmitFollowUp(apiKey, tenant, atespace, parentJobID, prompt string) (*Job, error) {
	m.mu.Lock()
	parent, ok := m.jobs[parentJobID]
	var tplID, repoURL string
	var active bool
	if ok && parent.Tenant == tenant {
		tplID = parent.TemplateID
		repoURL = parent.RepoURL
		active = parent.Status == StatusQueued || parent.Status == StatusRunning
	} else {
		ok = false
	}
	m.mu.Unlock()

	if !ok {
		return nil, ErrParentNotFound
	}
	if active {
		return nil, ErrParentActive
	}
	return m.submitJob(apiKey, tenant, atespace, tplID, prompt, repoURL, parentJobID)
}

func (m *Manager) submitJob(apiKey, tenant, atespace, templateID, prompt, repoURL, parentJobID string) (*Job, error) {
	tpl, ok := templatesByID[templateID]
	if !ok {
		return nil, ErrUnknownTemplate
	}
	repoURL = strings.TrimSpace(repoURL)
	if tpl.ID == "repo-review" && !strings.HasPrefix(repoURL, "https://github.com/") {
		return nil, ErrInvalidRepoURL
	}
	if err := m.cfg.Credits.DeductCredit(apiKey, tpl.CreditCost); err != nil {
		return nil, err
	}
	jobID := "af-" + newJobID()
	job := &Job{
		ID:             jobID,
		Tenant:         tenant,
		TemplateID:     tpl.ID,
		ParentJobID:    parentJobID,
		Status:         StatusQueued,
		Prompt:         prompt,
		RepoURL:        repoURL,
		AXTaskName:     jobID,
		CreditsCharged: tpl.CreditCost,
		CreatedAt:      time.Now().UTC(),
	}

	m.mu.Lock()
	m.jobs[job.ID] = job
	m.order = append(m.order, job.ID)
	m.saveLocked()
	snapshot := *job
	m.mu.Unlock()

	item := queuedJob{
		id:          job.ID,
		apiKey:      apiKey,
		tenant:      tenant,
		atespace:    atespace,
		templateID:  tpl.ID,
		prompt:      prompt,
		repoURL:     repoURL,
		parentJobID: parentJobID,
	}
	select {
	case m.queue <- item:
	default:
		_ = m.cfg.Credits.RefundCredit(apiKey, tpl.CreditCost)
		m.mu.Lock()
		delete(m.jobs, job.ID)
		m.dropOrderLocked(job.ID)
		m.saveLocked()
		m.mu.Unlock()
		return nil, ErrQueueFull
	}
	return &snapshot, nil
}

// Get returns a snapshot of a job.
func (m *Manager) Get(id string) (Job, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, ok := m.jobs[id]
	if !ok {
		return Job{}, false
	}
	return *j, true
}

// List returns tenant jobs newest-first.
func (m *Manager) List(tenant string) []Job {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Job, 0, len(m.order))
	for i := len(m.order) - 1; i >= 0; i-- {
		j := m.jobs[m.order[i]]
		if j == nil || j.Tenant != tenant {
			continue
		}
		out = append(out, *j)
	}
	return out
}

// Close stops accepting work and waits for running jobs.
func (m *Manager) Close() {
	m.cancel()
	m.wg.Wait()
}

func (m *Manager) worker() {
	defer m.wg.Done()
	for {
		select {
		case <-m.ctx.Done():
			return
		case item := <-m.queue:
			if m.ctx.Err() != nil {
				return
			}
			m.execute(item)
		}
	}
}

func (m *Manager) execute(item queuedJob) {
	defer m.deleteTask(item)

	ctx, cancel := context.WithTimeout(m.ctx, m.cfg.Timeout)
	defer cancel()

	started := time.Now().UTC()
	m.mu.Lock()
	if j := m.jobs[item.id]; j != nil {
		j.Status = StatusRunning
		j.StartedAt = &started
		m.saveLocked()
	}
	m.mu.Unlock()

	var seedDir string
	if item.parentJobID != "" {
		seedDir = filepath.Join(m.dataDir, "artifacts", item.parentJobID)
	}
	spec := axclient.TaskSpec{
		Name:       item.id,
		AteSpace:   item.atespace,
		Workspace:  m.cfg.Workspace,
		Gateway:    m.cfg.Gateway,
		Model:      m.cfg.Model,
		Prompt:     buildPrompt(item),
		RepoURL:    item.repoURL,
		TemplateID: item.templateID,
		SeedDir:    seedDir,
	}
	if err := m.cfg.Runner.RunTask(ctx, spec); err != nil {
		// The sandbox never started, so give the credit back.
		m.refund(item)
		m.finish(item.id, StatusFailed, 0, fmt.Sprintf("run task: %v", err), nil)
		return
	}

	exitCode := 0
	var runErr error
	for {
		done, code, err := m.cfg.Runner.CheckDone(ctx, item.atespace, item.id)
		if logs, logErr := m.cfg.Runner.ReadLogs(ctx, item.atespace, item.id); logErr == nil {
			m.setLogs(item.id, logs)
		}
		switch {
		case err != nil && ctx.Err() != nil:
			runErr = fmt.Errorf("job timed out after %s", m.cfg.Timeout)
		case err != nil:
			runErr = fmt.Errorf("check done: %w", err)
		case done:
			exitCode = code
		}
		if runErr != nil || done {
			break
		}
		select {
		case <-ctx.Done():
			runErr = fmt.Errorf("job timed out after %s", m.cfg.Timeout)
		case <-time.After(m.poll):
		}
		if runErr != nil {
			break
		}
	}
	if runErr == nil && exitCode != 0 {
		runErr = fmt.Errorf("task exited with code %d", exitCode)
	}

	exportCtx, exportCancel := context.WithTimeout(context.Background(), 60*time.Second)
	files, exportErr := m.cfg.Runner.ExportArtifacts(exportCtx, item.atespace, item.id, filepath.Join(m.dataDir, "artifacts", item.id))
	exportCancel()

	msg := ""
	if runErr != nil {
		msg = runErr.Error()
	}
	if exportErr != nil {
		if msg == "" {
			msg = "export artifacts: " + exportErr.Error()
		} else {
			msg += "; export artifacts: " + exportErr.Error()
		}
	}
	status := StatusCompleted
	if runErr != nil || exportErr != nil {
		status = StatusFailed
	}
	m.finish(item.id, status, exitCode, msg, files)
}

func (m *Manager) deleteTask(item queuedJob) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := m.cfg.Runner.DeleteTask(ctx, item.atespace, item.id); err != nil {
		fmt.Fprintf(os.Stderr, "jobs: delete task %s: %v\n", item.id, err)
	}
}

func (m *Manager) refund(item queuedJob) {
	tpl, ok := templatesByID[item.templateID]
	if !ok {
		return
	}
	if err := m.cfg.Credits.RefundCredit(item.apiKey, tpl.CreditCost); err != nil {
		fmt.Fprintf(os.Stderr, "jobs: refund %s: %v\n", item.id, err)
	} else {
		m.mu.Lock()
		if j := m.jobs[item.id]; j != nil {
			j.CreditsCharged = 0
			m.saveLocked()
		}
		m.mu.Unlock()
	}
}

func (m *Manager) setLogs(id string, logs []string) {
	if len(logs) > 500 {
		logs = logs[len(logs)-500:]
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	j := m.jobs[id]
	if j == nil || slices.Equal(j.Logs, logs) {
		return
	}
	j.Logs = logs
	m.saveLocked()
}

func (m *Manager) finish(id string, status Status, exitCode int, errMsg string, files []string) {
	now := time.Now().UTC()
	m.mu.Lock()
	defer m.mu.Unlock()
	j := m.jobs[id]
	if j == nil {
		return
	}
	j.Status = status
	j.ExitCode = exitCode
	j.Error = errMsg
	j.Files = files
	j.FinishedAt = &now
	if j.StartedAt != nil {
		j.DurationSec = math.Round(now.Sub(*j.StartedAt).Seconds()*10) / 10
	}
	for i := len(j.Logs) - 1; i >= 0; i-- {
		if s := strings.TrimSpace(j.Logs[i]); s != "" {
			j.Summary = s
			break
		}
	}
	m.saveLocked()
}

func (m *Manager) load() error {
	raw, err := os.ReadFile(filepath.Join(m.dataDir, "jobs.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("jobs: read jobs.json: %w", err)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	var loaded []Job
	if err := json.Unmarshal(raw, &loaded); err != nil {
		return fmt.Errorf("jobs: parse jobs.json: %w", err)
	}
	now := time.Now().UTC()
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range loaded {
		j := loaded[i]
		if j.Status == StatusQueued || j.Status == StatusRunning {
			j.Status = StatusFailed
			j.Error = "interrupted by server restart"
			j.FinishedAt = &now
		}
		cp := j
		m.jobs[cp.ID] = &cp
		m.order = append(m.order, cp.ID)
	}
	m.saveLocked()
	return nil
}

func (m *Manager) saveLocked() {
	records := make([]Job, 0, len(m.order))
	for _, id := range m.order {
		if j := m.jobs[id]; j != nil {
			records = append(records, *j)
		}
	}
	raw, err := json.MarshalIndent(records, "", "  ")
	if err != nil {
		fmt.Fprintf(os.Stderr, "jobs: encode jobs: %v\n", err)
		return
	}
	raw = append(raw, '\n')
	jobsPath := filepath.Join(m.dataDir, "jobs.json")
	tmp := jobsPath + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "jobs: write %s: %v\n", tmp, err)
		return
	}
	if err := os.Rename(tmp, jobsPath); err != nil {
		fmt.Fprintf(os.Stderr, "jobs: rename %s: %v\n", tmp, err)
	}
}

func (m *Manager) dropOrderLocked(id string) {
	for i, existing := range m.order {
		if existing == id {
			m.order = append(m.order[:i], m.order[i+1:]...)
			return
		}
	}
}

func buildPrompt(item queuedJob) string {
	if item.parentJobID != "" {
		switch item.templateID {
		case "landing-page":
			return fmt.Sprintf(
				"Existing files from the previous iteration are already in /workspace. "+
					"Inspect /workspace and edit the existing files (saving the updated page to /workspace/index.html) "+
					"while preserving parts that still fit. Do not write deliverables outside /workspace.\n\nRequested changes:\n%s",
				item.prompt,
			)
		case "repo-review":
			return fmt.Sprintf(
				"Existing files from the previous iteration (from %s) are already in /workspace. "+
					"Inspect /workspace and update the work there, saving an updated unified git diff patch to /workspace/changes.patch "+
					"(and/or review notes to /workspace/review.md) while preserving parts that still fit. Do not write deliverables outside /workspace.\n\nRequested changes:\n%s",
				item.repoURL, item.prompt,
			)
		default:
			return fmt.Sprintf(
				"Existing files from the previous iteration are already in /workspace. "+
					"Inspect /workspace and edit or extend those files while preserving parts that still fit. "+
					"Save all output files inside /workspace (not /tmp).\n\nRequested changes:\n%s",
				item.prompt,
			)
		}
	}
	switch item.templateID {
	case "landing-page":
		return fmt.Sprintf(
			"Build a responsive single-file HTML/CSS landing page and save it to /workspace/index.html. "+
				"Do not write deliverables outside /workspace.\n\nRequest:\n%s",
			item.prompt,
		)
	case "repo-review":
		return fmt.Sprintf(
			"Clone %s into /workspace/repo, complete the task there, and save a unified git diff patch to /workspace/changes.patch "+
				"(and/or review notes to /workspace/review.md). Do not write deliverables outside /workspace.\n\nTask:\n%s",
			item.repoURL, item.prompt,
		)
	default:
		return fmt.Sprintf(
			"Complete the task inside /workspace and save any output files in /workspace (not /tmp).\n\nTask:\n%s",
			item.prompt,
		)
	}
}

func newJobID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("job-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}
