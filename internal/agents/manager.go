// Package agents manages declarative Agent definitions (analogous to kagent
// Agent CRDs) bound to AX Workspaces, AX Gateways, tool policies, and models.
package agents

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/fzzzn/ax-agent-poc/internal/auth"
	"github.com/fzzzn/ax-agent-poc/internal/axclient"
	"github.com/fzzzn/ax-agent-poc/internal/db"
)

var (
	ErrAgentNotFound = errors.New("agents: agent not found")
	ErrForbidden     = errors.New("agents: forbidden")
	ErrInvalidInput  = errors.New("agents: invalid input")
)

// ValidTools lists all built-in sandbox tool names enforceable per Agent.
var ValidTools = []string{"bash", "read_file", "write_file", "edit_file", "list_files", "grep"}

// Agent defines a reusable declarative agent profile.
type Agent struct {
	ID           string    `json:"id"`
	UserID       string    `json:"userId,omitempty"`
	Slug         string    `json:"slug"`
	Name         string    `json:"name"`
	Description  string    `json:"description"`
	SystemPrompt string    `json:"systemPrompt"`
	Engine       string    `json:"engine"` // "builtin" | "omp"
	Model        string    `json:"model"`
	AXWorkspace  string    `json:"axWorkspace"`
	AXGateway    string    `json:"axGateway"`
	Tools        []string  `json:"tools"`
	CPULimit     string    `json:"cpuLimit"`
	MemoryLimit  string    `json:"memoryLimit"`
	IsSystem     bool      `json:"isSystem"`
	CreatedAt    time.Time `json:"createdAt"`
	UpdatedAt    time.Time `json:"updatedAt"`
}

// CreateInput creates a custom Agent.
type CreateInput struct {
	Name         string   `json:"name"`
	Description  string   `json:"description"`
	SystemPrompt string   `json:"systemPrompt"`
	Engine       string   `json:"engine"`
	Model        string   `json:"model"`
	AXWorkspace  string   `json:"axWorkspace"`
	AXGateway    string   `json:"axGateway"`
	Tools        []string `json:"tools"`
	CPULimit     string   `json:"cpuLimit"`
	MemoryLimit  string   `json:"memoryLimit"`
}

// PatchInput updates fields on an existing Agent.
type PatchInput struct {
	Name         *string   `json:"name"`
	Description  *string   `json:"description"`
	SystemPrompt *string   `json:"systemPrompt"`
	Engine       *string   `json:"engine"`
	Model        *string   `json:"model"`
	AXWorkspace  *string   `json:"axWorkspace"`
	AXGateway    *string   `json:"axGateway"`
	Tools        *[]string `json:"tools"`
	CPULimit     *string   `json:"cpuLimit"`
	MemoryLimit  *string   `json:"memoryLimit"`
}

// Manager persists and resolves declarative Agents.
type Manager struct {
	db *db.DB
}

// NewManager creates an Agents Manager.
func NewManager(database *db.DB) *Manager {
	return &Manager{db: database}
}

