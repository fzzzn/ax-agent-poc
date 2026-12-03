package axclient

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"time"
)

// IdleTaskSpec describes a persistent checkpointable AX sandbox task.
type IdleTaskSpec struct {
	Name        string
	AteSpace    string
	Workspace   string
	Gateway     string
	CPULimit    string
	MemoryLimit string
}

// ToolRPCRequest is sent to the in-sandbox Unix-socket runner.
type ToolRPCRequest struct {
	Action     string `json:"action"` // ping, bash, read_file, write_file, edit_file, delete_file, list_files, grep, extract_tar_b64, omp
	Path       string `json:"path,omitempty"`
	Content    string `json:"content,omitempty"`
	OldString  string `json:"old_string,omitempty"`
	NewString  string `json:"new_string,omitempty"`
	ReplaceAll bool   `json:"replace_all,omitempty"`
	Command    string `json:"command,omitempty"`
	Pattern    string `json:"pattern,omitempty"`
	Offset     int    `json:"offset,omitempty"`
	Limit      int    `json:"limit,omitempty"`
	TimeoutSec int    `json:"timeout_sec,omitempty"`
	TarB64     string `json:"tar_b64,omitempty"`
	Model      string `json:"model,omitempty"`
	Prompt     string `json:"prompt,omitempty"`
}

// ToolRPCResponse is returned by the in-sandbox Unix-socket runner.
type ToolRPCResponse struct {
	OK       bool     `json:"ok"`
	Output   string   `json:"output,omitempty"`
	Error    string   `json:"error,omitempty"`
	ExitCode int      `json:"exit_code,omitempty"`
	Files    []string `json:"files,omitempty"`
}

// SandboxRunner manages persistent checkpointed AX sandboxes and executes tools inside them.
type SandboxRunner interface {
	EnsureIdleTask(ctx context.Context, spec IdleTaskSpec) error
	SuspendTask(ctx context.Context, atespace, name string) error
	ResumeTask(ctx context.Context, atespace, name string) error
	GetTaskState(ctx context.Context, atespace, name string) (string, error)
	ExecTool(ctx context.Context, atespace, name string, req ToolRPCRequest) (ToolRPCResponse, error)
	RunOMPTurn(ctx context.Context, atespace, name, model, prompt string, onLine func(string)) (string, error)
	SyncFilesToWorkspace(ctx context.Context, atespace, name, srcDir string) error
	ExportArtifacts(ctx context.Context, atespace, name, destDir string) ([]string, error)
	DeleteTask(ctx context.Context, atespace, name string) error
}

var _ SandboxRunner = (*CLIRunner)(nil)

