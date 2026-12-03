package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"
)

// OpenAIClient talks to any OpenAI-compatible /chat/completions SSE endpoint.
type OpenAIClient struct {
	BaseURL    string
	APIKey     string
	HTTPClient *http.Client
}

// NewOpenAIClient creates an OpenAI-compatible streaming client.
func NewOpenAIClient(baseURL, apiKey string) *OpenAIClient {
	return &OpenAIClient{
		BaseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		APIKey:  strings.TrimSpace(apiKey),
		HTTPClient: &http.Client{
			Timeout: 5 * time.Minute,
		},
	}
}

func (c *OpenAIClient) Kind() ProviderKind { return KindOpenAI }

type openAIMsg struct {
	Role             string           `json:"role"`
	Content          string           `json:"content"`
	ReasoningContent string           `json:"reasoning_content,omitempty"`
	ToolCalls        []openAIToolCall `json:"tool_calls,omitempty"`
	ToolCallID       string           `json:"tool_call_id,omitempty"`
	Name             string           `json:"name,omitempty"`
}

type openAIToolCall struct {
	ID       string             `json:"id"`
	Type     string             `json:"type"`
	Function openAIFuncCallBody `json:"function"`
}

type openAIFuncCallBody struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type openAITool struct {
	Type     string            `json:"type"`
	Function openAIToolFuncDef `json:"function"`
}

type openAIToolFuncDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters"`
}

