package axclient

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestPackSeedDir(t *testing.T) {
	emptyDir := t.TempDir()
	got, err := packSeedDir(emptyDir)
	if err != nil {
		t.Fatalf("packSeedDir(empty): %v", err)
	}
	if got != nil {
		t.Fatalf("packSeedDir(empty) = %d bytes, want nil", len(got))
	}

	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, ".ax"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("<h1>v1</h1>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub", "app.js"), []byte("console.log(1)"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".ax", "secret"), []byte("skip"), 0o644); err != nil {
		t.Fatal(err)
	}

	archive, err := packSeedDir(dir)
	if err != nil {
		t.Fatalf("packSeedDir(nested): %v", err)
	}
	if len(archive) == 0 {
		t.Fatal("packSeedDir(nested) returned empty archive")
	}

	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	entries := map[string]string{}
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("tar.Next: %v", err)
		}
		raw, err := io.ReadAll(tr)
		if err != nil {
			t.Fatalf("ReadAll(%s): %v", hdr.Name, err)
		}
		entries[hdr.Name] = string(raw)
	}

	if len(entries) != 2 || entries["index.html"] != "<h1>v1</h1>" || entries["sub/app.js"] != "console.log(1)" {
		t.Fatalf("entries = %#v, want index.html and sub/app.js only", entries)
	}
}

func TestManifestSeedEnv(t *testing.T) {
	spec := TaskSpec{
		Name:      "af-1",
		AteSpace:  "default",
		Workspace: "omp-9router",
		Gateway:   "nine-router",
		Model:     "model",
		Prompt:    "hi",
	}

	hasSeed := func(raw []byte) bool {
		var m taskManifest
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("Unmarshal: %v", err)
		}
		for _, e := range m.Spec.Env {
			if e.Name == "AF_SEED" && e.Value == "1" {
				return true
			}
		}
		return false
	}

	noSeedRaw, err := manifest(spec, "img", false)
	if err != nil {
		t.Fatalf("manifest(false): %v", err)
	}
	if hasSeed(noSeedRaw) {
		t.Fatal("expected AF_SEED=1 to be absent when seed=false")
	}

	seedRaw, err := manifest(spec, "img", true)
	if err != nil {
		t.Fatalf("manifest(true): %v", err)
	}
	if !hasSeed(seedRaw) {
		t.Fatal("expected AF_SEED=1 when seed=true")
	}
}

func TestFormatAgentLog(t *testing.T) {
	largeContent := strings.Repeat("x", 70*1024)
	largeWriteEvent, err := json.Marshal(map[string]any{
		"type":     "tool_execution_start",
		"toolName": "write",
		"args":     map[string]any{"path": "/workspace/index.html", "content": largeContent},
	})
	if err != nil {
		t.Fatal(err)
	}

	raw := strings.Join([]string{
		`Warning: minor stderr notice`,
		`{"type":"session","id":"s1"}`,
		`{"type":"agent_start"}`,
		`{"type":"message_update","assistantMessageEvent":{"type":"thinking_start"}}`,
		`{"type":"message_update","assistantMessageEvent":{"type":"thinking_delta","delta":"secret"}}`,
		string(largeWriteEvent),
		`{"type":"tool_execution_end","toolName":"write","isError":false}`,
		`{"type":"tool_execution_start","toolName":"bash","args":{"command":"ls -la\n  /workspace"}}`,
		`{"type":"tool_execution_end","toolName":"bash","isError":true,"result":{"content":[{"type":"text","text":"exit 1: permission denied\nmore"}]}}`,
		`{"type":"auto_retry_start","attempt":1,"maxAttempts":3,"errorMessage":"rate limited"}`,
		`{"type":"notice","message":"using fallback"}`,
		`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"Created "}}`,
		`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"/workspace/index.html.\nAll done!"}}`,
		`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"Created /workspace/index.html.\nAll done!"}]}}`,
		`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"Fallback summary line"}]}}`,
		`{"type":"agent_end","messages":[]}`,
	}, "\n")

	got := formatAgentLog(raw)
	want := []string{
		"Warning: minor stderr notice",
		"[agent] started",
		"[thinking] ...",
		"[tool] write /workspace/index.html",
		"[tool] write ok",
		"[tool] bash: ls -la /workspace",
		"[tool] bash failed: exit 1: permission denied",
		"[retry 1/3] rate limited",
		"[notice] using fallback",
		"Created /workspace/index.html.",
		"All done!",
		"Fallback summary line",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("formatAgentLog() mismatch:\n got: %#v\nwant: %#v", got, want)
	}
	if got[len(got)-1] != "Fallback summary line" {
		t.Fatalf("last line = %q, want assistant summary line", got[len(got)-1])
	}

	// Partial text_delta without newline yet should still flush immediately mid-stream.
	midStream := formatAgentLog(`{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"Writing file"}}`)
	if !slices.Equal(midStream, []string{"Writing file"}) {
		t.Fatalf("midStream = %#v, want [Writing file]", midStream)
	}
}