// EnsureDefaults idempotently seeds the 4 curated system agents.
func (m *Manager) EnsureDefaults(ctx context.Context, defaultWorkspace, defaultGateway, defaultModel string) error {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	defaults := []struct {
		id           string
		slug         string
		name         string
		description  string
		systemPrompt string
		engine       string
		model        string
		tools        []string
		cpu          string
		mem          string
	}{
		{
			id:           "ag-sys-fullstack",
			slug:         "fullstack-builder",
			name:         "Fullstack Builder",
			description:  "Fast multi-step web & app builder inside a checkpointed gVisor sandbox with live preview.",
			systemPrompt: "You are Fullstack Builder, an autonomous software engineer inside /workspace. Inspect existing files first, write clean self-contained or relative-asset web apps, and verify with bash.",
			engine:       "builtin",
			model:        defaultModel,
			tools:        slices.Clone(ValidTools),
			cpu:          "1",
			mem:          "2Gi",
		},
		{
			id:           "ag-sys-zerosecret",
			slug:         "zero-secret-coder",
			name:         "AX Zero-Secret Coder",
			description:  "Runs OMP directly inside the gVisor Actor; LLM & API credentials are injected solely by atenet-egress Envoy.",
			systemPrompt: "",
			engine:       "omp",
			model:        "",
			tools:        slices.Clone(ValidTools),
			cpu:          "1",
			mem:          "2Gi",
		},
		{
			id:           "ag-sys-auditor",
			slug:         "code-auditor",
			name:         "Read-Only Security Auditor",
			description:  "Least-privilege code & security reviewer restricted to read_file, list_files, and grep (no shell or writes).",
			systemPrompt: "You are a strict read-only Security & Code Auditor. Inspect /workspace using list_files, read_file, and grep only. Never attempt writes or shell execution. Report concrete findings with file paths and line numbers.",
			engine:       "builtin",
			model:        defaultModel,
			tools:        []string{"read_file", "list_files", "grep"},
			cpu:          "1",
			mem:          "1Gi",
		},
		{
			id:           "ag-sys-python",
			slug:         "python-engineer",
			name:         "Python & Automation Engineer",
			description:  "Builds and tests Python CLIs, data pipelines, and automation scripts with pytest verification.",
			systemPrompt: "You are a Python Engineer inside /workspace. Write clean modular Python code with unit tests and run pytest via bash to verify before finishing.",
			engine:       "builtin",
			model:        defaultModel,
			tools:        slices.Clone(ValidTools),
			cpu:          "1",
			mem:          "2Gi",
		},
	}

	for _, d := range defaults {
		var exists int
		err := m.db.QueryRowContext(ctx, m.db.Rebind(`SELECT COUNT(1) FROM agents WHERE id = ?`), d.id).Scan(&exists)
		if err != nil {
			return err
		}
		if exists > 0 {
			continue
		}
		toolsJSON, _ := json.Marshal(d.tools)
		_, err = m.db.ExecContext(
			ctx,
			m.db.Rebind(`INSERT INTO agents (id, user_id, slug, name, description, system_prompt, engine, model, ax_workspace, ax_gateway, tools_json, cpu_limit, memory_limit, is_system, created_at, updated_at)
				VALUES (?, NULL, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?)`),
			d.id, d.slug, d.name, d.description, d.systemPrompt, d.engine, d.model,
			defaultWorkspace, defaultGateway, string(toolsJSON), d.cpu, d.mem, now, now,
		)
		if err != nil {
			return fmt.Errorf("agents: seed %s: %w", d.id, err)
		}
	}
	return nil
}

// List returns all system agents and custom agents owned by userID.
func (m *Manager) List(ctx context.Context, userID string) ([]Agent, error) {
	rows, err := m.db.QueryContext(
		ctx,
		m.db.Rebind(`SELECT id, COALESCE(user_id, ''), slug, name, description, system_prompt, engine, model, ax_workspace, ax_gateway, tools_json, cpu_limit, memory_limit, is_system, created_at, updated_at
			FROM agents WHERE is_system = 1 OR user_id = ? ORDER BY is_system DESC, created_at DESC`),
		userID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Agent, 0)
	for rows.Next() {
		ag, err := scanAgent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, ag)
	}
	return out, rows.Err()
}

// Get returns a system agent or a custom agent owned by userID.
func (m *Manager) Get(ctx context.Context, userID, id string) (Agent, error) {
	row := m.db.QueryRowContext(
		ctx,
		m.db.Rebind(`SELECT id, COALESCE(user_id, ''), slug, name, description, system_prompt, engine, model, ax_workspace, ax_gateway, tools_json, cpu_limit, memory_limit, is_system, created_at, updated_at
			FROM agents WHERE id = ? AND (is_system = 1 OR user_id = ?)`),
		id, userID,
	)
	ag, err := scanAgent(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Agent{}, ErrAgentNotFound
	}
	return ag, err
}

