package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/fzzzn/ax-agent-poc/internal/axclient"
	"github.com/fzzzn/ax-agent-poc/internal/llm"
)

type fakeLLM struct {
	mu    sync.Mutex
	steps []func(ctx context.Context, req llm.ChatRequest, emit func(llm.StreamEvent)) (llm.Usage, error)
	calls int
}

func (f *fakeLLM) Kind() llm.ProviderKind { return llm.KindOpenAI }
func (f *fakeLLM) Stream(ctx context.Context, req llm.ChatRequest, emit func(llm.StreamEvent)) (llm.Usage, error) {
	f.mu.Lock()
	idx := f.calls
	f.calls++
	f.mu.Unlock()
	if idx >= len(f.steps) {
		return llm.Usage{}, errors.New("unexpected extra LLM call")
	}
	return f.steps[idx](ctx, req, emit)
}

type fakeSandbox struct {
	execFn func(ctx context.Context, req axclient.ToolRPCRequest) (axclient.ToolRPCResponse, error)
	ompFn  func(onLine func(string)) (string, error)
}

func (s *fakeSandbox) ExecTool(ctx context.Context, _, _ string, req axclient.ToolRPCRequest) (axclient.ToolRPCResponse, error) {
	return s.execFn(ctx, req)
}
func (s *fakeSandbox) RunOMPTurn(_ context.Context, _, _, _, _ string, onLine func(string)) (string, error) {
	return s.ompFn(onLine)
}

func TestBuiltinEngineToolLoopAndCancel(t *testing.T) {
	eng := NewBuiltinEngine()
	sb := &fakeSandbox{
		execFn: func(_ context.Context, req axclient.ToolRPCRequest) (axclient.ToolRPCResponse, error) {
			if req.Action == "write_file" {
				return axclient.ToolRPCResponse{OK: true, Output: req.Path}, nil
			}
			return axclient.ToolRPCResponse{OK: false, Error: "unsupported"}, nil
		},
	}

	model := &fakeLLM{
		steps: []func(context.Context, llm.ChatRequest, func(llm.StreamEvent)) (llm.Usage, error){
			func(_ context.Context, _ llm.ChatRequest, emit func(llm.StreamEvent)) (llm.Usage, error) {
				emit(llm.StreamEvent{Type: "thinking_delta", Delta: "plan"})
				emit(llm.StreamEvent{
					Type: "tool_call",
					ToolCall: &llm.ToolCall{
						ID:    "tc1",
						Name:  "write_file",
						Input: json.RawMessage(`{"path":"index.html","content":"<h1>ok</h1>"}`),
					},
				})
				return llm.Usage{InputTokens: 10, OutputTokens: 5}, nil
			},
			func(_ context.Context, req llm.ChatRequest, emit func(llm.StreamEvent)) (llm.Usage, error) {
				// Confirm tool result was fed back into step 2.
				foundTool := false
				for _, m := range req.Messages {
					if m.Role == "tool" && m.ToolCallID == "tc1" && m.Content == "index.html" {
						foundTool = true
					}
				}
				if !foundTool {
					t.Fatalf("expected tool result in step 2 messages: %#v", req.Messages)
				}
				emit(llm.StreamEvent{Type: "text_delta", Delta: "Created index.html."})
				return llm.Usage{InputTokens: 20, OutputTokens: 6}, nil
			},
		},
	}

	var events []TurnEvent
	res, err := eng.RunTurn(context.Background(), sb, TurnRequest{
		ThreadID:  "th-1",
		AteSpace:  "default",
		TaskName:  "th-1",
		Prompt:    "build page",
		LLMClient: model,
		Model:     "gpt-test",
	}, func(ev TurnEvent) {
		events = append(events, ev)
	})
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.FinalText != "Created index.html." || res.Thinking != "plan" {
		t.Fatalf("res = %+v", res)
	}
	if res.Usage.InputTokens != 30 || res.Usage.OutputTokens != 11 {
		t.Fatalf("usage = %+v", res.Usage)
	}
	if len(res.ToolCalls) != 1 || len(events) < 4 {
		t.Fatalf("events = %+v", events)
	}

	// Cancellation mid-tool-loop synthesizes a cancelled tool_result.
	ctx, cancel := context.WithCancel(context.Background())
	cancelModel := &fakeLLM{
		steps: []func(context.Context, llm.ChatRequest, func(llm.StreamEvent)) (llm.Usage, error){
			func(_ context.Context, _ llm.ChatRequest, emit func(llm.StreamEvent)) (llm.Usage, error) {
				cancel()
				emit(llm.StreamEvent{
					Type: "tool_call",
					ToolCall: &llm.ToolCall{
						ID:    "tc-cancel",
						Name:  "bash",
						Input: json.RawMessage(`{"command":"sleep 10"}`),
					},
				})
				return llm.Usage{}, nil
			},
		},
	}
	cancelRes, cancelErr := eng.RunTurn(ctx, sb, TurnRequest{
		Prompt:    "run",
		LLMClient: cancelModel,
		Model:     "gpt-test",
	}, nil)
	if !errors.Is(cancelErr, context.Canceled) {
		t.Fatalf("cancelErr = %v, want context.Canceled", cancelErr)
	}
	if len(cancelRes.NewMessages) != 2 || cancelRes.NewMessages[1].Role != "tool" || !cancelRes.NewMessages[1].IsError {
		t.Fatalf("expected synthetic cancelled tool_result, got %#v", cancelRes.NewMessages)
	}
}

func TestOMPEngineStreamTranslation(t *testing.T) {
	eng := NewOMPEngine()
	sb := &fakeSandbox{
		ompFn: func(onLine func(string)) (string, error) {
			lines := []string{
				`{"type":"message_update","assistantMessageEvent":{"type":"thinking_delta","delta":"hmm"}}`,
				`{"type":"tool_execution_start","toolCallId":"t1","toolName":"write","args":{"path":"a.txt"}}`,
				`{"type":"tool_execution_end","toolCallId":"t1","toolName":"write","isError":false,"result":{"content":[{"type":"text","text":"wrote"}]}}`,
				`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"All done"}}`,
			}
			for _, l := range lines {
				onLine(l)
			}
			return strings.Join(lines, "\n"), nil
		},
	}
	var kinds []string
	res, err := eng.RunTurn(context.Background(), sb, TurnRequest{Prompt: "hi", Model: "m"}, func(ev TurnEvent) {
		kinds = append(kinds, ev.Kind)
	})
	if err != nil {
		t.Fatalf("OMPEngine.RunTurn: %v", err)
	}
	if res.FinalText != "All done" || res.Thinking != "hmm" || len(res.ToolCalls) != 1 {
		t.Fatalf("res = %+v", res)
	}
	if len(kinds) != 4 {
		t.Fatalf("kinds = %v", kinds)
	}
}
