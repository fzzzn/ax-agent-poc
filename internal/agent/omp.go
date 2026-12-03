package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/fzzzn/ax-agent-poc/internal/llm"
)

// OMPEngine delegates a turn to /workspace/.ax/bin/omp inside the persistent sandbox.
type OMPEngine struct{}

func NewOMPEngine() *OMPEngine { return &OMPEngine{} }

func (e *OMPEngine) Name() string { return "omp" }

func (e *OMPEngine) RunTurn(ctx context.Context, sb Sandbox, req TurnRequest, emit func(TurnEvent)) (TurnResult, error) {
	if sb == nil {
		return TurnResult{}, fmt.Errorf("agent/omp: nil sandbox runner")
	}

	var textBuf strings.Builder
	var thinkBuf strings.Builder
	var calls []llm.ToolCall

	_, err := sb.RunOMPTurn(ctx, req.AteSpace, req.TaskName, req.Model, req.Prompt, func(rawLine string) {
		var ev struct {
			Type                  string `json:"type"`
			AssistantMessageEvent *struct {
				Type   string `json:"type"`
				Delta  string `json:"delta"`
				Reason string `json:"reason"`
			} `json:"assistantMessageEvent"`
			ToolCallID string          `json:"toolCallId"`
			ToolName   string          `json:"toolName"`
			Args       json.RawMessage `json:"args"`
			IsError    bool            `json:"isError"`
			Result     *struct {
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		if json.Unmarshal([]byte(rawLine), &ev) != nil || ev.Type == "" {
			return
		}
		switch ev.Type {
		case "message_update":
			if ev.AssistantMessageEvent == nil {
				return
			}
			switch ev.AssistantMessageEvent.Type {
			case "thinking_delta":
				if ev.AssistantMessageEvent.Delta != "" {
					thinkBuf.WriteString(ev.AssistantMessageEvent.Delta)
					if emit != nil {
						emit(TurnEvent{Kind: "thinking_delta", Delta: ev.AssistantMessageEvent.Delta})
					}
				}
			case "text_delta":
				if ev.AssistantMessageEvent.Delta != "" {
					textBuf.WriteString(ev.AssistantMessageEvent.Delta)
					if emit != nil {
						emit(TurnEvent{Kind: "text_delta", Delta: ev.AssistantMessageEvent.Delta})
					}
				}
			}
		case "tool_execution_start":
			calls = append(calls, llm.ToolCall{
				ID:    ev.ToolCallID,
				Name:  ev.ToolName,
				Input: ev.Args,
			})
			if emit != nil {
				emit(TurnEvent{
					Kind:       "tool_call",
					ToolCallID: ev.ToolCallID,
					ToolName:   ev.ToolName,
					Input:      string(ev.Args),
				})
			}
		case "tool_execution_end":
			var out strings.Builder
			if ev.Result != nil {
				for _, blk := range ev.Result.Content {
					if blk.Text != "" {
						if out.Len() > 0 {
							out.WriteByte('\n')
						}
						out.WriteString(blk.Text)
					}
				}
			}
			if emit != nil {
				emit(TurnEvent{
					Kind:       "tool_result",
					ToolCallID: ev.ToolCallID,
					ToolName:   ev.ToolName,
					Output:     truncateForEvent(out.String(), 4096),
					IsError:    ev.IsError,
				})
			}
		}
	})

	finalText := strings.TrimSpace(textBuf.String())
	res := TurnResult{
		FinalText: finalText,
		Thinking:  thinkBuf.String(),
		ToolCalls: calls,
		NewMessages: []llm.Message{
			{Role: "assistant", Content: finalText, Thinking: thinkBuf.String()},
		},
	}
	return res, err
}
