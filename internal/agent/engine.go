// Package agent implements the pluggable agent execution engines (BuiltinEngine
// and OMPEngine) operating inside persistent AX sandboxes.
package agent

import (
	"context"

	"github.com/fzzzn/ax-agent-poc/internal/axclient"
	"github.com/fzzzn/ax-agent-poc/internal/llm"
)

// Sandbox is the minimal sandbox execution surface required by agent engines.
type Sandbox interface {
	ExecTool(ctx context.Context, atespace, name string, req axclient.ToolRPCRequest) (axclient.ToolRPCResponse, error)
	RunOMPTurn(ctx context.Context, atespace, name, model, prompt string, onLine func(string)) (string, error)
}

// TurnEvent represents an incremental update emitted while a turn is running.
type TurnEvent struct {
	Kind       string         // "status", "thinking_delta", "text_delta", "tool_call", "tool_result", "error"
	Delta      string         `json:"delta,omitempty"`
	Status     string         `json:"status,omitempty"`
	ToolCallID string         `json:"toolCallId,omitempty"`
	ToolName   string         `json:"toolName,omitempty"`
	Input      string         `json:"input,omitempty"`
	Output     string         `json:"output,omitempty"`
	IsError    bool           `json:"isError,omitempty"`
	Error      string         `json:"error,omitempty"`
	Meta       map[string]any `json:"meta,omitempty"`
}

// TurnRequest configures one agent turn on a thread.
type TurnRequest struct {
	ThreadID     string
	AteSpace     string
	TaskName     string
	Prompt       string
	SystemPrompt string
	AllowedTools []string
	History      []llm.Message
	LLMClient    llm.Client
	Model        string
	MaxToolSteps int
}

// TurnResult summarizes a completed or cancelled turn.
type TurnResult struct {
	FinalText    string
	Thinking     string
	ToolCalls    []llm.ToolCall
	NewMessages  []llm.Message
	Usage        llm.Usage
}

// Engine executes one user turn against a running sandbox.
type Engine interface {
	Name() string
	RunTurn(ctx context.Context, sb Sandbox, req TurnRequest, emit func(TurnEvent)) (TurnResult, error)
}
