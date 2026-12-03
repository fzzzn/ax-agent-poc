package llm

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/fzzzn/ax-agent-poc/internal/crypto"
	"github.com/fzzzn/ax-agent-poc/internal/db"
)

func TestNormalizeHistory(t *testing.T) {
	raw := []Message{
		{Role: "system", Content: "ignored"},
		{Role: "tool", ToolCallID: "orphan", Content: "drop"},
		{Role: "user", Content: "first"},
		{Role: "user", Content: "second"},
		{
			Role:     "assistant",
			Thinking: "secret chain",
			ToolCalls: []ToolCall{
				{ID: "tc1", Name: "read_file", Input: json.RawMessage(`{"path":"a"}`)},
				{ID: "tc2", Name: "bash", Input: json.RawMessage(`{"command":"ls"}`)},
			},
		},
		{Role: "tool", ToolCallID: "tc1", ToolName: "read_file", Content: "ok"},
		// tc2 intentionally missing (cancelled mid-turn)
		{Role: "user", Content: "continue"},
	}

	gotOpenAI := NormalizeHistory(KindOpenAI, raw)
	if len(gotOpenAI) != 5 {
		t.Fatalf("len(gotOpenAI) = %d, want 5: %#v", len(gotOpenAI), gotOpenAI)
	}
	if gotOpenAI[0].Role != "user" || gotOpenAI[0].Content != "first\n\nsecond" {
		t.Fatalf("merged user = %#v", gotOpenAI[0])
	}
	if gotOpenAI[1].Thinking != "" {
		t.Fatalf("expected thinking stripped for openai, got %q", gotOpenAI[1].Thinking)
	}
	if gotOpenAI[3].Role != "tool" || gotOpenAI[3].ToolCallID != "tc2" || !gotOpenAI[3].IsError {
		t.Fatalf("expected synthesized cancelled tool_result for tc2, got %#v", gotOpenAI[3])
	}

	gotAnth := NormalizeHistory(KindAnthropic, raw)
	if gotAnth[1].Thinking != "secret chain" {
		t.Fatalf("expected thinking preserved for anthropic")
	}

	// In-turn assistant tool call after the latest user message preserves Thinking for OpenAI.
	inTurn := []Message{
		{Role: "user", Content: "build it"},
		{
			Role:      "assistant",
			Thinking:  "plan step",
			ToolCalls: []ToolCall{{ID: "tc3", Name: "list_files", Input: json.RawMessage(`{}`)}},
		},
		{Role: "tool", ToolCallID: "tc3", ToolName: "list_files", Content: "index.html"},
	}
	gotInTurn := NormalizeHistory(KindOpenAI, inTurn)
	if len(gotInTurn) != 3 || gotInTurn[1].Thinking != "plan step" {
		t.Fatalf("expected in-turn thinking preserved for openai, got %#v", gotInTurn)
	}
}