func TestIdleTaskManifestAndPythonRPC(t *testing.T) {
	raw, err := idleTaskManifest(IdleTaskSpec{
		Name:      "th-1",
		AteSpace:  "default",
		Workspace: "omp-9router",
		Gateway:   "nine-router",
	}, "runner:v1")
	if err != nil {
		t.Fatalf("idleTaskManifest: %v", err)
	}
	if !strings.Contains(string(raw), `"name":"th-1"`) || !strings.Contains(string(raw), `"debug":true`) {
		t.Fatalf("unexpected manifest: %s", string(raw))
	}

	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not found")
	}

	ws := t.TempDir()
	sockDir := t.TempDir()
	sockPath := filepath.Join(sockDir, "rpc.sock")

	cmd := exec.Command(py, "-c", idleRunnerPy)
	cmd.Env = append(os.Environ(), "AF_WORKSPACE_DIR="+ws, "AF_RPC_SOCK="+sockPath)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start idleRunnerPy: %v", err)
	}
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})

	callRPC := func(req ToolRPCRequest) ToolRPCResponse {
		b, _ := json.Marshal(req)
		c := exec.Command(py, "-c", rpcCallPy)
		c.Env = append(os.Environ(), "AF_RPC_SOCK="+sockPath)
		c.Stdin = bytes.NewReader(b)
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("rpc %s failed: %v (%s)", req.Action, err, string(out))
		}
		var resp ToolRPCResponse
		if err := json.Unmarshal(bytes.TrimSpace(out), &resp); err != nil {
			t.Fatalf("decode %s: %v (%s)", req.Action, err, string(out))
		}
		return resp
	}

	// Wait for socket readiness.
	ready := false
	for i := 0; i < 40; i++ {
		if _, err := os.Stat(sockPath); err == nil {
			if r := callRPC(ToolRPCRequest{Action: "ping"}); r.OK && r.Output == "pong" {
				ready = true
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !ready {
		t.Fatal("python RPC socket did not become ready")
	}

	if r := callRPC(ToolRPCRequest{Action: "write_file", Path: "sub/app.txt", Content: "hello\nhello\nworld\n"}); !r.OK {
		t.Fatalf("write_file: %+v", r)
	}
	if r := callRPC(ToolRPCRequest{Action: "read_file", Path: "sub/app.txt"}); !r.OK || !strings.Contains(r.Output, "world") {
		t.Fatalf("read_file: %+v", r)
	}
	// Ambiguous edit without replace_all must fail.
	if r := callRPC(ToolRPCRequest{Action: "edit_file", Path: "sub/app.txt", OldString: "hello", NewString: "hi"}); r.OK {
		t.Fatalf("expected ambiguous edit_file to fail: %+v", r)
	}
	if r := callRPC(ToolRPCRequest{Action: "edit_file", Path: "sub/app.txt", OldString: "world", NewString: "planet"}); !r.OK {
		t.Fatalf("edit_file: %+v", r)
	}
	if r := callRPC(ToolRPCRequest{Action: "grep", Pattern: "planet"}); !r.OK || !strings.Contains(r.Output, "sub/app.txt:3: planet") {
		t.Fatalf("grep: %+v", r)
	}
	if r := callRPC(ToolRPCRequest{Action: "list_files"}); !r.OK || !slices.Equal(r.Files, []string{"sub/app.txt"}) {
		t.Fatalf("list_files: %+v", r)
	}
	if r := callRPC(ToolRPCRequest{Action: "bash", Command: "wc -l < sub/app.txt"}); !r.OK || strings.TrimSpace(r.Output) != "3" {
		t.Fatalf("bash: %+v", r)
	}
	// Path traversal must fail.
	if r := callRPC(ToolRPCRequest{Action: "read_file", Path: "../../etc/passwd"}); r.OK {
		t.Fatalf("expected path traversal to fail: %+v", r)
	}
	if r := callRPC(ToolRPCRequest{Action: "delete_file", Path: "sub/app.txt"}); !r.OK {
		t.Fatalf("delete_file: %+v", r)
	}
}
