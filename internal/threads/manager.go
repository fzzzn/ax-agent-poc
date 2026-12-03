package threads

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
	"sync/atomic"
	"time"

	"github.com/fzzzn/ax-agent-poc/internal/agent"
	"github.com/fzzzn/ax-agent-poc/internal/agents"
	"github.com/fzzzn/ax-agent-poc/internal/auth"
	"github.com/fzzzn/ax-agent-poc/internal/axclient"
	"github.com/fzzzn/ax-agent-poc/internal/db"
	"github.com/fzzzn/ax-agent-poc/internal/jobs"
	"github.com/fzzzn/ax-agent-poc/internal/llm"
	"github.com/fzzzn/ax-agent-poc/internal/storage"
)

var (
	ErrThreadNotFound  = errors.New("threads: thread not found")
	ErrTurnActive      = errors.New("threads: a turn is already running on this thread")
	ErrInvalidEngine   = errors.New("threads: engine must be builtin or omp")
	ErrSandboxConflict = errors.New("threads: sandbox busy")
	ErrNothingToRetry  = errors.New("threads: no failed or cancelled turn to retry")
)

const (
	SandboxCold      = "cold"
	SandboxRunning   = "running"
	SandboxSuspended = "suspended"
)

// Thread is a persistent agent conversation backed by an AX sandbox.
type Thread struct {
	ID           string    `json:"id"`
	UserID       string    `json:"userId"`
	Title        string    `json:"title"`
	Engine       string    `json:"engine"`
	Model        string    `json:"model"`
	TemplateID   string    `json:"templateId,omitempty"`
	PersonaID    string    `json:"personaId,omitempty"`
	AgentID      string    `json:"agentId,omitempty"`
	AXWorkspace  string    `json:"axWorkspace,omitempty"`
	AXGateway    string    `json:"axGateway,omitempty"`
	CPULimit     string    `json:"cpuLimit,omitempty"`
	MemoryLimit  string    `json:"memoryLimit,omitempty"`
	RepoURL      string    `json:"repoUrl,omitempty"`
	RepoBranch   string    `json:"repoBranch,omitempty"`
	AXTaskName   string    `json:"axTaskName"`
	SandboxState string    `json:"sandboxState"`
	DirtySync    bool      `json:"dirtySync"`
	LastActiveAt time.Time `json:"lastActiveAt"`
	ShareEnabled bool      `json:"shareEnabled"`
	CreatedAt    time.Time `json:"createdAt"`
	UpdatedAt    time.Time `json:"updatedAt"`
	ActiveTurn   bool      `json:"activeTurn"`
}

// Message is one persisted turn message.
type Message struct {
	ID             string         `json:"id"`
	ThreadID       string         `json:"threadId"`
	Role           string         `json:"role"`
	Content        string         `json:"content"`
	ToolCalls      []llm.ToolCall `json:"toolCalls,omitempty"`
	ToolCallID     string         `json:"toolCallId,omitempty"`
	Status         string         `json:"status"`
	Model          string         `json:"model,omitempty"`
	Engine         string         `json:"engine,omitempty"`
	InputTokens    int            `json:"inputTokens,omitempty"`
	OutputTokens   int            `json:"outputTokens,omitempty"`
	CreditsCharged int            `json:"creditsCharged,omitempty"`
	DurationSec    float64        `json:"durationSec,omitempty"`
	Error          string         `json:"error,omitempty"`
	CreatedAt      time.Time      `json:"createdAt"`
	FinishedAt     *time.Time     `json:"finishedAt,omitempty"`
}

// ThreadEventRecord is a persisted tool_call/tool_result event for replay.
type ThreadEventRecord struct {
	ID        string         `json:"id"`
	ThreadID  string         `json:"threadId"`
	MessageID string         `json:"messageId"`
	Seq       int            `json:"seq"`
	Kind      string         `json:"kind"`
	Payload   map[string]any `json:"payload"`
	CreatedAt time.Time      `json:"createdAt"`
}

// Config configures the persistent Thread Manager.
type Config struct {
	DB               *db.DB
	Storage          storage.Store
	Sandbox          axclient.SandboxRunner
	Registry         *llm.Registry
	Agents           *agents.Manager
	Builtin          agent.Engine
	OMP              agent.Engine
	Credits          jobs.CreditStore
	MaxConcurrent    int
	IdleSuspendSec   int
	IdleCheckSec     int
	MaxToolSteps     int
	DefaultWorkspace string
	DefaultGateway   string
	DefaultAXModel   string
}

// Manager coordinates thread persistence, sandbox pool slots, and turn execution.
type Manager struct {
	cfg     Config
	db      *db.DB
	storage storage.Store
	hub     *Hub

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	slotMu         sync.Mutex
	turnsMu        sync.Mutex
	activeTurns    map[string]context.CancelFunc
	leasesMu       sync.Mutex
	terminalLeases map[string]int
}

// New creates a Manager and starts its idle auto-suspend loop.
func New(cfg Config) (*Manager, error) {
	if cfg.DB == nil {
		return nil, errors.New("threads: nil db")
	}
	if cfg.Storage == nil {
		return nil, errors.New("threads: nil storage")
	}
	if cfg.Sandbox == nil {
		return nil, errors.New("threads: nil sandbox runner")
	}
	if cfg.Credits == nil {
		return nil, errors.New("threads: nil credit store")
	}
	if cfg.Builtin == nil {
		cfg.Builtin = agent.NewBuiltinEngine()
	}
	if cfg.OMP == nil {
		cfg.OMP = agent.NewOMPEngine()
	}
	if cfg.MaxConcurrent < 1 {
		cfg.MaxConcurrent = 2
	}
	if cfg.IdleSuspendSec <= 0 {
		cfg.IdleSuspendSec = 180
	}
	if cfg.IdleCheckSec <= 0 {
		cfg.IdleCheckSec = 30
	}
	if cfg.MaxToolSteps <= 0 {
		cfg.MaxToolSteps = 30
	}

	m := &Manager{
		cfg:            cfg,
		db:             cfg.DB,
		storage:        cfg.Storage,
		hub:            NewHub(),
		activeTurns:    map[string]context.CancelFunc{},
		terminalLeases: map[string]int{},
	}
	m.ctx, m.cancel = context.WithCancel(context.Background())

	// Mark any previously running assistant messages as interrupted on startup.
	_, _ = m.db.ExecContext(
		context.Background(),
		m.db.Rebind(`UPDATE thread_messages SET status = ?, error = ? WHERE status = ?`),
		"failed", "interrupted by server restart", "running",
	)

	m.wg.Add(1)
	go m.idleLoop()
	return m, nil
}