// Create inserts a user-owned declarative Agent.
func (m *Manager) Create(ctx context.Context, user auth.User, in CreateInput) (Agent, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" || len(name) > 80 {
		return Agent{}, fmt.Errorf("%w: name must be 1..80 characters", ErrInvalidInput)
	}
	engine := strings.ToLower(strings.TrimSpace(in.Engine))
	if engine == "" {
		engine = "builtin"
	}
	if engine != "builtin" && engine != "omp" {
		return Agent{}, fmt.Errorf("%w: engine must be builtin or omp", ErrInvalidInput)
	}
	ws := strings.TrimSpace(in.AXWorkspace)
	if ws != "" && !axclient.ValidResourceName(ws) {
		return Agent{}, fmt.Errorf("%w: invalid axWorkspace name", ErrInvalidInput)
	}
	gw := strings.TrimSpace(in.AXGateway)
	if gw != "" && !axclient.ValidResourceName(gw) {
		return Agent{}, fmt.Errorf("%w: invalid axGateway name", ErrInvalidInput)
	}
	tools, err := sanitizeTools(in.Tools)
	if err != nil {
		return Agent{}, err
	}
	cpu := strings.TrimSpace(in.CPULimit)
	if cpu == "" {
		cpu = "1"
	}
	mem := strings.TrimSpace(in.MemoryLimit)
	if mem == "" {
		mem = "2Gi"
	}

	now := time.Now().UTC()
	nowStr := now.Format(time.RFC3339Nano)
	id := "ag-" + newHexID(8)
	slug := slugify(name)
	toolsJSON, _ := json.Marshal(tools)

	_, err = m.db.ExecContext(
		ctx,
		m.db.Rebind(`INSERT INTO agents (id, user_id, slug, name, description, system_prompt, engine, model, ax_workspace, ax_gateway, tools_json, cpu_limit, memory_limit, is_system, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?)`),
		id, user.ID, slug, name, strings.TrimSpace(in.Description), strings.TrimSpace(in.SystemPrompt),
		engine, strings.TrimSpace(in.Model), ws, gw, string(toolsJSON), cpu, mem, nowStr, nowStr,
	)
	if err != nil {
		return Agent{}, err
	}
	return Agent{
		ID:           id,
		UserID:       user.ID,
		Slug:         slug,
		Name:         name,
		Description:  strings.TrimSpace(in.Description),
		SystemPrompt: strings.TrimSpace(in.SystemPrompt),
		Engine:       engine,
		Model:        strings.TrimSpace(in.Model),
		AXWorkspace:  ws,
		AXGateway:    gw,
		Tools:        tools,
		CPULimit:     cpu,
		MemoryLimit:  mem,
		IsSystem:     false,
		CreatedAt:    now,
		UpdatedAt:    now,
	}, nil
}

