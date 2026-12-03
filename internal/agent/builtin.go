package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/fzzzn/ax-agent-poc/internal/axclient"
	"github.com/fzzzn/ax-agent-poc/internal/llm"
)

const defaultSystemPrompt = `You are AgentForge, an autonomous software engineering assistant operating inside an isolated Linux sandbox whose working directory is /workspace.
Rules:
1. Save all project files inside /workspace using relative paths (e.g. index.html, assets/site.css, src/app.js), never /tmp.
2. When building web pages or apps, ensure all links and asset paths are relative so multi-file previews work cleanly.
3. Inspect existing files with list_files / read_file before editing, and verify changes with bash when appropriate.
4. Keep final responses concise and focused on what was built or changed.`

var builtinTools = []llm.ToolDef{
	{
		Name:        "bash",
		Description: "Run a bash command inside /workspace and return combined stdout/stderr.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"command":     map[string]any{"type": "string", "description": "Shell command to run in /workspace"},
				"timeout_sec": map[string]any{"type": "integer", "description": "Optional timeout in seconds (default 60, max 180)"},
			},
			"required": []string{"command"},
		},
	},
	{
		Name:        "read_file",
		Description: "Read a file inside /workspace, optionally with 0-based line offset and line limit.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":   map[string]any{"type": "string", "description": "Relative path inside /workspace"},
				"offset": map[string]any{"type": "integer", "description": "Optional 0-based start line"},
				"limit":  map[string]any{"type": "integer", "description": "Optional max lines to return"},
			},
			"required": []string{"path"},
		},
	},
	{
		Name:        "write_file",
		Description: "Create or overwrite a file inside /workspace (creates parent directories automatically).",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":    map[string]any{"type": "string", "description": "Relative path inside /workspace"},
				"content": map[string]any{"type": "string", "description": "Full file content"},
			},
			"required": []string{"path", "content"},
		},
	},
	{
		Name:        "edit_file",
		Description: "Replace an exact string in an existing file inside /workspace.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":        map[string]any{"type": "string", "description": "Relative path inside /workspace"},
				"old_string":  map[string]any{"type": "string", "description": "Exact existing text to replace"},
				"new_string":  map[string]any{"type": "string", "description": "Replacement text"},
				"replace_all": map[string]any{"type": "boolean", "description": "Replace all occurrences if true"},
			},
			"required": []string{"path", "old_string", "new_string"},
		},
	},
	{
		Name:        "list_files",
		Description: "List files inside /workspace (or a subdirectory).",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{"type": "string", "description": "Optional relative directory inside /workspace"},
			},
		},
	},
	{
		Name:        "grep",
		Description: "Search for a regular expression across files inside /workspace.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"pattern": map[string]any{"type": "string", "description": "Regular expression pattern"},
				"path":    map[string]any{"type": "string", "description": "Optional relative directory"},
			},
			"required": []string{"pattern"},
		},
	},
}

// BuiltinEngine runs the multi-step streaming tool loop inside AgentForge.
type BuiltinEngine struct{}

func NewBuiltinEngine() *BuiltinEngine { return &BuiltinEngine{} }

func (e *BuiltinEngine) Name() string { return "builtin" }