// Hub returns the SSE pub/sub hub.
func (m *Manager) Hub() *Hub { return m.hub }

// Close cancels active turns and stops background loops.
func (m *Manager) Close() {
	m.cancel()
	m.turnsMu.Lock()
	for _, cancel := range m.activeTurns {
		cancel()
	}
	m.turnsMu.Unlock()
	m.wg.Wait()
}

// CreateThread creates a new persistent thread record.
type CreateInput struct {
	Title       string
	Engine      string
	Model       string
	AgentID     string
	AXWorkspace string
	AXGateway   string
	CPULimit    string
	MemoryLimit string
	TemplateID  string
	RepoURL     string
}

func (m *Manager) Create(ctx context.Context, userID string, in CreateInput) (*Thread, error) {
	engine := strings.ToLower(strings.TrimSpace(in.Engine))
	model := strings.TrimSpace(in.Model)
	axWorkspace := strings.TrimSpace(in.AXWorkspace)
	axGateway := strings.TrimSpace(in.AXGateway)
	cpuLimit := strings.TrimSpace(in.CPULimit)
	memoryLimit := strings.TrimSpace(in.MemoryLimit)
	agentID := strings.TrimSpace(in.AgentID)
	title := strings.TrimSpace(in.Title)

	if agentID != "" && m.cfg.Agents != nil {
		ag, err := m.cfg.Agents.Get(ctx, userID, agentID)
		if err != nil {
			return nil, err
		}
		if engine == "" {
			engine = ag.Engine
		}
		if model == "" {
			model = ag.Model
		}
		if axWorkspace == "" {
			axWorkspace = ag.AXWorkspace
		}
		if axGateway == "" {
			axGateway = ag.AXGateway
		}
		if cpuLimit == "" {
			cpuLimit = ag.CPULimit
		}
		if memoryLimit == "" {
			memoryLimit = ag.MemoryLimit
		}
		if title == "" {
			title = ag.Name
		}
	}

	if engine == "" {
		engine = "builtin"
	}
	if engine != "builtin" && engine != "omp" {
		return nil, ErrInvalidEngine
	}
	if title == "" {
		title = "New Thread"
	}
	if model == "" && m.cfg.Registry != nil {
		if def, err := m.cfg.Registry.DefaultModel(ctx); err == nil {
			model = def
		}
	}
	if axWorkspace == "" {
		axWorkspace = m.cfg.DefaultWorkspace
	}
	if axGateway == "" {
		axGateway = m.cfg.DefaultGateway
	}
	if cpuLimit == "" {
		cpuLimit = "1"
	}
	if memoryLimit == "" {
		memoryLimit = "2Gi"
	}
	id := "th-" + newHexID(8)
	now := time.Now().UTC()
	nowStr := now.Format(time.RFC3339Nano)

	th := &Thread{
		ID:           id,
		UserID:       userID,
		Title:        title,
		Engine:       engine,
		Model:        model,
		TemplateID:   strings.TrimSpace(in.TemplateID),
		AgentID:      agentID,
		AXWorkspace:  axWorkspace,
		AXGateway:    axGateway,
		CPULimit:     cpuLimit,
		MemoryLimit:  memoryLimit,
		RepoURL:      strings.TrimSpace(in.RepoURL),
		AXTaskName:   id,
		SandboxState: SandboxCold,
		LastActiveAt: now,
		CreatedAt:    now,
		UpdatedAt:    now,
	}

	if _, err := m.db.ExecContext(
		ctx,
		m.db.Rebind(`INSERT INTO threads (id, user_id, title, engine, model, template_id, agent_id, ax_workspace, ax_gateway, cpu_limit, memory_limit, repo_url, ax_task_name, sandbox_state, dirty_sync, last_active_at, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?, ?)`),
		th.ID, th.UserID, th.Title, th.Engine, th.Model, th.TemplateID, th.AgentID, th.AXWorkspace, th.AXGateway, th.CPULimit, th.MemoryLimit, th.RepoURL, th.AXTaskName, th.SandboxState, nowStr, nowStr, nowStr,
	); err != nil {
		return nil, fmt.Errorf("threads: insert: %w", err)
	}
	return th, nil
}

// Get returns a single thread if found.
func (m *Manager) Get(ctx context.Context, id string) (Thread, bool) {
	row := m.db.QueryRowContext(
		ctx,
		m.db.Rebind(`SELECT id, user_id, title, engine, model, template_id, persona_id, agent_id, ax_workspace, ax_gateway, cpu_limit, memory_limit, repo_url, repo_branch, ax_task_name, sandbox_state, dirty_sync, last_active_at, share_enabled, created_at, updated_at
			FROM threads WHERE id = ?`),
		id,
	)
	th, err := scanThread(row)
	if err != nil {
		return Thread{}, false
	}
	th.ActiveTurn = m.hasActiveTurn(th.ID)
	return th, true
}

