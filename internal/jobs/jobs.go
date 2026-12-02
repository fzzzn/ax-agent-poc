// Package jobs implements templates, a SQL-persisted FIFO queue, and the
// sandbox job lifecycle (run, poll, export artifacts to storage, clean up).
package jobs

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/fzzzn/ax-agent-poc/internal/axclient"
	"github.com/fzzzn/ax-agent-poc/internal/db"
	"github.com/fzzzn/ax-agent-poc/internal/storage"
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
	UserID         string     `json:"userId"`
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

// Errors returned by Submit and SubmitFollowUp.
var (
	ErrUnknownTemplate = errors.New("jobs: unknown template")
	ErrInvalidRepoURL  = errors.New("jobs: repo url must start with https://github.com/")
	ErrQueueFull       = errors.New("jobs: queue is full")
	ErrParentNotFound  = errors.New("jobs: parent job not found")
	ErrParentActive    = errors.New("jobs: parent job is still running")
)

// CreditStore is the subset of auth.Service the manager needs.
type CreditStore interface {
	DeductCredit(ctx context.Context, userID, jobID string, n int, reason string) error
	RefundCredit(ctx context.Context, userID, jobID string, n int, reason string) error
}

// Config wires the manager dependencies and limits.
type Config struct {
	DB            *db.DB
	Storage       storage.Store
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
	userID      string
	atespace    string
	templateID  string
	prompt      string
	repoURL     string
	parentJobID string
}

// Manager owns the queue, workers, and SQL-persisted job records.
type Manager struct {
	cfg           Config
	db            *db.DB
	storage       storage.Store
	poll          time.Duration
	maxConcurrent int
	ctx           context.Context
	cancel        context.CancelFunc
	queue         chan queuedJob
	wg            sync.WaitGroup
}