func (e *BuiltinEngine) RunTurn(ctx context.Context, sb Sandbox, req TurnRequest, emit func(TurnEvent)) (TurnResult, error) {
	if req.LLMClient == nil {
		return TurnResult{}, fmt.Errorf("agent/builtin: nil LLM client")
	}
	maxSteps := req.MaxToolSteps
	if maxSteps <= 0 {
		maxSteps = 30
	}
	sysPrompt := strings.TrimSpace(req.SystemPrompt)
	if sysPrompt == "" {
		sysPrompt = defaultSystemPrompt
	}
	toolsToOffer, allowedSet := filterTools(req.AllowedTools)

	convo := make([]llm.Message, 0, len(req.History)+8)
	convo = append(convo, req.History...)
	convo = append(convo, llm.Message{Role: "user", Content: req.Prompt})

	var res TurnResult
	var newMsgs []llm.Message
	var finalText strings.Builder
	var finalThinking strings.Builder

	for step := 0; step < maxSteps; step++ {
		if ctx.Err() != nil {
			res.NewMessages = newMsgs
			res.FinalText = finalText.String()
			res.Thinking = finalThinking.String()
			return res, ctx.Err()
		}

		compacted := compactHistory(convo, 80000)
		var stepText strings.Builder
		var stepThinking strings.Builder
		var stepCalls []llm.ToolCall

		usage, err := req.LLMClient.Stream(ctx, llm.ChatRequest{
			Model:    req.Model,
			System:   sysPrompt,
			Messages: compacted,
			Tools:    toolsToOffer,
		}, func(ev llm.StreamEvent) {
			switch ev.Type {
			case "thinking_delta":
				stepThinking.WriteString(ev.Delta)
				finalThinking.WriteString(ev.Delta)
				if emit != nil {
					emit(TurnEvent{Kind: "thinking_delta", Delta: ev.Delta})
				}
			case "text_delta":
				stepText.WriteString(ev.Delta)
				finalText.WriteString(ev.Delta)
				if emit != nil {
					emit(TurnEvent{Kind: "text_delta", Delta: ev.Delta})
				}
			case "tool_call":
				if ev.ToolCall != nil {
					stepCalls = append(stepCalls, *ev.ToolCall)
				}
			}
		})
		res.Usage.InputTokens += usage.InputTokens
		res.Usage.OutputTokens += usage.OutputTokens

		if err != nil {
			res.NewMessages = newMsgs
			res.FinalText = finalText.String()
			res.Thinking = finalThinking.String()
			return res, err
		}

		assistantMsg := llm.Message{
			Role:      "assistant",
			Content:   stepText.String(),
			Thinking:  stepThinking.String(),
			ToolCalls: stepCalls,
		}
		convo = append(convo, assistantMsg)
		newMsgs = append(newMsgs, assistantMsg)
		res.ToolCalls = append(res.ToolCalls, stepCalls...)

		if len(stepCalls) == 0 {
			res.FinalText = finalText.String()
			res.Thinking = finalThinking.String()
			res.NewMessages = newMsgs
			return res, nil
		}

		for idx, tc := range stepCalls {
			if emit != nil {
				emit(TurnEvent{
					Kind:       "tool_call",
					ToolCallID: tc.ID,
					ToolName:   tc.Name,
					Input:      string(tc.Input),
				})
			}

			if ctx.Err() != nil {
				for _, rem := range stepCalls[idx:] {
					cMsg := llm.Message{
						Role:       "tool",
						ToolCallID: rem.ID,
						ToolName:   rem.Name,
						Content:    "Tool execution was cancelled.",
						IsError:    true,
					}
					convo = append(convo, cMsg)
					newMsgs = append(newMsgs, cMsg)
					if emit != nil {
						emit(TurnEvent{
							Kind:       "tool_result",
							ToolCallID: rem.ID,
							ToolName:   rem.Name,
							Output:     cMsg.Content,
							IsError:    true,
						})
					}
				}
				res.FinalText = finalText.String()
				res.Thinking = finalThinking.String()
				res.NewMessages = newMsgs
				return res, ctx.Err()
			}

			var out string
			var isErr bool
			if !allowedSet[tc.Name] {
				out = fmt.Sprintf("tool %s is not permitted by this agent's policy", tc.Name)
				isErr = true
			} else {
				out, isErr = executeSandboxTool(ctx, sb, req.AteSpace, req.TaskName, tc)
			}
			toolMsg := llm.Message{
				Role:       "tool",
				ToolCallID: tc.ID,
				ToolName:   tc.Name,
				Content:    out,
				IsError:    isErr,
			}
			convo = append(convo, toolMsg)
			newMsgs = append(newMsgs, toolMsg)
			if emit != nil {
				emit(TurnEvent{
					Kind:       "tool_result",
					ToolCallID: tc.ID,
					ToolName:   tc.Name,
					Output:     truncateForEvent(out, 4096),
					IsError:    isErr,
				})
			}
		}
		if stepText.Len() > 0 && !strings.HasSuffix(finalText.String(), "\n") {
			finalText.WriteByte('\n')
		}
	}

	res.FinalText = finalText.String()
	res.Thinking = finalThinking.String()
	res.NewMessages = newMsgs
	return res, fmt.Errorf("agent/builtin: reached max tool steps (%d)", maxSteps)
}