// List returns threads owned by userID, newest-updated first.
func (m *Manager) List(ctx context.Context, userID string) []Thread {
	rows, err := m.db.QueryContext(
		ctx,
		m.db.Rebind(`SELECT id, user_id, title, engine, model, template_id, persona_id, agent_id, ax_workspace, ax_gateway, cpu_limit, memory_limit, repo_url, repo_branch, ax_task_name, sandbox_state, dirty_sync, last_active_at, share_enabled, created_at, updated_at
			FROM threads WHERE user_id = ? ORDER BY updated_at DESC LIMIT 100`),
		userID,
	)
	if err != nil {
		return nil
	}
	defer rows.Close()

	var out []Thread
	for rows.Next() {
		th, err := scanThread(rows)
		if err != nil {
			continue
		}
		th.ActiveTurn = m.hasActiveTurn(th.ID)
		out = append(out, th)
	}
	return out
}

// UpdatePatch holds mutable thread metadata.
type UpdatePatch struct {
	Title  *string `json:"title"`
	Engine *string `json:"engine"`
	Model  *string `json:"model"`
}

// Update updates a thread's title, engine, or model.
func (m *Manager) Update(ctx context.Context, userID, id string, patch UpdatePatch) (Thread, error) {
	th, ok := m.Get(ctx, id)
	if !ok || th.UserID != userID {
		return Thread{}, ErrThreadNotFound
	}
	if patch.Title != nil {
		if t := strings.TrimSpace(*patch.Title); t != "" {
			th.Title = t
		}
	}
	if patch.Engine != nil {
		e := strings.ToLower(strings.TrimSpace(*patch.Engine))
		if e != "builtin" && e != "omp" {
			return Thread{}, ErrInvalidEngine
		}
		th.Engine = e
	}
	if patch.Model != nil {
		th.Model = strings.TrimSpace(*patch.Model)
	}
	now := time.Now().UTC()
	th.UpdatedAt = now
	if _, err := m.db.ExecContext(
		ctx,
		m.db.Rebind(`UPDATE threads SET title = ?, engine = ?, model = ?, updated_at = ? WHERE id = ?`),
		th.Title, th.Engine, th.Model, now.Format(time.RFC3339Nano), th.ID,
	); err != nil {
		return Thread{}, fmt.Errorf("threads: update: %w", err)
	}
	th.ActiveTurn = m.hasActiveTurn(th.ID)
	return th, nil
}

// Delete cancels any running turn, deletes the AX task, and removes the thread.
func (m *Manager) Delete(ctx context.Context, userID, id string) error {
	th, ok := m.Get(ctx, id)
	if !ok || th.UserID != userID {
		return ErrThreadNotFound
	}
	m.CancelTurn(id)
	if th.SandboxState != SandboxCold {
		_ = m.cfg.Sandbox.DeleteTask(ctx, m.userAtespace(ctx, userID), th.AXTaskName)
	}
	_, err := m.db.ExecContext(ctx, m.db.Rebind(`DELETE FROM threads WHERE id = ?`), id)
	return err
}

// ListMessages returns all persisted messages for threadID in chronological order.
func (m *Manager) ListMessages(ctx context.Context, threadID string) ([]Message, error) {
	rows, err := m.db.QueryContext(
		ctx,
		m.db.Rebind(`SELECT id, thread_id, role, content, tool_calls_json, tool_call_id, status, model, engine, input_tokens, output_tokens, credits_charged, duration_sec, error, created_at, finished_at
			FROM thread_messages WHERE thread_id = ? ORDER BY created_at ASC`),
		threadID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Message
	for rows.Next() {
		var msg Message
		var tcJSON, createdStr string
		var finishedStr sql.NullString
		if err := rows.Scan(
			&msg.ID, &msg.ThreadID, &msg.Role, &msg.Content, &tcJSON, &msg.ToolCallID,
			&msg.Status, &msg.Model, &msg.Engine, &msg.InputTokens, &msg.OutputTokens,
			&msg.CreditsCharged, &msg.DurationSec, &msg.Error, &createdStr, &finishedStr,
		); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(tcJSON), &msg.ToolCalls)
		msg.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdStr)
		if finishedStr.Valid && finishedStr.String != "" {
			if t, err := time.Parse(time.RFC3339Nano, finishedStr.String); err == nil {
				msg.FinishedAt = &t
			}
		}
		out = append(out, msg)
	}
	return out, rows.Err()
}

// ListEvents returns persisted tool_call/tool_result events for threadID.
func (m *Manager) ListEvents(ctx context.Context, threadID string) ([]ThreadEventRecord, error) {
	rows, err := m.db.QueryContext(
		ctx,
		m.db.Rebind(`SELECT id, thread_id, message_id, seq, kind, payload_json, created_at
			FROM thread_events WHERE thread_id = ? ORDER BY created_at ASC, seq ASC`),
		threadID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ThreadEventRecord
	for rows.Next() {
		var rec ThreadEventRecord
		var payloadJSON, createdStr string
		if err := rows.Scan(&rec.ID, &rec.ThreadID, &rec.MessageID, &rec.Seq, &rec.Kind, &payloadJSON, &createdStr); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(payloadJSON), &rec.Payload)
		rec.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdStr)
		out = append(out, rec)
	}
	return out, rows.Err()
}

// Wake ensures the thread's sandbox is Running (resuming or creating + syncing if needed).
func (m *Manager) Wake(ctx context.Context, userID, id string) (Thread, error) {
	th, ok := m.Get(ctx, id)
	if !ok || th.UserID != userID {
		return Thread{}, ErrThreadNotFound
	}
	atespace := m.userAtespace(ctx, userID)
	if err := m.ensureSandboxRunning(ctx, atespace, &th); err != nil {
		return Thread{}, err
	}
	updated, _ := m.Get(ctx, id)
	return updated, nil
}