// New recovers interrupted jobs, refunds their credits, and starts worker goroutines.
func New(cfg Config) (*Manager, error) {
	if cfg.DB == nil {
		return nil, errors.New("jobs: nil db")
	}
	if cfg.Storage == nil {
		return nil, errors.New("jobs: nil storage")
	}
	if cfg.Runner == nil {
		return nil, errors.New("jobs: nil runner")
	}
	if cfg.Credits == nil {
		return nil, errors.New("jobs: nil credit store")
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

	m := &Manager{
		cfg:           cfg,
		db:            cfg.DB,
		storage:       cfg.Storage,
		poll:          cfg.PollInterval,
		maxConcurrent: cfg.MaxConcurrent,
		queue:         make(chan queuedJob, 256),
	}
	m.ctx, m.cancel = context.WithCancel(context.Background())
	if err := m.recoverInterrupted(context.Background()); err != nil {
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
func (m *Manager) Submit(ctx context.Context, userID, atespace, templateID, prompt, repoURL string) (*Job, error) {
	return m.submitJob(ctx, userID, atespace, templateID, prompt, repoURL, "")
}

// SubmitFollowUp creates a child job seeded with parentJobID's exported files.
func (m *Manager) SubmitFollowUp(ctx context.Context, userID, atespace, parentJobID, prompt string) (*Job, error) {
	parent, ok := m.Get(ctx, parentJobID)
	if !ok || parent.UserID != userID {
		return nil, ErrParentNotFound
	}
	if parent.Status == StatusQueued || parent.Status == StatusRunning {
		return nil, ErrParentActive
	}
	return m.submitJob(ctx, userID, atespace, parent.TemplateID, prompt, parent.RepoURL, parent.ID)
}

func (m *Manager) submitJob(ctx context.Context, userID, atespace, templateID, prompt, repoURL, parentJobID string) (*Job, error) {
	tpl, ok := templatesByID[templateID]
	if !ok {
		return nil, ErrUnknownTemplate
	}
	repoURL = strings.TrimSpace(repoURL)
	if tpl.ID == "repo-review" && !strings.HasPrefix(repoURL, "https://github.com/") {
		return nil, ErrInvalidRepoURL
	}
	if atespace == "" {
		atespace = "default"
	}

	jobID := "af-" + newJobID()
	now := time.Now().UTC()
	job := &Job{
		ID:             jobID,
		UserID:         userID,
		TemplateID:     tpl.ID,
		ParentJobID:    parentJobID,
		Status:         StatusQueued,
		Prompt:         prompt,
		RepoURL:        repoURL,
		AXTaskName:     jobID,
		CreditsCharged: tpl.CreditCost,
		CreatedAt:      now,
	}

	if _, err := m.db.ExecContext(
		ctx,
		m.db.Rebind(`INSERT INTO jobs (id, user_id, template_id, parent_job_id, status, prompt, repo_url, ax_task_name, credits_charged, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`),
		job.ID, job.UserID, job.TemplateID, nullIfEmpty(job.ParentJobID), string(job.Status),
		job.Prompt, job.RepoURL, job.AXTaskName, job.CreditsCharged, now.Format(time.RFC3339Nano),
	); err != nil {
		return nil, fmt.Errorf("jobs: insert job: %w", err)
	}

	if err := m.cfg.Credits.DeductCredit(ctx, userID, job.ID, tpl.CreditCost, "job_submit"); err != nil {
		_, _ = m.db.ExecContext(context.Background(), m.db.Rebind(`DELETE FROM jobs WHERE id = ?`), job.ID)
		return nil, err
	}

	item := queuedJob{
		id:          job.ID,
		userID:      userID,
		atespace:    atespace,
		templateID:  tpl.ID,
		prompt:      prompt,
		repoURL:     repoURL,
		parentJobID: parentJobID,
	}
	select {
	case m.queue <- item:
	default:
		_ = m.cfg.Credits.RefundCredit(context.Background(), userID, job.ID, tpl.CreditCost, "queue_full")
		_, _ = m.db.ExecContext(context.Background(), m.db.Rebind(`DELETE FROM jobs WHERE id = ?`), job.ID)
		return nil, ErrQueueFull
	}
	return job, nil
}

// Get returns a snapshot of a job.
func (m *Manager) Get(ctx context.Context, id string) (Job, bool) {
	row := m.db.QueryRowContext(
		ctx,
		m.db.Rebind(`SELECT id, user_id, template_id, parent_job_id, status, prompt, repo_url, ax_task_name, exit_code, error, summary, logs_json, files_json, credits_charged, duration_sec, created_at, started_at, finished_at
			FROM jobs WHERE id = ?`),
		id,
	)
	j, err := scanJob(row)
	if err != nil {
		return Job{}, false
	}
	return j, true
}

// List returns user jobs newest-first.
func (m *Manager) List(ctx context.Context, userID string) []Job {
	rows, err := m.db.QueryContext(
		ctx,
		m.db.Rebind(`SELECT id, user_id, template_id, parent_job_id, status, prompt, repo_url, ax_task_name, exit_code, error, summary, logs_json, files_json, credits_charged, duration_sec, created_at, started_at, finished_at
			FROM jobs WHERE user_id = ? ORDER BY created_at DESC LIMIT 100`),
		userID,
	)
	if err != nil {
		return nil
	}
	defer rows.Close()

	var out []Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			continue
		}
		out = append(out, j)
	}
	return out
}

// AdminJob enriches Job with the owning user's email for the admin dashboard.
type AdminJob struct {
	Job
	UserEmail string `json:"userEmail"`
}

// JobStats aggregates job counts across all users by lifecycle status.
type JobStats struct {
	Total     int `json:"total"`
	Queued    int `json:"queued"`
	Running   int `json:"running"`
	Completed int `json:"completed"`
	Failed    int `json:"failed"`
}

// ListAll returns recent jobs across all users, optionally filtered by status.
func (m *Manager) ListAll(ctx context.Context, statusFilter string, limit int) ([]AdminJob, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	base := `SELECT j.id, j.user_id, j.template_id, j.parent_job_id, j.status, j.prompt, j.repo_url, j.ax_task_name, j.exit_code, j.error, j.summary, j.logs_json, j.files_json, j.credits_charged, j.duration_sec, j.created_at, j.started_at, j.finished_at, u.email
		FROM jobs j JOIN users u ON u.id = j.user_id`
	var rows *sql.Rows
	var err error
	if statusFilter != "" {
		rows, err = m.db.QueryContext(ctx, m.db.Rebind(base+` WHERE j.status = ? ORDER BY j.created_at DESC LIMIT ?`), statusFilter, limit)
	} else {
		rows, err = m.db.QueryContext(ctx, m.db.Rebind(base+` ORDER BY j.created_at DESC LIMIT ?`), limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []AdminJob
	for rows.Next() {
		var aj AdminJob
		var parentID, startedStr, finishedStr sql.NullString
		var statusStr, logsJSON, filesJSON, createdStr string
		if err := rows.Scan(
			&aj.ID, &aj.UserID, &aj.TemplateID, &parentID, &statusStr,
			&aj.Prompt, &aj.RepoURL, &aj.AXTaskName, &aj.ExitCode, &aj.Error, &aj.Summary,
			&logsJSON, &filesJSON, &aj.CreditsCharged, &aj.DurationSec,
			&createdStr, &startedStr, &finishedStr, &aj.UserEmail,
		); err != nil {
			return nil, err
		}
		aj.Status = Status(statusStr)
		if parentID.Valid {
			aj.ParentJobID = parentID.String
		}
		_ = json.Unmarshal([]byte(logsJSON), &aj.Logs)
		_ = json.Unmarshal([]byte(filesJSON), &aj.Files)
		aj.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdStr)
		if startedStr.Valid && startedStr.String != "" {
			if t, err := time.Parse(time.RFC3339Nano, startedStr.String); err == nil {
				aj.StartedAt = &t
			}
		}
		if finishedStr.Valid && finishedStr.String != "" {
			if t, err := time.Parse(time.RFC3339Nano, finishedStr.String); err == nil {
				aj.FinishedAt = &t
			}
		}
		out = append(out, aj)
	}
	return out, rows.Err()
}

// Stats returns system-wide job counts by status.
func (m *Manager) Stats(ctx context.Context) (JobStats, error) {
	var st JobStats
	err := m.db.QueryRowContext(ctx, `SELECT
		COUNT(1),
		COALESCE(SUM(CASE WHEN status = 'queued' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN status = 'running' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN status = 'completed' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN status = 'failed' THEN 1 ELSE 0 END), 0)
		FROM jobs`).Scan(&st.Total, &st.Queued, &st.Running, &st.Completed, &st.Failed)
	return st, err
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
	_, _ = m.db.ExecContext(
		context.Background(),
		m.db.Rebind(`UPDATE jobs SET status = ?, started_at = ? WHERE id = ?`),
		string(StatusRunning), started.Format(time.RFC3339Nano), item.id,
	)

	var seedDir string
	if item.parentJobID != "" {
		tmpSeed, err := os.MkdirTemp("", "agentforge-seed-*")
		if err != nil {
			m.refund(item, "seed_error")
			m.finish(item.id, started, StatusFailed, 0, fmt.Sprintf("prepare seed dir: %v", err), nil, nil)
			return
		}
		defer os.RemoveAll(tmpSeed)
		if err := m.storage.DownloadDir(ctx, item.parentJobID, tmpSeed); err != nil {
			m.refund(item, "seed_error")
			m.finish(item.id, started, StatusFailed, 0, fmt.Sprintf("download parent artifacts: %v", err), nil, nil)
			return
		}
		seedDir = tmpSeed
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
		m.refund(item, "run_task_failed")
		m.finish(item.id, started, StatusFailed, 0, fmt.Sprintf("run task: %v", err), nil, nil)
		return
	}

	exitCode := 0
	var runErr error
	var lastLogs []string
	for {
		done, code, err := m.cfg.Runner.CheckDone(ctx, item.atespace, item.id)
		if logs, logErr := m.cfg.Runner.ReadLogs(ctx, item.atespace, item.id); logErr == nil {
			lastLogs = logs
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
	var files []string
	var exportErr error
	exportDir, mkErr := os.MkdirTemp("", "agentforge-export-*")
	if mkErr != nil {
		exportErr = mkErr
	} else {
		defer os.RemoveAll(exportDir)
		_, exportErr = m.cfg.Runner.ExportArtifacts(exportCtx, item.atespace, item.id, exportDir)
		if exportErr == nil {
			files, exportErr = m.storage.PutDir(exportCtx, item.id, exportDir)
		}
	}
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
	m.finish(item.id, started, status, exitCode, msg, lastLogs, files)
}

func (m *Manager) deleteTask(item queuedJob) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := m.cfg.Runner.DeleteTask(ctx, item.atespace, item.id); err != nil {
		fmt.Fprintf(os.Stderr, "jobs: delete task %s: %v\n", item.id, err)
	}
}

func (m *Manager) refund(item queuedJob, reason string) {
	tpl, ok := templatesByID[item.templateID]
	if !ok {
		return
	}
	if err := m.cfg.Credits.RefundCredit(context.Background(), item.userID, item.id, tpl.CreditCost, reason); err != nil {
		fmt.Fprintf(os.Stderr, "jobs: refund %s: %v\n", item.id, err)
		return
	}
	_, _ = m.db.ExecContext(context.Background(), m.db.Rebind(`UPDATE jobs SET credits_charged = 0 WHERE id = ?`), item.id)
}

func (m *Manager) setLogs(id string, logs []string) {
	if len(logs) > 500 {
		logs = logs[len(logs)-500:]
	}
	raw, _ := json.Marshal(logs)
	_, _ = m.db.ExecContext(context.Background(), m.db.Rebind(`UPDATE jobs SET logs_json = ? WHERE id = ?`), string(raw), id)
}

func (m *Manager) finish(id string, started time.Time, status Status, exitCode int, errMsg string, logs, files []string) {
	now := time.Now().UTC()
	duration := math.Round(now.Sub(started).Seconds()*10) / 10
	summary := ""
	for i := len(logs) - 1; i >= 0; i-- {
		if s := strings.TrimSpace(logs[i]); s != "" {
			summary = s
			break
		}
	}
	if logs == nil {
		logs = []string{}
	}
	if files == nil {
		files = []string{}
	}
	logsJSON, _ := json.Marshal(logs)
	filesJSON, _ := json.Marshal(files)

	_, _ = m.db.ExecContext(
		context.Background(),
		m.db.Rebind(`UPDATE jobs SET status = ?, exit_code = ?, error = ?, summary = ?, logs_json = ?, files_json = ?, duration_sec = ?, finished_at = ? WHERE id = ?`),
		string(status), exitCode, errMsg, summary, string(logsJSON), string(filesJSON), duration, now.Format(time.RFC3339Nano), id,
	)
}

func (m *Manager) recoverInterrupted(ctx context.Context) error {
	rows, err := m.db.QueryContext(
		ctx,
		m.db.Rebind(`SELECT id, user_id, credits_charged FROM jobs WHERE status IN (?, ?)`),
		string(StatusQueued), string(StatusRunning),
	)
	if err != nil {
		return fmt.Errorf("jobs: query interrupted: %w", err)
	}
	type stale struct {
		id      string
		userID  string
		credits int
	}
	var list []stale
	for rows.Next() {
		var s stale
		if err := rows.Scan(&s.id, &s.userID, &s.credits); err != nil {
			_ = rows.Close()
			return err
		}
		list = append(list, s)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()

	nowStr := time.Now().UTC().Format(time.RFC3339Nano)
	for _, s := range list {
		if s.credits > 0 {
			_ = m.cfg.Credits.RefundCredit(ctx, s.userID, s.id, s.credits, "server_restart_refund")
		}
		if _, err := m.db.ExecContext(
			ctx,
			m.db.Rebind(`UPDATE jobs SET status = ?, error = ?, credits_charged = 0, finished_at = ? WHERE id = ?`),
			string(StatusFailed), "interrupted by server restart", nowStr, s.id,
		); err != nil {
			return err
		}
	}
	return nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanJob(r rowScanner) (Job, error) {
	var j Job
	var parentID, startedStr, finishedStr sql.NullString
	var statusStr, logsJSON, filesJSON, createdStr string
	err := r.Scan(
		&j.ID, &j.UserID, &j.TemplateID, &parentID, &statusStr,
		&j.Prompt, &j.RepoURL, &j.AXTaskName, &j.ExitCode, &j.Error, &j.Summary,
		&logsJSON, &filesJSON, &j.CreditsCharged, &j.DurationSec,
		&createdStr, &startedStr, &finishedStr,
	)
	if err != nil {
		return Job{}, err
	}
	j.Status = Status(statusStr)
	if parentID.Valid {
		j.ParentJobID = parentID.String
	}
	_ = json.Unmarshal([]byte(logsJSON), &j.Logs)
	_ = json.Unmarshal([]byte(filesJSON), &j.Files)
	j.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdStr)
	if startedStr.Valid && startedStr.String != "" {
		if t, err := time.Parse(time.RFC3339Nano, startedStr.String); err == nil {
			j.StartedAt = &t
		}
	}
	if finishedStr.Valid && finishedStr.String != "" {
		if t, err := time.Parse(time.RFC3339Nano, finishedStr.String); err == nil {
			j.FinishedAt = &t
		}
	}
	return j, nil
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

func nullIfEmpty(s string) sql.NullString {
	if s == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: s, Valid: true}
}

func newJobID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("job-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}