// Update modifies an Agent owned by user (or any system agent if user is admin).
func (m *Manager) Update(ctx context.Context, user auth.User, id string, patch PatchInput) (Agent, error) {
	ag, err := m.Get(ctx, user.ID, id)
	if err != nil {
		return Agent{}, err
	}
	if ag.IsSystem && user.Role != "admin" {
		return Agent{}, fmt.Errorf("%w: only admins may edit system agents", ErrForbidden)
	}
	if !ag.IsSystem && ag.UserID != user.ID && user.Role != "admin" {
		return Agent{}, ErrForbidden
	}

	if patch.Name != nil {
		n := strings.TrimSpace(*patch.Name)
		if n == "" || len(n) > 80 {
			return Agent{}, fmt.Errorf("%w: name must be 1..80 characters", ErrInvalidInput)
		}
		ag.Name = n
		ag.Slug = slugify(n)
	}
	if patch.Description != nil {
		ag.Description = strings.TrimSpace(*patch.Description)
	}
	if patch.SystemPrompt != nil {
		ag.SystemPrompt = strings.TrimSpace(*patch.SystemPrompt)
	}
	if patch.Engine != nil {
		e := strings.ToLower(strings.TrimSpace(*patch.Engine))
		if e != "builtin" && e != "omp" {
			return Agent{}, fmt.Errorf("%w: engine must be builtin or omp", ErrInvalidInput)
		}
		ag.Engine = e
	}
	if patch.Model != nil {
		ag.Model = strings.TrimSpace(*patch.Model)
	}
	if patch.AXWorkspace != nil {
		ws := strings.TrimSpace(*patch.AXWorkspace)
		if ws != "" && !axclient.ValidResourceName(ws) {
			return Agent{}, fmt.Errorf("%w: invalid axWorkspace name", ErrInvalidInput)
		}
		ag.AXWorkspace = ws
	}
	if patch.AXGateway != nil {
		gw := strings.TrimSpace(*patch.AXGateway)
		if gw != "" && !axclient.ValidResourceName(gw) {
			return Agent{}, fmt.Errorf("%w: invalid axGateway name", ErrInvalidInput)
		}
		ag.AXGateway = gw
	}
	if patch.Tools != nil {
		tools, err := sanitizeTools(*patch.Tools)
		if err != nil {
			return Agent{}, err
		}
		ag.Tools = tools
	}
	if patch.CPULimit != nil && strings.TrimSpace(*patch.CPULimit) != "" {
		ag.CPULimit = strings.TrimSpace(*patch.CPULimit)
	}
	if patch.MemoryLimit != nil && strings.TrimSpace(*patch.MemoryLimit) != "" {
		ag.MemoryLimit = strings.TrimSpace(*patch.MemoryLimit)
	}

	ag.UpdatedAt = time.Now().UTC()
	toolsJSON, _ := json.Marshal(ag.Tools)
	_, err = m.db.ExecContext(
		ctx,
		m.db.Rebind(`UPDATE agents SET slug = ?, name = ?, description = ?, system_prompt = ?, engine = ?, model = ?, ax_workspace = ?, ax_gateway = ?, tools_json = ?, cpu_limit = ?, memory_limit = ?, updated_at = ? WHERE id = ?`),
		ag.Slug, ag.Name, ag.Description, ag.SystemPrompt, ag.Engine, ag.Model, ag.AXWorkspace, ag.AXGateway,
		string(toolsJSON), ag.CPULimit, ag.MemoryLimit, ag.UpdatedAt.Format(time.RFC3339Nano), ag.ID,
	)
	return ag, err
}

// Delete removes a custom Agent (or system agent for admin).
func (m *Manager) Delete(ctx context.Context, user auth.User, id string) error {
	ag, err := m.Get(ctx, user.ID, id)
	if err != nil {
		return err
	}
	if ag.IsSystem && user.Role != "admin" {
		return fmt.Errorf("%w: only admins may delete system agents", ErrForbidden)
	}
	if !ag.IsSystem && ag.UserID != user.ID && user.Role != "admin" {
		return ErrForbidden
	}
	_, err = m.db.ExecContext(ctx, m.db.Rebind(`DELETE FROM agents WHERE id = ?`), ag.ID)
	return err
}

func sanitizeTools(tools []string) ([]string, error) {
	if len(tools) == 0 {
		return slices.Clone(ValidTools), nil
	}
	seen := map[string]bool{}
	var out []string
	for _, raw := range tools {
		t := strings.TrimSpace(raw)
		if t == "" {
			continue
		}
		if !slices.Contains(ValidTools, t) {
			return nil, fmt.Errorf("%w: unknown tool %q", ErrInvalidInput, t)
		}
		if !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: at least one tool must be enabled", ErrInvalidInput)
	}
	return out, nil
}

func slugify(s string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			lastDash = false
		} else if !lastDash && b.Len() > 0 {
			b.WriteByte('-')
			lastDash = true
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "agent"
	}
	return out
}

func newHexID(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanAgent(s rowScanner) (Agent, error) {
	var ag Agent
	var toolsJSON, createdStr, updatedStr string
	var isSys int
	if err := s.Scan(
		&ag.ID, &ag.UserID, &ag.Slug, &ag.Name, &ag.Description, &ag.SystemPrompt,
		&ag.Engine, &ag.Model, &ag.AXWorkspace, &ag.AXGateway, &toolsJSON,
		&ag.CPULimit, &ag.MemoryLimit, &isSys, &createdStr, &updatedStr,
	); err != nil {
		return Agent{}, err
	}
	ag.IsSystem = isSys != 0
	_ = json.Unmarshal([]byte(toolsJSON), &ag.Tools)
	ag.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdStr)
	ag.UpdatedAt, _ = time.Parse(time.RFC3339Nano, updatedStr)
	return ag, nil
}