// Suspend checkpoints the thread's sandbox via ax suspend.
func (m *Manager) Suspend(ctx context.Context, userID, id string) (Thread, error) {
	th, ok := m.Get(ctx, id)
	if !ok || th.UserID != userID {
		return Thread{}, ErrThreadNotFound
	}
	if m.hasActiveTurn(id) {
		return Thread{}, ErrTurnActive
	}
	m.slotMu.Lock()
	defer m.slotMu.Unlock()
	if err := m.suspendLocked(ctx, m.userAtespace(ctx, userID), &th); err != nil {
		return Thread{}, err
	}
	updated, _ := m.Get(ctx, id)
	return updated, nil
}

// CancelTurn cancels an in-flight agent turn on threadID, if any.
func (m *Manager) CancelTurn(threadID string) bool {
	m.turnsMu.Lock()
	cancel := m.activeTurns[threadID]
	m.turnsMu.Unlock()
	if cancel == nil {
		return false
	}
	cancel()
	return true
}

// AcquireTerminalLease prevents idle auto-suspend while a WebSocket terminal is open.
func (m *Manager) AcquireTerminalLease(threadID string) {
	m.leasesMu.Lock()
	m.terminalLeases[threadID]++
	m.leasesMu.Unlock()
	m.touchActive(threadID)
}

// ReleaseTerminalLease decrements the terminal lease count for threadID.
func (m *Manager) ReleaseTerminalLease(threadID string) {
	m.leasesMu.Lock()
	if cur := m.terminalLeases[threadID]; cur <= 1 {
		delete(m.terminalLeases, threadID)
	} else {
		m.terminalLeases[threadID] = cur - 1
	}
	m.leasesMu.Unlock()
	m.touchActive(threadID)
}

func (m *Manager) hasLease(threadID string) bool {
	m.leasesMu.Lock()
	n := m.terminalLeases[threadID]
	m.leasesMu.Unlock()
	return n > 0
}

// SyncFileToSandbox writes an edited file into a running sandbox or marks dirty_sync=1.
func (m *Manager) SyncFileToSandbox(ctx context.Context, threadID, relPath string, content []byte) {
	th, ok := m.Get(ctx, threadID)
	if !ok {
		return
	}
	if th.SandboxState == SandboxRunning {
		resp, err := m.cfg.Sandbox.ExecTool(ctx, m.userAtespace(ctx, th.UserID), th.AXTaskName, axclient.ToolRPCRequest{
			Action:  "write_file",
			Path:    relPath,
			Content: string(content),
		})
		if err == nil && resp.OK {
			m.touchActive(threadID)
			return
		}
	}
	_, _ = m.db.ExecContext(context.Background(), m.db.Rebind(`UPDATE threads SET dirty_sync = 1 WHERE id = ?`), threadID)
}

// DeleteFileInSandbox deletes a file from a running sandbox or marks dirty_sync=1.
func (m *Manager) DeleteFileInSandbox(ctx context.Context, threadID, relPath string) {
	th, ok := m.Get(ctx, threadID)
	if !ok {
		return
	}
	if th.SandboxState == SandboxRunning {
		resp, err := m.cfg.Sandbox.ExecTool(ctx, m.userAtespace(ctx, th.UserID), th.AXTaskName, axclient.ToolRPCRequest{
			Action: "delete_file",
			Path:   relPath,
		})
		if err == nil && resp.OK {
			m.touchActive(threadID)
			return
		}
	}
	_, _ = m.db.ExecContext(context.Background(), m.db.Rebind(`UPDATE threads SET dirty_sync = 1 WHERE id = ?`), threadID)
}

// SendMessageInput overrides optional per-turn engine/model selection.
type SendMessageInput struct {
	Content string
	Model   string
	Engine  string
}