// idleRunnerPy runs inside spec.commands as the /workspace owner UID and exposes
// a Unix-domain socket at /tmp/af-sock/rpc.sock (0666) so ax ssh calls can execute
// workspace file/bash/omp operations without UID permission mismatches.
const idleRunnerPy = `import base64, io, json, os, re, signal, socket, socketserver, subprocess, tarfile
ROOT = os.path.realpath(os.environ.get("AF_WORKSPACE_DIR", "/workspace"))
SOCK = os.environ.get("AF_RPC_SOCK", "/tmp/af-sock/rpc.sock")
SKIP = {".ax", ".git", "node_modules", ".omp", ".cache", ".npm", ".local", ".o2"}
os.makedirs(ROOT, exist_ok=True)
os.makedirs(os.path.dirname(SOCK), exist_ok=True)
try: os.chmod(os.path.dirname(SOCK), 0o777)
except OSError: pass
if os.path.exists(SOCK):
    try: os.unlink(SOCK)
    except OSError: pass

def safe_path(p):
    p = (p or "").strip().replace("\\", "/")
    if p.startswith("/workspace/"): p = p[len("/workspace/"):]
    elif p == "/workspace": p = "."
    p = p.lstrip("/")
    cand = os.path.realpath(os.path.join(ROOT, p))
    if cand != ROOT and not cand.startswith(ROOT + os.sep):
        raise ValueError("path escapes workspace")
    return cand

def rel_path(p):
    return os.path.relpath(p, ROOT).replace(os.sep, "/")

def handle(req):
    act = req.get("action", "")
    if act == "ping":
        return {"ok": True, "output": "pong"}
    if act == "bash":
        cmd = req.get("command", "")
        to = int(req.get("timeout_sec") or 60)
        to = max(1, min(to, 180))
        try:
            res = subprocess.run(["bash", "-lc", cmd], cwd=ROOT, capture_output=True, text=True, timeout=to)
            out = (res.stdout or "") + (res.stderr or "")
            if len(out) > 65536: out = out[:65536] + "\n...[truncated]"
            return {"ok": res.returncode == 0, "output": out, "exit_code": res.returncode}
        except subprocess.TimeoutExpired:
            return {"ok": False, "error": f"command timed out after {to}s", "exit_code": 124}
    if act == "read_file":
        p = safe_path(req.get("path"))
        if not os.path.isfile(p): return {"ok": False, "error": "file not found"}
        with open(p, "r", encoding="utf-8", errors="replace") as f:
            lines = f.read().splitlines()
        off = max(0, int(req.get("offset") or 0))
        lim = int(req.get("limit") or 0)
        if off > 0: lines = lines[off:]
        if lim > 0: lines = lines[:lim]
        out = "\n".join(lines)
        if len(out) > 262144: out = out[:262144] + "\n...[truncated]"
        return {"ok": True, "output": out}
    if act == "write_file":
        p = safe_path(req.get("path"))
        os.makedirs(os.path.dirname(p), exist_ok=True)
        tmp = p + ".af_tmp"
        with open(tmp, "w", encoding="utf-8") as f:
            f.write(req.get("content", ""))
        os.replace(tmp, p)
        return {"ok": True, "output": rel_path(p)}
    if act == "edit_file":
        p = safe_path(req.get("path"))
        if not os.path.isfile(p): return {"ok": False, "error": "file not found"}
        old = req.get("old_string", "")
        new = req.get("new_string", "")
        if old == "": return {"ok": False, "error": "old_string is required"}
        with open(p, "r", encoding="utf-8", errors="replace") as f:
            raw = f.read()
        cnt = raw.count(old)
        if cnt == 0: return {"ok": False, "error": "old_string not found"}
        if cnt > 1 and not req.get("replace_all"):
            return {"ok": False, "error": f"old_string matched {cnt} times; provide more context or set replace_all"}
        updated = raw.replace(old, new) if req.get("replace_all") else raw.replace(old, new, 1)
        tmp = p + ".af_tmp"
        with open(tmp, "w", encoding="utf-8") as f:
            f.write(updated)
        os.replace(tmp, p)
        return {"ok": True, "output": rel_path(p)}
    if act == "delete_file":
        p = safe_path(req.get("path"))
        if not os.path.exists(p): return {"ok": False, "error": "file not found"}
        if os.path.isdir(p): return {"ok": False, "error": "cannot delete directory"}
        os.unlink(p)
        return {"ok": True, "output": rel_path(p)}
    if act == "list_files":
        base = safe_path(req.get("path") or ".")
        if not os.path.isdir(base): return {"ok": True, "files": []}
        files = []
        for cur, dirs, names in os.walk(base):
            dirs[:] = sorted([d for d in dirs if d not in SKIP])
            for n in sorted(names):
                fp = os.path.join(cur, n)
                if os.path.isfile(fp) and not os.path.islink(fp):
                    files.append(rel_path(fp))
        return {"ok": True, "files": files}
    if act == "grep":
        pat = req.get("pattern", "")
        if not pat: return {"ok": False, "error": "pattern is required"}
        try: rx = re.compile(pat)
        except re.error as e: return {"ok": False, "error": f"invalid regex: {e}"}
        base = safe_path(req.get("path") or ".")
        hits = []
        for cur, dirs, names in os.walk(base):
            dirs[:] = sorted([d for d in dirs if d not in SKIP])
            for n in sorted(names):
                fp = os.path.join(cur, n)
                if not os.path.isfile(fp) or os.path.islink(fp): continue
                try:
                    with open(fp, "r", encoding="utf-8", errors="ignore") as f:
                        for idx, line in enumerate(f, 1):
                            if rx.search(line):
                                hits.append(f"{rel_path(fp)}:{idx}: {line.rstrip()[:200]}")
                                if len(hits) >= 200:
                                    return {"ok": True, "output": "\n".join(hits)}
                except OSError:
                    continue
        return {"ok": True, "output": "\n".join(hits)}
    if act == "extract_tar_b64":
        raw = base64.b64decode(req.get("tar_b64", ""))
        with tarfile.open(fileobj=io.BytesIO(raw), mode="r:gz") as tf:
            for m in tf.getmembers():
                if m.issym() or m.islnk() or m.name.startswith("/") or ".." in m.name.split("/"):
                    continue
                dst = safe_path(m.name)
                if m.isdir():
                    os.makedirs(dst, exist_ok=True)
                elif m.isfile():
                    os.makedirs(os.path.dirname(dst), exist_ok=True)
                    src = tf.extractfile(m)
                    if src is not None:
                        with open(dst, "wb") as out: out.write(src.read())
        return {"ok": True, "output": "synced"}
    return {"ok": False, "error": f"unknown action: {act}"}

class Handler(socketserver.StreamRequestHandler):
    def handle(self):
        line = self.rfile.readline(16 * 1024 * 1024)
        if not line: return
        try:
            req = json.loads(line.decode("utf-8"))
            if req.get("action") == "omp":
                model = req.get("model", "")
                prompt = req.get("prompt", "")
                cmd = ["/workspace/.ax/bin/omp", "--mode", "json", "-p", "--no-session"]
                if model: cmd += ["--model", model]
                cmd += ["--", prompt]
                proc = subprocess.Popen(cmd, cwd=ROOT, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
                for out_line in proc.stdout:
                    self.wfile.write((json.dumps({"event": out_line.rstrip("\r\n")}) + "\n").encode("utf-8"))
                    self.wfile.flush()
                rc = proc.wait()
                self.wfile.write((json.dumps({"ok": rc == 0, "exit_code": rc}) + "\n").encode("utf-8"))
                self.wfile.flush()
                return
            resp = handle(req)
        except Exception as e:
            resp = {"ok": False, "error": str(e)}
        self.wfile.write((json.dumps(resp) + "\n").encode("utf-8"))
        self.wfile.flush()

class Server(socketserver.ThreadingUnixStreamServer):
    allow_reuse_address = True

srv = Server(SOCK, Handler)
os.chmod(SOCK, 0o666)
signal.signal(signal.SIGTERM, lambda *_: os._exit(0))
srv.serve_forever()
`

