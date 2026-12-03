package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// AnthropicClient talks to the Anthropic /v1/messages SSE API.
type AnthropicClient struct {
	BaseURL    string
	APIKey     string
	HTTPClient *http.Client
}

// NewAnthropicClient creates an Anthropic streaming client.
func NewAnthropicClient(baseURL, apiKey string) *AnthropicClient {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		base = "https://api.anthropic.com"
	}
	return &AnthropicClient{
		BaseURL: base,
		APIKey:  strings.TrimSpace(apiKey),
		HTTPClient: &http.Client{
			Timeout: 5 * time.Minute,
		},
	}
}

func (c *AnthropicClient) Kind() ProviderKind { return KindAnthropic }

func (c *AnthropicClient) Stream(ctx context.Context, req ChatRequest, emit func(StreamEvent)) (Usage, error) {
	if c.BaseURL == "" {
		return Usage{}, fmt.Errorf("llm/anthropic: empty base URL")
	}
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = 8192
	}

	norm := NormalizeHistory(KindAnthropic, req.Messages)
	apiMsgs := make([]map[string]any, 0, len(norm))
	for i := 0; i < len(norm); {
		m := norm[i]
		if m.Role == "tool" {
			var blocks []map[string]any
			for i < len(norm) && norm[i].Role == "tool" {
				tm := norm[i]
				blk := map[string]any{
					"type":        "tool_result",
					"tool_use_id": tm.ToolCallID,
					"content":     tm.Content,
				}
				if tm.IsError {
					blk["is_error"] = true
				}
				blocks = append(blocks, blk)
				i++
			}
			apiMsgs = append(apiMsgs, map[string]any{
				"role":    "user",
				"content": blocks,
			})
			continue
		}
		if m.Role == "assistant" {
			var blocks []map[string]any
			if m.Content != "" {
				blocks = append(blocks, map[string]any{"type": "text", "text": m.Content})
			}
			for _, tc := range m.ToolCalls {
				var inputObj any = map[string]any{}
				if len(tc.Input) > 0 && json.Valid(tc.Input) {
					_ = json.Unmarshal(tc.Input, &inputObj)
				}
				blocks = append(blocks, map[string]any{
					"type":  "tool_use",
					"id":    tc.ID,
					"name":  tc.Name,
					"input": inputObj,
				})
			}
			if len(blocks) > 0 {
				apiMsgs = append(apiMsgs, map[string]any{
					"role":    "assistant",
					"content": blocks,
				})
			}
			i++
			continue
		}
		// user
		apiMsgs = append(apiMsgs, map[string]any{
			"role":    "user",
			"content": m.Content,
		})
		i++
	}

	payload := map[string]any{
		"model":      req.Model,
		"max_tokens": maxTokens,
		"messages":   apiMsgs,
		"stream":     true,
	}
	if strings.TrimSpace(req.System) != "" {
		payload["system"] = []map[string]any{
			{
				"type":          "text",
				"text":          req.System,
				"cache_control": map[string]string{"type": "ephemeral"},
			},
		}
	}
	if len(req.Tools) > 0 {
		tools := make([]map[string]any, 0, len(req.Tools))
		for idx, t := range req.Tools {
			params := t.Parameters
			if params == nil {
				params = map[string]any{"type": "object", "properties": map[string]any{}}
			}
			entry := map[string]any{
				"name":         t.Name,
				"description":  t.Description,
				"input_schema": params,
			}
			if idx == len(req.Tools)-1 {
				entry["cache_control"] = map[string]string{"type": "ephemeral"}
			}
			tools = append(tools, entry)
		}
		payload["tools"] = tools
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return Usage{}, fmt.Errorf("llm/anthropic: marshal request: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/v1/messages", bytes.NewReader(body))
	if err != nil {
		return Usage{}, fmt.Errorf("llm/anthropic: build request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	httpReq.Header.Set("anthropic-version", "2023-06-01")
	if c.APIKey != "" {
		httpReq.Header.Set("x-api-key", c.APIKey)
	}

	client := c.HTTPClient
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		return Usage{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
		return Usage{}, fmt.Errorf("llm/anthropic: status %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return parseAnthropicSSE(resp.Body, emit)
}

func parseAnthropicSSE(r io.Reader, emit func(StreamEvent)) (Usage, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)

	type activeBlock struct {
		kind string
		id   string
		name string
		args strings.Builder
	}
	blocks := map[int]*activeBlock{}
	var total Usage

	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" {
			continue
		}
		var ev struct {
			Type    string `json:"type"`
			Index   int    `json:"index"`
			Message *struct {
				Usage struct {
					InputTokens              int `json:"input_tokens"`
					CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
					CacheReadInputTokens     int `json:"cache_read_input_tokens"`
					OutputTokens             int `json:"output_tokens"`
				} `json:"usage"`
			} `json:"message"`
			ContentBlock *struct {
				Type string `json:"type"`
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"content_block"`
			Delta *struct {
				Type        string `json:"type"`
				Text        string `json:"text"`
				Thinking    string `json:"thinking"`
				PartialJSON string `json:"partial_json"`
			} `json:"delta"`
			Usage *struct {
				OutputTokens int `json:"output_tokens"`
			} `json:"usage"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			continue
		}
		switch ev.Type {
		case "error":
			msg := "stream error"
			if ev.Error != nil && ev.Error.Message != "" {
				msg = ev.Error.Message
			}
			return total, fmt.Errorf("llm/anthropic: %s", msg)
		case "message_start":
			if ev.Message != nil {
				u := ev.Message.Usage
				total.InputTokens = u.InputTokens + u.CacheCreationInputTokens + u.CacheReadInputTokens
				if u.OutputTokens > total.OutputTokens {
					total.OutputTokens = u.OutputTokens
				}
			}
		case "content_block_start":
			if ev.ContentBlock != nil {
				blocks[ev.Index] = &activeBlock{
					kind: ev.ContentBlock.Type,
					id:   ev.ContentBlock.ID,
					name: ev.ContentBlock.Name,
				}
			}
		case "content_block_delta":
			if ev.Delta == nil {
				continue
			}
			switch ev.Delta.Type {
			case "thinking_delta":
				if ev.Delta.Thinking != "" && emit != nil {
					emit(StreamEvent{Type: "thinking_delta", Delta: ev.Delta.Thinking})
				}
			case "text_delta":
				if ev.Delta.Text != "" && emit != nil {
					emit(StreamEvent{Type: "text_delta", Delta: ev.Delta.Text})
				}
			case "input_json_delta":
				if blk := blocks[ev.Index]; blk != nil {
					blk.args.WriteString(ev.Delta.PartialJSON)
				}
			}
		case "content_block_stop":
			if blk := blocks[ev.Index]; blk != nil && blk.kind == "tool_use" {
				raw := strings.TrimSpace(blk.args.String())
				if raw == "" || !json.Valid([]byte(raw)) {
					raw = "{}"
				}
				if emit != nil {
					emit(StreamEvent{
						Type: "tool_call",
						ToolCall: &ToolCall{
							ID:    blk.id,
							Name:  blk.name,
							Input: json.RawMessage(raw),
						},
					})
				}
			}
			delete(blocks, ev.Index)
		case "message_delta":
			if ev.Usage != nil && ev.Usage.OutputTokens > total.OutputTokens {
				total.OutputTokens = ev.Usage.OutputTokens
			}
		case "message_stop":
			if emit != nil {
				u := total
				emit(StreamEvent{Type: "usage", Usage: &u})
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return total, fmt.Errorf("llm/anthropic: read stream: %w", err)
	}
	if emit != nil {
		emit(StreamEvent{Type: "done"})
	}
	return total, nil
}