// SendMessage persists the user message, deducts 1 credit, and runs the turn asynchronously.
func (m *Manager) SendMessage(ctx context.Context, user auth.User, threadID string, in SendMessageInput) (*Message, *Message, error) {
	prompt := strings.TrimSpace(in.Content)
	if prompt == "" {
		return nil, nil, errors.New("threads: message content is required")
	}
	th, ok := m.Get(ctx, threadID)
	if !ok || th.UserID != user.ID {
		return nil, nil, ErrThreadNotFound
	}

	engineName := strings.ToLower(strings.TrimSpace(in.Engine))
	if engineName == "" {
		engineName = th.Engine
	}
	if engineName != "builtin" && engineName != "omp" {
		return nil, nil, ErrInvalidEngine
	}
	modelSpec := strings.TrimSpace(in.Model)
	if modelSpec == "" {
		modelSpec = th.Model
	}

	var llmClient llm.Client
	var resolvedModel string
	if engineName == "builtin" {
		if m.cfg.Registry == nil {
			return nil, nil, llm.ErrNoProviderEnabled
		}
		var err error
		llmClient, resolvedModel, _, err = m.cfg.Registry.Resolve(ctx, modelSpec)
		if err != nil {
			return nil, nil, err
		}
	} else {
		resolvedModel = modelSpec
		if resolvedModel == "" {
			resolvedModel = m.cfg.DefaultAXModel
		}
	}

	m.turnsMu.Lock()
	if m.activeTurns[threadID] != nil {
		m.turnsMu.Unlock()
		return nil, nil, ErrTurnActive
	}
	turnCtx, turnCancel := context.WithCancel(m.ctx)
	m.activeTurns[threadID] = turnCancel
	m.turnsMu.Unlock()

	userMsgID := "tm-" + newHexID(8)
	asstMsgID := "tm-" + newHexID(8)
	now := time.Now().UTC()
	nowStr := now.Format(time.RFC3339Nano)

	if err := m.cfg.Credits.DeductCredit(ctx, user.ID, asstMsgID, 1, "thread_turn"); err != nil {
		m.clearTurn(threadID, turnCancel)
		return nil, nil, err
	}

	userMsg := &Message{
		ID:        userMsgID,
		ThreadID:  threadID,
		Role:      "user",
		Content:   prompt,
		Status:    "completed",
		CreatedAt: now,
	}
	asstTime := now.Add(time.Millisecond)
	asstMsg := &Message{
		ID:             asstMsgID,
		ThreadID:       threadID,
		Role:           "assistant",
		Status:         "running",
		Model:          modelSpec,
		Engine:         engineName,
		CreditsCharged: 1,
		CreatedAt:      asstTime,
	}

	if _, err := m.db.ExecContext(
		ctx,
		m.db.Rebind(`INSERT INTO thread_messages (id, thread_id, role, content, status, created_at) VALUES (?, ?, 'user', ?, 'completed', ?)`),
		userMsg.ID, threadID, userMsg.Content, nowStr,
	); err != nil {
		_ = m.cfg.Credits.RefundCredit(context.Background(), user.ID, asstMsgID, 1, "thread_db_error")
		m.clearTurn(threadID, turnCancel)
		return nil, nil, err
	}
	if _, err := m.db.ExecContext(
		ctx,
		m.db.Rebind(`INSERT INTO thread_messages (id, thread_id, role, content, status, model, engine, credits_charged, created_at) VALUES (?, ?, 'assistant', '', 'running', ?, ?, 1, ?)`),
		asstMsg.ID, threadID, modelSpec, engineName, asstTime.Format(time.RFC3339Nano),
	); err != nil {
		_ = m.cfg.Credits.RefundCredit(context.Background(), user.ID, asstMsgID, 1, "thread_db_error")
		m.clearTurn(threadID, turnCancel)
		return nil, nil, err
	}

	// Auto-title on first message if still default.
	if th.Title == "New Thread" {
		autoTitle := strings.Join(strings.Fields(prompt), " ")
		if len(autoTitle) > 48 {
			autoTitle = autoTitle[:47] + "…"
		}
		if autoTitle != "" {
			th.Title = autoTitle
		}
	}
	_, _ = m.db.ExecContext(
		ctx,
		m.db.Rebind(`UPDATE threads SET title = ?, engine = ?, model = ?, last_active_at = ?, updated_at = ? WHERE id = ?`),
		th.Title, engineName, modelSpec, nowStr, nowStr, threadID,
	)

	history := m.loadLLMHistory(ctx, threadID, userMsg.ID)
	atespace := user.Atespace
	if atespace == "" {
		atespace = m.userAtespace(ctx, user.ID)
	}

	m.wg.Add(1)
	go m.runTurnWorker(turnCtx, turnCancel, user.ID, atespace, th, userMsg, asstMsg, engineName, resolvedModel, llmClient, history)

	return userMsg, asstMsg, nil
}

// RetryTurn deletes the trailing failed/cancelled assistant message and re-runs
// the preceding user prompt without duplicating the user message or feeding the
// failed turn back into LLM history.
func (m *Manager) RetryTurn(ctx context.Context, user auth.User, threadID string, in SendMessageInput) (*Message, *Message, error) {
	th, ok := m.Get(ctx, threadID)
	if !ok || th.UserID != user.ID {
		return nil, nil, ErrThreadNotFound
	}

	msgs, err := m.ListMessages(ctx, threadID)
	if err != nil || len(msgs) < 2 {
		return nil, nil, ErrNothingToRetry
	}
	last := msgs[len(msgs)-1]
	prev := msgs[len(msgs)-2]
	if last.Role != "assistant" || (last.Status != "failed" && last.Status != "cancelled") || prev.Role != "user" {
		return nil, nil, ErrNothingToRetry
	}

	engineName := strings.ToLower(strings.TrimSpace(in.Engine))
	if engineName == "" {
		engineName = th.Engine
	}
	if engineName != "builtin" && engineName != "omp" {
		return nil, nil, ErrInvalidEngine
	}
	modelSpec := strings.TrimSpace(in.Model)
	if modelSpec == "" {
		modelSpec = th.Model
	}

	var llmClient llm.Client
	var resolvedModel string
	if engineName == "builtin" {
		if m.cfg.Registry == nil {
			return nil, nil, llm.ErrNoProviderEnabled
		}
		llmClient, resolvedModel, _, err = m.cfg.Registry.Resolve(ctx, modelSpec)
		if err != nil {
			return nil, nil, err
		}
	} else {
		resolvedModel = modelSpec
		if resolvedModel == "" {
			resolvedModel = m.cfg.DefaultAXModel
		}
	}

	m.turnsMu.Lock()
	if m.activeTurns[threadID] != nil {
		m.turnsMu.Unlock()
		return nil, nil, ErrTurnActive
	}
	turnCtx, turnCancel := context.WithCancel(m.ctx)
	m.activeTurns[threadID] = turnCancel
	m.turnsMu.Unlock()

	asstMsgID := "tm-" + newHexID(8)
	now := time.Now().UTC()
	nowStr := now.Format(time.RFC3339Nano)

	if err := m.cfg.Credits.DeductCredit(ctx, user.ID, asstMsgID, 1, "thread_turn_retry"); err != nil {
		m.clearTurn(threadID, turnCancel)
		return nil, nil, err
	}

	if _, err := m.db.ExecContext(ctx, m.db.Rebind(`DELETE FROM thread_messages WHERE id = ?`), last.ID); err != nil {
		_ = m.cfg.Credits.RefundCredit(context.Background(), user.ID, asstMsgID, 1, "thread_db_error")
		m.clearTurn(threadID, turnCancel)
		return nil, nil, err
	}

	asstMsg := &Message{
		ID:             asstMsgID,
		ThreadID:       threadID,
		Role:           "assistant",
		Status:         "running",
		Model:          modelSpec,
		Engine:         engineName,
		CreditsCharged: 1,
		CreatedAt:      now,
	}
	if _, err := m.db.ExecContext(
		ctx,
		m.db.Rebind(`INSERT INTO thread_messages (id, thread_id, role, content, status, model, engine, credits_charged, created_at) VALUES (?, ?, 'assistant', '', 'running', ?, ?, 1, ?)`),
		asstMsg.ID, threadID, modelSpec, engineName, nowStr,
	); err != nil {
		_ = m.cfg.Credits.RefundCredit(context.Background(), user.ID, asstMsgID, 1, "thread_db_error")
		m.clearTurn(threadID, turnCancel)
		return nil, nil, err
	}

	_, _ = m.db.ExecContext(
		ctx,
		m.db.Rebind(`UPDATE threads SET engine = ?, model = ?, last_active_at = ?, updated_at = ? WHERE id = ?`),
		engineName, modelSpec, nowStr, nowStr, threadID,
	)

	history := m.loadLLMHistory(ctx, threadID, prev.ID)
	atespace := user.Atespace
	if atespace == "" {
		atespace = m.userAtespace(ctx, user.ID)
	}

	userCopy := prev
	m.wg.Add(1)
	go m.runTurnWorker(turnCtx, turnCancel, user.ID, atespace, th, &userCopy, asstMsg, engineName, resolvedModel, llmClient, history)

	return &userCopy, asstMsg, nil
}