const rpcCallPy = `import os, socket, sys
s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
s.connect(os.environ.get("AF_RPC_SOCK", "/tmp/af-sock/rpc.sock"))
s.sendall(sys.stdin.buffer.read() + b"\n")
while True:
    chunk = s.recv(65536)
    if not chunk: break
    sys.stdout.buffer.write(chunk)
    sys.stdout.buffer.flush()
`

func idleTaskManifest(spec IdleTaskSpec, image string) ([]byte, error) {
	b64 := base64.StdEncoding.EncodeToString([]byte(idleRunnerPy))
	cmdScript := fmt.Sprintf("mkdir -p /workspace /tmp/af-sock && printf '%%s' '%s' | base64 -d > /tmp/af-sock/runner.py && exec python3 /tmp/af-sock/runner.py", b64)
	cpuLim := strings.TrimSpace(spec.CPULimit)
	if cpuLim == "" {
		cpuLim = "1"
	}
	memLim := strings.TrimSpace(spec.MemoryLimit)
	if memLim == "" {
		memLim = "2Gi"
	}
	m := map[string]any{
		"apiVersion": "ax.io/v1alpha1",
		"kind":       "Task",
		"metadata": map[string]any{
			"name":     spec.Name,
			"atespace": spec.AteSpace,
		},
		"spec": map[string]any{
			"profile": map[string]any{
				"image": image,
				"resources": map[string]any{
					"limits": map[string]string{
						"cpu":    cpuLim,
						"memory": memLim,
					},
				},
			},
			"commands": []string{"bash", "-lc", cmdScript},
			"env": []taskEnvVar{
				{Name: "OPENAI_API_KEY", Value: "placeholder"},
				{Name: "PI_CODING_AGENT_DIR", Value: "/workspace/.omp/agent"},
			},
			"debug": true,
		},
	}
	specMap := m["spec"].(map[string]any)
	if spec.Workspace != "" {
		specMap["workspace"] = namedRef{Name: spec.Workspace}
	}
	if spec.Gateway != "" {
		specMap["gateway"] = namedRef{Name: spec.Gateway}
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("axclient: encode idle task: %w", err)
	}
	return raw, nil
}

