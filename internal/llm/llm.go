// Package llm provides vendor-neutral OpenAI-compatible and Anthropic
// streaming clients, history normalization, and a dynamic provider registry.
package llm

import (
	"context"
	"encoding/json"
	"strings"
)

// ProviderKind identifies the wire protocol spoken by a provider endpoint.
type ProviderKind string

const (
	KindOpenAI    ProviderKind = "openai"
	KindAnthropic ProviderKind = "anthropic"
)

// ProviderConfig describes a configured LLM provider endpoint.
type ProviderConfig struct {
	ID      string       `json:"id"`
	Name    string       `json:"name"`
	Kind    ProviderKind `json:"kind"`
	BaseURL string       `json:"baseUrl"`
	APIKey  string       `json:"apiKey,omitempty"`
	Models  []string     `json:"models"`
	Enabled bool         `json:"enabled"`
	Source  string       `json:"source,omitempty"` // "env" or "db"
}

// ProviderView is a redacted provider summary safe to return over HTTP.
type ProviderView struct {
	ID        string       `json:"id"`
	Name      string       `json:"name"`
	Kind      ProviderKind `json:"kind"`
	BaseURL   string       `json:"baseUrl"`
	HasAPIKey bool         `json:"hasApiKey"`
	Models    []string     `json:"models"`
	Enabled   bool         `json:"enabled"`
	Source    string       `json:"source"`
	ReadOnly  bool         `json:"readOnly"`
}

// ModelInfo describes one selectable model in the UI.
type ModelInfo struct {
	ID           string       `json:"id"` // "<providerID>/<modelName>"
	Name         string       `json:"name"`
	ProviderID   string       `json:"providerId"`
	ProviderName string       `json:"providerName"`
	Kind         ProviderKind `json:"kind"`
}

// ToolCall represents a single model tool invocation.
type ToolCall struct {
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

// Message is a provider-agnostic conversation message.
type Message struct {
	Role       string     `json:"role"` // "user", "assistant", "tool"
	Content    string     `json:"content,omitempty"`
	Thinking   string     `json:"thinking,omitempty"`
	ToolCalls  []ToolCall `json:"toolCalls,omitempty"`
	ToolCallID string     `json:"toolCallId,omitempty"`
	ToolName   string     `json:"toolName,omitempty"`
	IsError    bool       `json:"isError,omitempty"`
}

// ToolDef defines a tool exposed to the model.
type ToolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

// ChatRequest configures a single streaming completion request.
type ChatRequest struct {
	Model     string
	System    string
	Messages  []Message
	Tools     []ToolDef
	MaxTokens int
}

// Usage captures token consumption reported by a provider.
type Usage struct {
	InputTokens  int `json:"inputTokens"`
	OutputTokens int `json:"outputTokens"`
}

// StreamEvent is emitted incrementally during Client.Stream.
type StreamEvent struct {
	Type     string    // "thinking_delta", "text_delta", "tool_call", "usage", "done"
	Delta    string
	ToolCall *ToolCall
	Usage    *Usage
}

// Client streams chat completions from a single provider.
type Client interface {
	Kind() ProviderKind
	Stream(ctx context.Context, req ChatRequest, emit func(StreamEvent)) (Usage, error)
}

// NormalizeHistory sanitizes conversation history before sending it to a
// specific provider kind:
//   - Drops system messages (passed separately via ChatRequest.System).
//   - Preserves Thinking for Anthropic, and for OpenAI-compatible endpoints
//     when an assistant message has tool_calls after the latest user message
//     (in-turn tool loop, required by DeepSeek thinking mode).
//   - Synthesizes error tool_results for any assistant tool_calls lacking results
//     (e.g., from a cancelled turn).
//   - Drops orphan tool_result messages without a matching preceding tool_call.
//   - Merges consecutive user text messages and ensures history starts with user.
func NormalizeHistory(kind ProviderKind, msgs []Message) []Message {
	if len(msgs) == 0 {
		return nil
	}
	lastUserIdx := -1
	for i, m := range msgs {
		if strings.ToLower(strings.TrimSpace(m.Role)) == "user" {
			lastUserIdx = i
		}
	}
	var out []Message
	pending := map[string]ToolCall{}
	var pendingOrder []string

	flushPending := func() {
		for _, id := range pendingOrder {
			if tc, ok := pending[id]; ok {
				out = append(out, Message{
					Role:       "tool",
					ToolCallID: tc.ID,
					ToolName:   tc.Name,
					Content:    "Tool execution was cancelled.",
					IsError:    true,
				})
			}
		}
		pending = map[string]ToolCall{}
		pendingOrder = nil
	}

	for idx, m := range msgs {
		role := strings.ToLower(strings.TrimSpace(m.Role))
		switch role {
		case "system":
			continue
		case "tool":
			if m.ToolCallID == "" {
				continue
			}
			if _, ok := pending[m.ToolCallID]; !ok {
				continue
			}
			delete(pending, m.ToolCallID)
			out = append(out, Message{
				Role:       "tool",
				ToolCallID: m.ToolCallID,
				ToolName:   m.ToolName,
				Content:    m.Content,
				IsError:    m.IsError,
			})
		case "assistant":
			flushPending()
			cp := Message{
				Role:    "assistant",
				Content: m.Content,
			}
			if kind == KindAnthropic || (kind == KindOpenAI && len(m.ToolCalls) > 0 && idx > lastUserIdx) {
				cp.Thinking = m.Thinking
			}
			if len(m.ToolCalls) > 0 {
				cp.ToolCalls = make([]ToolCall, len(m.ToolCalls))
				copy(cp.ToolCalls, m.ToolCalls)
				for _, tc := range cp.ToolCalls {
					if tc.ID != "" {
						pending[tc.ID] = tc
						pendingOrder = append(pendingOrder, tc.ID)
					}
				}
			}
			if cp.Content == "" && cp.Thinking == "" && len(cp.ToolCalls) == 0 {
				continue
			}
			out = append(out, cp)
		default: // "user"
			flushPending()
			if len(out) > 0 && out[len(out)-1].Role == "user" {
				if out[len(out)-1].Content == "" {
					out[len(out)-1].Content = m.Content
				} else if m.Content != "" {
					out[len(out)-1].Content += "\n\n" + m.Content
				}
				continue
			}
			out = append(out, Message{
				Role:    "user",
				Content: m.Content,
			})
		}
	}
	flushPending()

	for len(out) > 0 && out[0].Role != "user" {
		out = out[1:]
	}
	return out
}