func (m *Manager) runTurnWorker(
	ctx context.Context,
	cancel context.CancelFunc,
	userID, atespace string,
	th Thread,
	userMsg, asstMsg *Message,
	engineName, resolvedModel string,
	llmClient llm.Client,
	history []llm.Message,
) {
	defer m.wg.Done()
	defer m.clearTurn(th.ID, cancel)

	started := time.Now().UTC()
	m.hub.Publish(th.ID, Event{
		Type: "turn_start",
		Data: map[string]any{"threadId": th.ID, "messageId": asstMsg.ID, "engine": engineName},
	})

	if err := m.ensureSandboxRunning(ctx, atespace, &th); err != nil {
		_ = m.cfg.Credits.RefundCredit(context.Background(), userID, asstMsg.ID, 1, "sandbox_start_failed")
		m.finishAssistantMessage(th.ID, asstMsg.ID, started, "failed", "", nil, llm.Usage{}, 0, err.Error())
		m.hub.Publish(th.ID, Event{
			Type: "turn_done",
			Data: map[string]any{"threadId": th.ID, "messageId": asstMsg.ID, "status": "failed", "error": err.Error()},
		})
		return
	}

	var seq atomic.Int64
	emit := func(ev agent.TurnEvent) {
		m.hub.Publish(th.ID, Event{
			Type: ev.Kind,
			Data: map[string]any{
				"threadId":   th.ID,
				"messageId":  asstMsg.ID,
				"delta":      ev.Delta,
				"toolCallId": ev.ToolCallID,
				"toolName":   ev.ToolName,
				"input":      ev.Input,
				"output":     ev.Output,
				"isError":    ev.IsError,
			},
		})
		if ev.Kind == "tool_call" || ev.Kind == "tool_result" {
			s := int(seq.Add(1))
			payload, _ := json.Marshal(ev)
			_, _ = m.db.ExecContext(
				context.Background(),
				m.db.Rebind(`INSERT INTO thread_events (id, thread_id, message_id, seq, kind, payload_json, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`),
				"te-"+newHexID(8), th.ID, asstMsg.ID, s, ev.Kind, string(payload), time.Now().UTC().Format(time.RFC3339Nano),
			)
		}
	}

	eng := m.cfg.Builtin
	if engineName == "omp" {
		eng = m.cfg.OMP
	}
	var sysPrompt string
	var allowedTools []string
	if th.AgentID != "" && m.cfg.Agents != nil {
		if ag, agErr := m.cfg.Agents.Get(ctx, userID, th.AgentID); agErr == nil {
			sysPrompt = ag.SystemPrompt
			allowedTools = ag.Tools
		}
	}
	res, runErr := eng.RunTurn(ctx, m.cfg.Sandbox, agent.TurnRequest{
		ThreadID:     th.ID,
		AteSpace:     atespace,
		TaskName:     th.AXTaskName,
		Prompt:       userMsg.Content,
		SystemPrompt: sysPrompt,
		AllowedTools: allowedTools,
		History:      history,
		LLMClient:    llmClient,
		Model:        resolvedModel,
		MaxToolSteps: m.cfg.MaxToolSteps,
	}, emit)

	// Snapshot /workspace back into Storage so Files & Preview always reflect latest state.
	exportCtx, exportCancel := context.WithTimeout(context.Background(), 45*time.Second)
	if exportDir, mkErr := os.MkdirTemp("", "agentforge-th-export-*"); mkErr == nil {
		if files, expErr := m.cfg.Sandbox.ExportArtifacts(exportCtx, atespace, th.AXTaskName, exportDir); expErr == nil && len(files) > 0 {
			_, _ = m.storage.PutDir(exportCtx, th.ID, exportDir)
		}
		_ = os.RemoveAll(exportDir)
	}
	exportCancel()

	status := "completed"
	errMsg := ""
	credits := 1
	if runErr != nil {
		if errors.Is(runErr, context.Canceled) {
			status = "cancelled"
			errMsg = "cancelled"
		} else {
			status = "failed"
			errMsg = runErr.Error()
			_ = m.cfg.Credits.RefundCredit(context.Background(), userID, asstMsg.ID, 1, "thread_turn_failed")
			credits = 0
		}
	}
	m.finishAssistantMessage(th.ID, asstMsg.ID, started, status, res.FinalText, res.ToolCalls, res.Usage, credits, errMsg)
	m.touchActive(th.ID)
	m.hub.Publish(th.ID, Event{
		Type: "turn_done",
		Data: map[string]any{
			"threadId":     th.ID,
			"messageId":    asstMsg.ID,
			"status":       status,
			"error":        errMsg,
			"inputTokens":  res.Usage.InputTokens,
			"outputTokens": res.Usage.OutputTokens,
		},
	})
}