// EnsureIdleTask creates/resumes a persistent sandbox task and waits until its
// Unix-socket runner responds to ping.
func (c *CLIRunner) EnsureIdleTask(ctx context.Context, spec IdleTaskSpec) error {
	raw, err := idleTaskManifest(spec, c.Image)
	if err != nil {
		return err
	}
	apply := exec.CommandContext(ctx, c.bin(), "apply", "-f", "-")
	apply.Stdin = bytes.NewReader(raw)
	if out, err := apply.CombinedOutput(); err != nil {
		return fmt.Errorf("axclient: ax apply idle task: %w: %s", err, strings.TrimSpace(string(out)))
	}
	if err := c.ResumeTask(ctx, spec.AteSpace, spec.Name); err != nil {
		return err
	}
	return c.waitRPCPing(ctx, spec.AteSpace, spec.Name)
}

// SuspendTask checkpoints the running sandbox task to RustFS and frees its worker slot.
func (c *CLIRunner) SuspendTask(ctx context.Context, atespace, name string) error {
	out, err := exec.CommandContext(ctx, c.bin(), "-a", atespace, "suspend", "task", name).CombinedOutput()
	if err != nil {
		return fmt.Errorf("axclient: suspend task %s: %w: %s", name, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// ResumeTask wakes a suspended sandbox task and waits for its Unix-socket runner.
func (c *CLIRunner) ResumeTask(ctx context.Context, atespace, name string) error {
	out, err := exec.CommandContext(ctx, c.bin(), "-a", atespace, "resume", "task", name, "--wait").CombinedOutput()
	if err != nil {
		return fmt.Errorf("axclient: resume task %s: %w: %s", name, err, strings.TrimSpace(string(out)))
	}
	return c.waitRPCPing(ctx, atespace, name)
}

// GetTaskState returns the AX task state ("Running", "Suspended", etc.) or "".
func (c *CLIRunner) GetTaskState(ctx context.Context, atespace, name string) (string, error) {
	out, err := exec.CommandContext(ctx, c.bin(), "-a", atespace, "get", "task", name, "-o", "json").CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("axclient: get task %s: %w: %s", name, err, strings.TrimSpace(string(out)))
	}
	var doc struct {
		Status struct {
			State string `json:"state"`
		} `json:"status"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		return "", nil
	}
	return doc.Status.State, nil
}

func (c *CLIRunner) waitRPCPing(ctx context.Context, atespace, name string) error {
	var lastErr error
	for i := 0; i < 20; i++ {
		resp, err := c.ExecTool(ctx, atespace, name, ToolRPCRequest{Action: "ping"})
		if err == nil && resp.OK {
			return nil
		}
		lastErr = err
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(400 * time.Millisecond):
		}
	}
	if lastErr != nil {
		return fmt.Errorf("axclient: sandbox rpc ping failed: %w", lastErr)
	}
	return fmt.Errorf("axclient: sandbox rpc ping timed out")
}

// ExecTool sends a single ToolRPCRequest to the sandbox's Unix-socket runner.
func (c *CLIRunner) ExecTool(ctx context.Context, atespace, name string, req ToolRPCRequest) (ToolRPCResponse, error) {
	payload, err := json.Marshal(req)
	if err != nil {
		return ToolRPCResponse{}, err
	}
	cmd := exec.CommandContext(ctx, c.bin(), "-a", atespace, "ssh", name, "--", "python3", "-c", rpcCallPy)
	cmd.Stdin = bytes.NewReader(payload)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return ToolRPCResponse{}, fmt.Errorf("axclient: rpc %s on %s: %w: %s", req.Action, name, err, strings.TrimSpace(stderr.String()))
	}
	var resp ToolRPCResponse
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &resp); err != nil {
		return ToolRPCResponse{}, fmt.Errorf("axclient: decode rpc response: %w (%s)", err, strings.TrimSpace(stdout.String()))
	}
	return resp, nil
}

// RunOMPTurn executes omp --mode json inside the sandbox via the Unix-socket runner,
// streaming each raw JSON line to onLine as it arrives.
func (c *CLIRunner) RunOMPTurn(ctx context.Context, atespace, name, model, prompt string, onLine func(string)) (string, error) {
	payload, err := json.Marshal(ToolRPCRequest{
		Action: "omp",
		Model:  model,
		Prompt: prompt,
	})
	if err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, c.bin(), "-a", atespace, "ssh", name, "--", "python3", "-c", rpcCallPy)
	cmd.Stdin = bytes.NewReader(payload)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("axclient: start omp rpc: %w", err)
	}

	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	var rawLines strings.Builder
	var finalErr error
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var frame struct {
			Event    string `json:"event"`
			OK       *bool  `json:"ok"`
			ExitCode int    `json:"exit_code"`
			Error    string `json:"error"`
		}
		if err := json.Unmarshal([]byte(line), &frame); err != nil {
			continue
		}
		if frame.Event != "" {
			rawLines.WriteString(frame.Event)
			rawLines.WriteByte('\n')
			if onLine != nil {
				onLine(frame.Event)
			}
		}
		if frame.OK != nil && !*frame.OK {
			if frame.Error != "" {
				finalErr = fmt.Errorf("omp rpc: %s", frame.Error)
			} else {
				finalErr = fmt.Errorf("omp exited with code %d", frame.ExitCode)
			}
		}
	}
	if scanErr := scanner.Err(); scanErr != nil && finalErr == nil {
		finalErr = scanErr
	}
	_, _ = io.Copy(io.Discard, stdout)
	if waitErr := cmd.Wait(); waitErr != nil && finalErr == nil {
		finalErr = fmt.Errorf("axclient: omp ssh %s: %w: %s", name, waitErr, strings.TrimSpace(stderr.String()))
	}
	return rawLines.String(), finalErr
}

// SyncFilesToWorkspace packs srcDir and extracts it into /workspace via the Unix-socket runner.
func (c *CLIRunner) SyncFilesToWorkspace(ctx context.Context, atespace, name, srcDir string) error {
	archive, err := packSeedDir(srcDir)
	if err != nil {
		return err
	}
	if len(archive) == 0 {
		return nil
	}
	resp, err := c.ExecTool(ctx, atespace, name, ToolRPCRequest{
		Action: "extract_tar_b64",
		TarB64: base64.StdEncoding.EncodeToString(archive),
	})
	if err != nil {
		return err
	}
	if !resp.OK {
		return fmt.Errorf("axclient: sync workspace: %s", resp.Error)
	}
	return nil
}