func TestOpenAIClientStreamAndFallback(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if r.URL.Path != "/chat/completions" {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if n == 1 {
			if _, ok := body["stream_options"]; !ok {
				t.Fatal("expected stream_options on first attempt")
			}
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"unknown field stream_options"}`))
			return
		}
		if _, ok := body["stream_options"]; ok {
			t.Fatal("expected stream_options omitted on fallback")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		chunks := []string{
			`data: {"choices":[{"delta":{"reasoning_content":"hmm "}}]}`,
			`data: {"choices":[{"delta":{"content":"Hello "}}]}`,
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"read_","arguments":"{\"path\":"}}]}}]}`,
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"file","arguments":"\"index.html\"}"}}]},"finish_reason":"tool_calls"}]}`,
			`data: {"choices":[],"usage":{"prompt_tokens":12,"completion_tokens":7}}`,
			`data: [DONE]`,
		}
		for _, c := range chunks {
			fmt.Fprintf(w, "%s\n\n", c)
			flusher.Flush()
		}
	}))
	defer srv.Close()

	client := NewOpenAIClient(srv.URL, "sk-test")
	var thinking, text strings.Builder
	var toolCalls []ToolCall
	usage, err := client.Stream(context.Background(), ChatRequest{
		Model:    "gpt-test",
		System:   "be concise",
		Messages: []Message{{Role: "user", Content: "hi"}},
		Tools:    []ToolDef{{Name: "read_file", Parameters: map[string]any{"type": "object"}}},
	}, func(ev StreamEvent) {
		switch ev.Type {
		case "thinking_delta":
			thinking.WriteString(ev.Delta)
		case "text_delta":
			text.WriteString(ev.Delta)
		case "tool_call":
			if ev.ToolCall != nil {
				toolCalls = append(toolCalls, *ev.ToolCall)
			}
		}
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	if thinking.String() != "hmm " || text.String() != "Hello " {
		t.Fatalf("thinking=%q text=%q", thinking.String(), text.String())
	}
	if len(toolCalls) != 1 || toolCalls[0].Name != "read_file" || string(toolCalls[0].Input) != `{"path":"index.html"}` {
		t.Fatalf("toolCalls = %#v", toolCalls)
	}
	if usage.InputTokens != 12 || usage.OutputTokens != 7 {
		t.Fatalf("usage = %+v", usage)
	}
}

func TestOpenAIClientReasoningAndSSEErrorRetry(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		msgs, _ := body["messages"].([]any)
		if len(msgs) != 3 {
			t.Fatalf("len(messages) = %d, want 3", len(msgs))
		}
		asst := msgs[1].(map[string]any)
		if _, hasContent := asst["content"]; !hasContent {
			t.Fatalf("expected assistant content key even when empty: %#v", asst)
		}
		if asst["reasoning_content"] != "plan step" {
			t.Fatalf("expected reasoning_content=plan step, got %#v", asst["reasoning_content"])
		}
		toolMsg := msgs[2].(map[string]any)
		if _, hasContent := toolMsg["content"]; !hasContent {
			t.Fatalf("expected tool content key even when empty: %#v", toolMsg)
		}
		if toolMsg["name"] != "list_files" {
			t.Fatalf("expected tool name=list_files, got %#v", toolMsg["name"])
		}

		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			fmt.Fprint(w, "data: {\"error\":{\"message\":\"litellm.APIConnectionError: OpenAIException - The request is invalid\"}}\n\n")
			return
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"All good.\"}}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	client := NewOpenAIClient(srv.URL, "sk-test")
	var out strings.Builder
	_, err := client.Stream(context.Background(), ChatRequest{
		Model: "deepseek-v4.1-flash-1017",
		Messages: []Message{
			{Role: "user", Content: "check"},
			{
				Role:      "assistant",
				Thinking:  "plan step",
				ToolCalls: []ToolCall{{ID: "call_1", Name: "list_files", Input: json.RawMessage(`{}`)}},
			},
			{Role: "tool", ToolCallID: "call_1", ToolName: "list_files", Content: ""},
		},
	}, func(ev StreamEvent) {
		if ev.Type == "text_delta" {
			out.WriteString(ev.Delta)
		}
	})
	if err != nil {
		t.Fatalf("Stream failed: %v", err)
	}
	if calls.Load() != 2 || out.String() != "All good." {
		t.Fatalf("calls=%d out=%q", calls.Load(), out.String())
	}
}

func TestAnthropicClientStream(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		if r.Header.Get("x-api-key") != "anth-key" || r.Header.Get("anthropic-version") != "2023-06-01" {
			t.Fatalf("missing anthropic headers: %+v", r.Header)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		lines := []string{
			`event: message_start`,
			`data: {"type":"message_start","message":{"usage":{"input_tokens":10,"cache_read_input_tokens":5,"output_tokens":0}}}`,
			``,
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking"}}`,
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"step1"}}`,
			`data: {"type":"content_block_stop","index":0}`,
			`data: {"type":"content_block_start","index":1,"content_block":{"type":"text"}}`,
			`data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"Done."}}`,
			`data: {"type":"content_block_stop","index":1}`,
			`data: {"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_1","name":"bash"}}`,
			`data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"command\":\"ls\"}"}}`,
			`data: {"type":"content_block_stop","index":2}`,
			`data: {"type":"message_delta","usage":{"output_tokens":21}}`,
			`data: {"type":"message_stop"}`,
		}
		_, _ = w.Write([]byte(strings.Join(lines, "\n") + "\n"))
	}))
	defer srv.Close()

	client := NewAnthropicClient(srv.URL, "anth-key")
	var thinking, text strings.Builder
	var toolCalls []ToolCall
	usage, err := client.Stream(context.Background(), ChatRequest{
		Model:    "claude-test",
		System:   "sys",
		Messages: []Message{{Role: "user", Content: "go"}},
	}, func(ev StreamEvent) {
		switch ev.Type {
		case "thinking_delta":
			thinking.WriteString(ev.Delta)
		case "text_delta":
			text.WriteString(ev.Delta)
		case "tool_call":
			if ev.ToolCall != nil {
				toolCalls = append(toolCalls, *ev.ToolCall)
			}
		}
	})
	if err != nil {
		t.Fatalf("Anthropic Stream: %v", err)
	}
	if thinking.String() != "step1" || text.String() != "Done." {
		t.Fatalf("thinking=%q text=%q", thinking.String(), text.String())
	}
	if len(toolCalls) != 1 || toolCalls[0].ID != "toolu_1" || toolCalls[0].Name != "bash" {
		t.Fatalf("toolCalls = %#v", toolCalls)
	}
	if usage.InputTokens != 15 || usage.OutputTokens != 21 {
		t.Fatalf("usage = %+v", usage)
	}
}

func TestRegistryCRUDAndResolve(t *testing.T) {
	ctx := context.Background()
	d, err := db.Open("", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	box, err := crypto.New(key)
	if err != nil {
		t.Fatal(err)
	}

	reg := NewRegistry(RegistryConfig{
		DB:  d,
		Box: box,
		EnvProviders: []ProviderConfig{
			{ID: "openai", Name: "OpenAI", Kind: KindOpenAI, BaseURL: "https://api.openai.com/v1", APIKey: "env-k", Models: []string{"gpt-4.1"}, Enabled: true},
		},
		DefaultModel: "openai/gpt-4.1",
	})

	created, err := reg.CreateProvider(ctx, ProviderConfig{
		ID:      "custom-anth",
		Name:    "Custom Anth",
		Kind:    KindAnthropic,
		BaseURL: "https://anth.example/v1",
		APIKey:  "secret-anth",
		Models:  []string{"claude-sonnet-4"},
		Enabled: true,
	})
	if err != nil || !created.HasAPIKey || created.Source != "db" {
		t.Fatalf("CreateProvider = %+v, %v", created, err)
	}

	models, err := reg.ListModels(ctx)
	if err != nil || len(models) != 2 {
		t.Fatalf("ListModels = %+v, %v", models, err)
	}

	cl, modelName, cfg, err := reg.Resolve(ctx, "custom-anth/claude-sonnet-4")
	if err != nil || cl.Kind() != KindAnthropic || modelName != "claude-sonnet-4" || cfg.APIKey != "secret-anth" {
		t.Fatalf("Resolve = %v, %q, %+v, %v", cl, modelName, cfg, err)
	}

	disabled := false
	if _, err := reg.UpdateProvider(ctx, "custom-anth", ProviderPatch{Enabled: &disabled}); err != nil {
		t.Fatalf("UpdateProvider: %v", err)
	}
	if _, _, _, err := reg.Resolve(ctx, "custom-anth/claude-sonnet-4"); err == nil {
		t.Fatal("expected disabled provider model to fail resolve")
	}
	if err := reg.DeleteProvider(ctx, "custom-anth"); err != nil {
		t.Fatalf("DeleteProvider: %v", err)
	}
}