func (m *Manager) finishAssistantMessage(
	threadID, msgID string,
	started time.Time,
	status, content string,
	toolCalls []llm.ToolCall,
	usage llm.Usage,
	credits int,
	errMsg string,
) {
	now := time.Now().UTC()
	dur := math.Round(now.Sub(started).Seconds()*10) / 10
	tcJSON, _ := json.Marshal(toolCalls)
	if toolCalls == nil {
		tcJSON = []byte("[]")
	}
	_, _ = m.db.ExecContext(
		context.Background(),
		m.db.Rebind(`UPDATE thread_messages SET content = ?, tool_calls_json = ?, status = ?, input_tokens = ?, output_tokens = ?, credits_charged = ?, duration_sec = ?, error = ?, finished_at = ? WHERE id = ?`),
		content, string(tcJSON), status, usage.InputTokens, usage.OutputTokens, credits, dur, errMsg, now.Format(time.RFC3339Nano), msgID,
	)
	_, _ = m.db.ExecContext(
		context.Background(),
		m.db.Rebind(`UPDATE threads SET updated_at = ? WHERE id = ?`),
		now.Format(time.RFC3339Nano), threadID,
	)
}

func (m *Manager) ensureSandboxRunning(ctx context.Context, atespace string, th *Thread) error {
	m.slotMu.Lock()
	defer m.slotMu.Unlock()

	// Refresh latest sandbox state from DB under slot lock.
	if fresh, ok := m.Get(ctx, th.ID); ok {
		*th = fresh
	}
	if th.SandboxState == SandboxRunning {
		m.touchActive(th.ID)
		return nil
	}

	// Evict LRU idle running sandboxes if at capacity.
	running := m.listRunningThreadsLocked(ctx)
	for len(running) >= m.cfg.MaxConcurrent {
		var victim *Thread
		for i := range running {
			cand := &running[i]
			if cand.ID == th.ID || m.hasActiveTurn(cand.ID) || m.hasLease(cand.ID) {
				continue
			}
			victim = cand
			break
		}
		if victim == nil {
			return fmt.Errorf("%w: all %d sandbox slots are busy", ErrSandboxConflict, m.cfg.MaxConcurrent)
		}
		if err := m.suspendLocked(ctx, m.userAtespace(ctx, victim.UserID), victim); err != nil {
			return fmt.Errorf("threads: evict idle sandbox %s: %w", victim.ID, err)
		}
		running = m.listRunningThreadsLocked(ctx)
	}

	wsName := th.AXWorkspace
	if wsName == "" {
		wsName = m.cfg.DefaultWorkspace
	}
	gwName := th.AXGateway
	if gwName == "" {
		gwName = m.cfg.DefaultGateway
	}
	if th.SandboxState == SandboxSuspended {
		if err := m.cfg.Sandbox.ResumeTask(ctx, atespace, th.AXTaskName); err != nil {
			// If task no longer exists upstream, fall back to creating a fresh idle task and syncing files.
			if err2 := m.cfg.Sandbox.EnsureIdleTask(ctx, axclient.IdleTaskSpec{
				Name:        th.AXTaskName,
				AteSpace:    atespace,
				Workspace:   wsName,
				Gateway:     gwName,
				CPULimit:    th.CPULimit,
				MemoryLimit: th.MemoryLimit,
			}); err2 != nil {
				return err2
			}
			th.DirtySync = true
		}
	} else {
		if err := m.cfg.Sandbox.EnsureIdleTask(ctx, axclient.IdleTaskSpec{
			Name:        th.AXTaskName,
			AteSpace:    atespace,
			Workspace:   wsName,
			Gateway:     gwName,
			CPULimit:    th.CPULimit,
			MemoryLimit: th.MemoryLimit,
		}); err != nil {
			return err
		}
	}

	if th.DirtySync {
		if tmpDir, mkErr := os.MkdirTemp("", "agentforge-th-sync-*"); mkErr == nil {
			if dlErr := m.storage.DownloadDir(ctx, th.ID, tmpDir); dlErr == nil {
				_ = m.cfg.Sandbox.SyncFilesToWorkspace(ctx, atespace, th.AXTaskName, tmpDir)
			}
			_ = os.RemoveAll(tmpDir)
		}
		th.DirtySync = false
	}

	th.SandboxState = SandboxRunning
	nowStr := time.Now().UTC().Format(time.RFC3339Nano)
	_, _ = m.db.ExecContext(
		context.Background(),
		m.db.Rebind(`UPDATE threads SET sandbox_state = ?, dirty_sync = 0, last_active_at = ? WHERE id = ?`),
		SandboxRunning, nowStr, th.ID,
	)
	m.hub.Publish(th.ID, Event{Type: "sandbox_state", Data: map[string]any{"threadId": th.ID, "sandboxState": SandboxRunning}})
	return nil
}

func (m *Manager) suspendLocked(ctx context.Context, atespace string, th *Thread) error {
	if th.SandboxState != SandboxRunning {
		return nil
	}
	if err := m.cfg.Sandbox.SuspendTask(ctx, atespace, th.AXTaskName); err != nil {
		return err
	}
	th.SandboxState = SandboxSuspended
	_, _ = m.db.ExecContext(
		context.Background(),
		m.db.Rebind(`UPDATE threads SET sandbox_state = ? WHERE id = ?`),
		SandboxSuspended, th.ID,
	)
	m.hub.Publish(th.ID, Event{Type: "sandbox_state", Data: map[string]any{"threadId": th.ID, "sandboxState": SandboxSuspended}})
	return nil
}

func (m *Manager) listRunningThreadsLocked(ctx context.Context) []Thread {
	rows, err := m.db.QueryContext(
		ctx,
		m.db.Rebind(`SELECT id, user_id, title, engine, model, template_id, persona_id, agent_id, ax_workspace, ax_gateway, cpu_limit, memory_limit, repo_url, repo_branch, ax_task_name, sandbox_state, dirty_sync, last_active_at, share_enabled, created_at, updated_at
			FROM threads WHERE sandbox_state = ? ORDER BY last_active_at ASC`),
		SandboxRunning,
	)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []Thread
	for rows.Next() {
		if th, err := scanThread(rows); err == nil {
			out = append(out, th)
		}
	}
	return out
}