func executeSandboxTool(ctx context.Context, sb Sandbox, atespace, taskName string, tc llm.ToolCall) (string, bool) {
	if sb == nil {
		return "sandbox runner is not configured", true
	}
	var args map[string]any
	if len(tc.Input) > 0 {
		_ = json.Unmarshal(tc.Input, &args)
	}
	strArg := func(k string) string {
		if v, ok := args[k].(string); ok {
			return v
		}
		return ""
	}
	intArg := func(k string) int {
		if v, ok := args[k].(float64); ok {
			return int(v)
		}
		return 0
	}
	boolArg := func(k string) bool {
		if v, ok := args[k].(bool); ok {
			return v
		}
		return false
	}

	var rpcReq axclient.ToolRPCRequest
	switch tc.Name {
	case "bash":
		rpcReq = axclient.ToolRPCRequest{
			Action:     "bash",
			Command:    strArg("command"),
			TimeoutSec: intArg("timeout_sec"),
		}
	case "read_file":
		rpcReq = axclient.ToolRPCRequest{
			Action: "read_file",
			Path:   strArg("path"),
			Offset: intArg("offset"),
			Limit:  intArg("limit"),
		}
	case "write_file":
		rpcReq = axclient.ToolRPCRequest{
			Action:  "write_file",
			Path:    strArg("path"),
			Content: strArg("content"),
		}
	case "edit_file":
		rpcReq = axclient.ToolRPCRequest{
			Action:     "edit_file",
			Path:       strArg("path"),
			OldString:  strArg("old_string"),
			NewString:  strArg("new_string"),
			ReplaceAll: boolArg("replace_all"),
		}
	case "list_files":
		rpcReq = axclient.ToolRPCRequest{
			Action: "list_files",
			Path:   strArg("path"),
		}
	case "grep":
		rpcReq = axclient.ToolRPCRequest{
			Action:  "grep",
			Pattern: strArg("pattern"),
			Path:    strArg("path"),
		}
	default:
		return fmt.Sprintf("unknown tool: %s", tc.Name), true
	}

	resp, err := sb.ExecTool(ctx, atespace, taskName, rpcReq)
	if err != nil {
		return err.Error(), true
	}
	if tc.Name == "list_files" && resp.OK {
		if len(resp.Files) == 0 {
			return "(empty workspace)", false
		}
		return strings.Join(resp.Files, "\n"), false
	}
	if !resp.OK {
		if resp.Error != "" {
			return resp.Error, true
		}
		if resp.Output != "" {
			return fmt.Sprintf("exit %d:\n%s", resp.ExitCode, resp.Output), true
		}
		return fmt.Sprintf("tool failed with exit code %d", resp.ExitCode), true
	}
	if resp.Output == "" {
		return "ok", false
	}
	return resp.Output, false
}

func compactHistory(msgs []llm.Message, maxChars int) []llm.Message {
	total := 0
	for _, m := range msgs {
		total += len(m.Content)
	}
	if total <= maxChars || len(msgs) <= 6 {
		return msgs
	}
	out := make([]llm.Message, len(msgs))
	copy(out, msgs)
	cutoff := len(out) - 6
	for i := 0; i < cutoff && total > maxChars; i++ {
		if out[i].Role == "tool" && len(out[i].Content) > 256 {
			saved := len(out[i].Content) - 180
			out[i].Content = out[i].Content[:180] + "\n...[compacted earlier tool output]"
			total -= saved
		}
	}
	return out
}

func filterTools(allowed []string) ([]llm.ToolDef, map[string]bool) {
	if len(allowed) == 0 {
		set := make(map[string]bool, len(builtinTools))
		for _, t := range builtinTools {
			set[t.Name] = true
		}
		return builtinTools, set
	}
	set := make(map[string]bool, len(allowed))
	for _, a := range allowed {
		if name := strings.TrimSpace(a); name != "" {
			set[name] = true
		}
	}
	if len(set) == 0 {
		return filterTools(nil)
	}
	out := make([]llm.ToolDef, 0, len(set))
	for _, t := range builtinTools {
		if set[t.Name] {
			out = append(out, t)
		}
	}
	return out, set
}

func truncateForEvent(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "\n...[truncated]"
}