func (c *OpenAIClient) Stream(ctx context.Context, req ChatRequest, emit func(StreamEvent)) (Usage, error) {
	if c.BaseURL == "" {
		return Usage{}, fmt.Errorf("llm/openai: empty base URL")
	}

	type attempt struct {
		includeUsage     bool
		includeReasoning bool
	}
	attempts := []attempt{
		{includeUsage: true, includeReasoning: true},
		{includeUsage: false, includeReasoning: true},
		{includeUsage: false, includeReasoning: false},
	}

	var lastErr error
	for i, att := range attempts {
		resp, hadReasoning, err := c.doRequest(ctx, req, att.includeUsage, att.includeReasoning)
		if err != nil {
			return Usage{}, err
		}

		hasNext := i+1 < len(attempts) && (attempts[i+1].includeReasoning || hadReasoning)
		if (resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnprocessableEntity) && hasNext {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
			_ = resp.Body.Close()
			return Usage{}, fmt.Errorf("llm/openai: status %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
		}

		emitted := false
		wrappedEmit := func(ev StreamEvent) {
			if ev.Type == "thinking_delta" || ev.Type == "text_delta" || ev.Type == "tool_call" {
				emitted = true
			}
			if emit != nil {
				emit(ev)
			}
		}
		usage, streamErr := parseOpenAISSE(resp.Body, wrappedEmit)
		_ = resp.Body.Close()
		if streamErr == nil {
			return usage, nil
		}
		lastErr = streamErr
		if emitted || !hasNext {
			return usage, streamErr
		}
	}
	return Usage{}, lastErr
}

func (c *OpenAIClient) doRequest(ctx context.Context, req ChatRequest, includeUsage, includeReasoning bool) (*http.Response, bool, error) {
	msgs := make([]openAIMsg, 0, len(req.Messages)+1)
	if strings.TrimSpace(req.System) != "" {
		msgs = append(msgs, openAIMsg{Role: "system", Content: req.System})
	}
	hadReasoning := false
	for _, m := range NormalizeHistory(KindOpenAI, req.Messages) {
		switch m.Role {
		case "assistant":
			om := openAIMsg{Role: "assistant", Content: m.Content}
			if includeReasoning && m.Thinking != "" {
				om.ReasoningContent = m.Thinking
				hadReasoning = true
			}
			for _, tc := range m.ToolCalls {
				args := string(tc.Input)
				if strings.TrimSpace(args) == "" {
					args = "{}"
				}
				om.ToolCalls = append(om.ToolCalls, openAIToolCall{
					ID:   tc.ID,
					Type: "function",
					Function: openAIFuncCallBody{
						Name:      tc.Name,
						Arguments: args,
					},
				})
			}
			msgs = append(msgs, om)
		case "tool":
			msgs = append(msgs, openAIMsg{
				Role:       "tool",
				ToolCallID: m.ToolCallID,
				Name:       m.ToolName,
				Content:    m.Content,
			})
		default:
			msgs = append(msgs, openAIMsg{
				Role:    "user",
				Content: m.Content,
			})
		}
	}

	payload := map[string]any{
		"model":    req.Model,
		"messages": msgs,
		"stream":   true,
	}
	if req.MaxTokens > 0 {
		payload["max_tokens"] = req.MaxTokens
	}
	if includeUsage {
		payload["stream_options"] = map[string]any{"include_usage": true}
	}
	if len(req.Tools) > 0 {
		tools := make([]openAITool, 0, len(req.Tools))
		for _, t := range req.Tools {
			params := t.Parameters
			if params == nil {
				params = map[string]any{"type": "object", "properties": map[string]any{}}
			}
			tools = append(tools, openAITool{
				Type: "function",
				Function: openAIToolFuncDef{
					Name:        t.Name,
					Description: t.Description,
					Parameters:  params,
				},
			})
		}
		payload["tools"] = tools
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return nil, hadReasoning, fmt.Errorf("llm/openai: marshal request: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, hadReasoning, fmt.Errorf("llm/openai: build request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	if c.APIKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.APIKey)
	}
	client := c.HTTPClient
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(httpReq)
	return resp, hadReasoning, err
}

func parseOpenAISSE(r io.Reader, emit func(StreamEvent)) (Usage, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)

	type tcAcc struct {
		id   string
		name string
		args strings.Builder
	}
	toolCalls := map[int]*tcAcc{}
	var total Usage

	flushTools := func() {
		if len(toolCalls) == 0 {
			return
		}
		indices := make([]int, 0, len(toolCalls))
		for idx := range toolCalls {
			indices = append(indices, idx)
		}
		sort.Ints(indices)
		for _, idx := range indices {
			acc := toolCalls[idx]
			raw := strings.TrimSpace(acc.args.String())
			if raw == "" || !json.Valid([]byte(raw)) {
				raw = "{}"
			}
			id := acc.id
			if id == "" {
				id = fmt.Sprintf("call_%d", idx)
			}
			if emit != nil {
				emit(StreamEvent{
					Type: "tool_call",
					ToolCall: &ToolCall{
						ID:    id,
						Name:  acc.name,
						Input: json.RawMessage(raw),
					},
				})
			}
		}
		toolCalls = map[int]*tcAcc{}
	}

	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" {
			continue
		}
		if data == "[DONE]" {
			break
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content          string `json:"content"`
					ReasoningContent string `json:"reasoning_content"`
					Reasoning        string `json:"reasoning"`
					ToolCalls        []struct {
						Index    int    `json:"index"`
						ID       string `json:"id"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
				FinishReason *string `json:"finish_reason"`
			} `json:"choices"`
			Usage *struct {
				PromptTokens     int `json:"prompt_tokens"`
				CompletionTokens int `json:"completion_tokens"`
			} `json:"usage"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			continue
		}
		if chunk.Error != nil && chunk.Error.Message != "" {
			return total, fmt.Errorf("llm/openai: stream error: %s", chunk.Error.Message)
		}
		if chunk.Usage != nil {
			total.InputTokens = chunk.Usage.PromptTokens
			total.OutputTokens = chunk.Usage.CompletionTokens
			if emit != nil {
				u := total
				emit(StreamEvent{Type: "usage", Usage: &u})
			}
		}
		for _, ch := range chunk.Choices {
			reasoning := ch.Delta.ReasoningContent
			if reasoning == "" {
				reasoning = ch.Delta.Reasoning
			}
			if reasoning != "" && emit != nil {
				emit(StreamEvent{Type: "thinking_delta", Delta: reasoning})
			}
			if ch.Delta.Content != "" && emit != nil {
				emit(StreamEvent{Type: "text_delta", Delta: ch.Delta.Content})
			}
			for _, tc := range ch.Delta.ToolCalls {
				acc := toolCalls[tc.Index]
				if acc == nil {
					acc = &tcAcc{}
					toolCalls[tc.Index] = acc
				}
				if tc.ID != "" {
					acc.id = tc.ID
				}
				if tc.Function.Name != "" {
					acc.name += tc.Function.Name
				}
				if tc.Function.Arguments != "" {
					acc.args.WriteString(tc.Function.Arguments)
				}
			}
			if ch.FinishReason != nil && *ch.FinishReason != "" {
				flushTools()
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return total, fmt.Errorf("llm/openai: read stream: %w", err)
	}
	flushTools()
	if emit != nil {
		emit(StreamEvent{Type: "done"})
	}
	return total, nil
}