func (m *Manager) idleLoop() {
	defer m.wg.Done()
	ticker := time.NewTicker(time.Duration(m.cfg.IdleCheckSec) * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-ticker.C:
			m.suspendIdleOnce()
		}
	}
}

func (m *Manager) suspendIdleOnce() {
	cutoff := time.Now().UTC().Add(-time.Duration(m.cfg.IdleSuspendSec) * time.Second)
	m.slotMu.Lock()
	defer m.slotMu.Unlock()
	for _, th := range m.listRunningThreadsLocked(m.ctx) {
		if th.LastActiveAt.After(cutoff) || m.hasActiveTurn(th.ID) || m.hasLease(th.ID) {
			continue
		}
		ctx, cancel := context.WithTimeout(m.ctx, 30*time.Second)
		_ = m.suspendLocked(ctx, m.userAtespace(ctx, th.UserID), &th)
		cancel()
	}
}

func (m *Manager) loadLLMHistory(ctx context.Context, threadID, excludeMsgID string) []llm.Message {
	msgs, err := m.ListMessages(ctx, threadID)
	if err != nil {
		return nil
	}

	var out []llm.Message
	for _, msg := range msgs {
		if msg.ID == excludeMsgID || msg.Status != "completed" {
			continue
		}
		if msg.Role == "user" {
			out = append(out, llm.Message{Role: "user", Content: msg.Content})
			continue
		}
		if msg.Role == "assistant" {
			content := strings.TrimSpace(msg.Content)
			if content == "" && len(msg.ToolCalls) > 0 {
				names := make([]string, 0, len(msg.ToolCalls))
				for _, tc := range msg.ToolCalls {
					if tc.Name != "" {
						names = append(names, tc.Name)
					}
				}
				if len(names) > 0 {
					content = "[Ran tools: " + strings.Join(names, ", ") + "]"
				}
			}
			if content != "" {
				out = append(out, llm.Message{
					Role:    "assistant",
					Content: content,
				})
			}
		}
	}
	return out
}

func (m *Manager) touchActive(threadID string) {
	nowStr := time.Now().UTC().Format(time.RFC3339Nano)
	_, _ = m.db.ExecContext(context.Background(), m.db.Rebind(`UPDATE threads SET last_active_at = ? WHERE id = ?`), nowStr, threadID)
}

func (m *Manager) hasActiveTurn(threadID string) bool {
	m.turnsMu.Lock()
	_, ok := m.activeTurns[threadID]
	m.turnsMu.Unlock()
	return ok
}

func (m *Manager) clearTurn(threadID string, cancel context.CancelFunc) {
	cancel()
	m.turnsMu.Lock()
	delete(m.activeTurns, threadID)
	m.turnsMu.Unlock()
}

func (m *Manager) userAtespace(ctx context.Context, userID string) string {
	var atespace string
	_ = m.db.QueryRowContext(ctx, m.db.Rebind(`SELECT atespace FROM users WHERE id = ?`), userID).Scan(&atespace)
	if strings.TrimSpace(atespace) == "" {
		return "default"
	}
	return atespace
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanThread(r rowScanner) (Thread, error) {
	var th Thread
	var dirtyInt, shareInt int
	var lastStr, createdStr, updatedStr string
	err := r.Scan(
		&th.ID, &th.UserID, &th.Title, &th.Engine, &th.Model, &th.TemplateID, &th.PersonaID,
		&th.AgentID, &th.AXWorkspace, &th.AXGateway, &th.CPULimit, &th.MemoryLimit,
		&th.RepoURL, &th.RepoBranch, &th.AXTaskName, &th.SandboxState, &dirtyInt,
		&lastStr, &shareInt, &createdStr, &updatedStr,
	)
	if err != nil {
		return Thread{}, err
	}
	th.DirtySync = dirtyInt != 0
	th.ShareEnabled = shareInt != 0
	th.LastActiveAt, _ = time.Parse(time.RFC3339Nano, lastStr)
	th.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdStr)
	th.UpdatedAt, _ = time.Parse(time.RFC3339Nano, updatedStr)
	return th, nil
}

func newHexID(nBytes int) string {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

// BuildFileTree converts flat slash-separated paths into a sorted hierarchical tree.
type FileNode struct {
	Name     string      `json:"name"`
	Path     string      `json:"path"`
	Type     string      `json:"type"` // "dir" or "file"
	Children []*FileNode `json:"children,omitempty"`
}

func BuildFileTree(paths []string) []*FileNode {
	root := &FileNode{Type: "dir"}
	for _, p := range paths {
		parts := strings.Split(strings.Trim(p, "/"), "/")
		cur := root
		var prefix string
		for i, part := range parts {
			if part == "" {
				continue
			}
			if prefix == "" {
				prefix = part
			} else {
				prefix += "/" + part
			}
			isFile := i == len(parts)-1
			var next *FileNode
			for _, ch := range cur.Children {
				if ch.Name == part {
					next = ch
					break
				}
			}
			if next == nil {
				kind := "dir"
				if isFile {
					kind = "file"
				}
				next = &FileNode{Name: part, Path: prefix, Type: kind}
				cur.Children = append(cur.Children, next)
			}
			cur = next
		}
	}
	sortTree(root.Children)
	return root.Children
}

func sortTree(nodes []*FileNode) {
	slices.SortFunc(nodes, func(a, b *FileNode) int {
		if a.Type != b.Type {
			if a.Type == "dir" {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Name, b.Name)
	})
	for _, n := range nodes {
		if len(n.Children) > 0 {
			sortTree(n.Children)
		}
	}
}
