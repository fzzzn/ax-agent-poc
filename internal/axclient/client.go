// Package axclient drives the ax sandbox CLI.
package axclient

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// TaskSpec describes one sandbox task.
type TaskSpec struct {
	Name       string
	AteSpace   string
	Workspace  string
	Gateway    string
	Model      string
	Prompt     string
	RepoURL    string
	TemplateID string
	SeedDir    string
}

// Runner is the set of sandbox operations the job manager needs.
type Runner interface {
	RunTask(ctx context.Context, spec TaskSpec) error
	CheckDone(ctx context.Context, atespace, name string) (done bool, exitCode int, err error)
	ReadLogs(ctx context.Context, atespace, name string) ([]string, error)
	ExportArtifacts(ctx context.Context, atespace, name, destDir string) ([]string, error)
	DeleteTask(ctx context.Context, atespace, name string) error
}

// ompScript waits for workspace seeding when AF_SEED=1, extracts the seed into /workspace,
// runs the agent in /workspace, tees its log, and records the exit code for polling.
const ompScript = `mkdir -p /workspace/.ax; if [ "${AF_SEED:-0}" = "1" ]; then i=0; while [ ! -f /tmp/af-seed/seed.ready ]; do i=$((i+1)); [ "$i" -gt 600 ] && exit 1; sleep 0.2; done; base64 -d /tmp/af-seed/seed.b64 | tar -C /workspace -xzf - || exit 1; rm -f /tmp/af-seed/seed.b64 /tmp/af-seed/seed.ready; fi; cd /workspace; /workspace/.ax/bin/omp -p --no-session --model "$1" -- "$2" 2>&1 | tee /workspace/.ax/agent.log; rc=${PIPESTATUS[0]}; echo "$rc" > /workspace/.ax/done; exit "$rc"`

// CLIRunner talks to the sandbox fleet through the ax binary.
type CLIRunner struct {
	Bin   string // ax binary; defaults to "ax"
	Image string // runner image used for tasks
}

var _ Runner = (*CLIRunner)(nil)

func (c *CLIRunner) bin() string {
	if c.Bin != "" {
		return c.Bin
	}
	return "ax"
}

type taskManifest struct {
	APIVersion string           `json:"apiVersion"`
	Kind       string           `json:"kind"`
	Metadata   taskMetadata     `json:"metadata"`
	Spec       taskSpecManifest `json:"spec"`
}

type taskMetadata struct {
	Name     string `json:"name"`
	AteSpace string `json:"atespace"`
}

type taskProfile struct {
	Image     string        `json:"image"`
	Resources taskResources `json:"resources"`
}

type taskResources struct {
	Limits map[string]string `json:"limits"`
}

type taskEnvVar struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type taskSpecManifest struct {
	Profile   taskProfile  `json:"profile"`
	Commands  []string     `json:"commands"`
	Env       []taskEnvVar `json:"env"`
	Debug     bool         `json:"debug"`
	Workspace namedRef     `json:"workspace"`
	Gateway   namedRef     `json:"gateway"`
}

type namedRef struct {
	Name string `json:"name"`
}

func manifest(spec TaskSpec, image string, seed bool) ([]byte, error) {
	env := []taskEnvVar{
		{Name: "OPENAI_API_KEY", Value: "placeholder"},
		{Name: "PI_CODING_AGENT_DIR", Value: "/workspace/.omp/agent"},
	}
	if seed {
		env = append(env, taskEnvVar{Name: "AF_SEED", Value: "1"})
	}
	m := taskManifest{
		APIVersion: "ax.io/v1alpha1",
		Kind:       "Task",
		Metadata: taskMetadata{
			Name:     spec.Name,
			AteSpace: spec.AteSpace,
		},
		Spec: taskSpecManifest{
			Profile: taskProfile{
				Image: image,
				Resources: taskResources{
					Limits: map[string]string{
						"cpu":    "1",
						"memory": "2Gi",
					},
				},
			},
			Commands: []string{
				"bash", "-lc", ompScript, "--", spec.Model, spec.Prompt,
			},
			Env:       env,
			Debug:     true,
			Workspace: namedRef{Name: spec.Workspace},
			Gateway:   namedRef{Name: spec.Gateway},
		},
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("axclient: encode task: %w", err)
	}
	return raw, nil
}

// RunTask applies the task manifest, resumes it in the sandbox, and seeds /workspace if requested.
func (c *CLIRunner) RunTask(ctx context.Context, spec TaskSpec) error {
	seedArchive, err := packSeedDir(spec.SeedDir)
	if err != nil {
		return err
	}
	raw, err := manifest(spec, c.Image, len(seedArchive) > 0)
	if err != nil {
		return err
	}
	apply := exec.CommandContext(ctx, c.bin(), "apply", "-f", "-")
	apply.Stdin = bytes.NewReader(raw)
	if out, err := apply.CombinedOutput(); err != nil {
		return fmt.Errorf("axclient: ax apply: %w: %s", err, strings.TrimSpace(string(out)))
	}
	resume := exec.CommandContext(ctx, c.bin(), "-a", spec.AteSpace, "resume", "task", spec.Name)
	if out, err := resume.CombinedOutput(); err != nil {
		return fmt.Errorf("axclient: resume task %s: %w: %s", spec.Name, err, strings.TrimSpace(string(out)))
	}
	if len(seedArchive) > 0 {
		if err := c.seedWorkspace(ctx, spec.AteSpace, spec.Name, seedArchive); err != nil {
			return err
		}
	}
	return nil
}

const maxSeedBytes = 5 << 20

var seedSkipRoots = map[string]bool{
	".ax":     true,
	".cache":  true,
	".config": true,
	".local":  true,
	".npm":    true,
	".omp":    true,
	".o2":     true,
}

func packSeedDir(seedDir string) ([]byte, error) {
	if seedDir == "" {
		return nil, nil
	}
	info, err := os.Stat(seedDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("axclient: stat seed dir: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("axclient: seed path %q is not a directory", seedDir)
	}

	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	var totalBytes int64
	var count int

	walkErr := filepath.WalkDir(seedDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(seedDir, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		slashRel := filepath.ToSlash(rel)
		top := strings.SplitN(slashRel, "/", 2)[0]
		if seedSkipRoots[top] {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("axclient: seed path %q cannot contain symlinks", slashRel)
		}
		if d.IsDir() {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		if !fi.Mode().IsRegular() {
			return fmt.Errorf("axclient: seed path %q is not a regular file", slashRel)
		}
		totalBytes += fi.Size()
		if totalBytes > maxSeedBytes {
			return fmt.Errorf("axclient: seed directory exceeds %d bytes", maxSeedBytes)
		}
		hdr, err := tar.FileInfoHeader(fi, "")
		if err != nil {
			return err
		}
		hdr.Name = slashRel
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(tw, f)
		if closeErr := f.Close(); copyErr == nil {
			copyErr = closeErr
		}
		if copyErr != nil {
			return copyErr
		}
		count++
		return nil
	})
	if walkErr != nil {
		_ = tw.Close()
		_ = gz.Close()
		return nil, walkErr
	}
	if err := tw.Close(); err != nil {
		_ = gz.Close()
		return nil, fmt.Errorf("axclient: close seed tar: %w", err)
	}
	if err := gz.Close(); err != nil {
		return nil, fmt.Errorf("axclient: close seed gzip: %w", err)
	}
	if count == 0 {
		return nil, nil
	}
	return buf.Bytes(), nil
}

func (c *CLIRunner) seedWorkspace(ctx context.Context, atespace, name string, archive []byte) error {
	encoded := base64.StdEncoding.EncodeToString(archive)

	var initErr error
	for attempt := 0; attempt < 10; attempt++ {
		if _, initErr = c.ssh(ctx, atespace, name, "mkdir -p /tmp/af-seed && chmod 0777 /tmp/af-seed && rm -f /tmp/af-seed/seed.ready && : > /tmp/af-seed/seed.b64 && chmod 0644 /tmp/af-seed/seed.b64"); initErr == nil {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	if initErr != nil {
		return fmt.Errorf("axclient: init seed: %w", initErr)
	}

	const chunkSize = 32 * 1024
	for offset := 0; offset < len(encoded); offset += chunkSize {
		end := offset + chunkSize
		if end > len(encoded) {
			end = len(encoded)
		}
		chunk := encoded[offset:end]
		cmd := fmt.Sprintf("printf '%%s' '%s' >> /tmp/af-seed/seed.b64", chunk)
		if _, err := c.ssh(ctx, atespace, name, cmd); err != nil {
			return fmt.Errorf("axclient: upload seed chunk: %w", err)
		}
	}

	if _, err := c.ssh(ctx, atespace, name, "touch /tmp/af-seed/seed.ready && chmod 0644 /tmp/af-seed/seed.ready"); err != nil {
		return fmt.Errorf("axclient: signal seed ready: %w", err)
	}
	return nil
}

// CheckDone reports whether the task wrote an exit code to /workspace/.ax/done.
func (c *CLIRunner) CheckDone(ctx context.Context, atespace, name string) (bool, int, error) {
	out, err := c.ssh(ctx, atespace, name, "cat /workspace/.ax/done 2>/dev/null || true")
	if err != nil {
		return false, 0, err
	}
	s := strings.TrimSpace(out)
	if s == "" {
		return false, 0, nil
	}
	code, err := strconv.Atoi(s)
	if err != nil {
		// The file exists but is not a complete integer yet; keep polling.
		return false, 0, nil
	}
	return true, code, nil
}

// ReadLogs returns the agent log captured inside the sandbox.
func (c *CLIRunner) ReadLogs(ctx context.Context, atespace, name string) ([]string, error) {
	out, err := c.ssh(ctx, atespace, name, "cat /workspace/.ax/agent.log 2>/dev/null || true")
	if err != nil {
		return nil, err
	}
	out = strings.TrimRight(out, "\n")
	if out == "" {
		return nil, nil
	}
	return strings.Split(out, "\n"), nil
}

func (c *CLIRunner) ssh(ctx context.Context, atespace, name, script string) (string, error) {
	cmd := exec.CommandContext(ctx, c.bin(), "-a", atespace, "ssh", name, "--", "sh", "-c", script)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("axclient: ax ssh %s: %w: %s", name, err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

// ExportArtifacts streams the workspace tarball out of the sandbox and extracts
// it into destDir, rejecting absolute and parent-relative entries.
func (c *CLIRunner) ExportArtifacts(ctx context.Context, atespace, name, destDir string) ([]string, error) {
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return nil, fmt.Errorf("axclient: create artifacts dir: %w", err)
	}
	cmd := exec.CommandContext(ctx, c.bin(), "-a", atespace, "ssh", name, "--",
		"tar", "-C", "/workspace", "--ignore-failed-read",
		"--exclude=.ax", "--exclude=.cache", "--exclude=.config",
		"--exclude=.local", "--exclude=.npm", "--exclude=.omp", "--exclude=.o2",
		"-cf", "-", ".")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("axclient: artifacts pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("axclient: start tar stream: %w", err)
	}
	files, extractErr := extractTar(stdout, destDir)
	if extractErr != nil {
		// Drain the pipe so the remote tar process can exit before Wait.
		_, _ = io.Copy(io.Discard, stdout)
	}
	if err := cmd.Wait(); extractErr == nil && err != nil {
		extractErr = fmt.Errorf("axclient: tar stream: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	if extractErr != nil {
		return nil, extractErr
	}
	return files, nil
}

// DeleteTask removes the sandbox task.
func (c *CLIRunner) DeleteTask(ctx context.Context, atespace, name string) error {
	out, err := exec.CommandContext(ctx, c.bin(), "-a", atespace, "delete", "task", name).CombinedOutput()
	if err != nil {
		return fmt.Errorf("axclient: delete task %s: %w: %s", name, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func extractTar(r io.Reader, destDir string) ([]string, error) {
	tr := tar.NewReader(r)
	var files []string
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return files, nil
		}
		if err != nil {
			return files, fmt.Errorf("axclient: read tar: %w", err)
		}
		name := path.Clean(strings.TrimPrefix(hdr.Name, "./"))
		if name == "." || name == "" {
			continue
		}
		dst, err := safeJoin(destDir, name)
		if err != nil {
			return files, err
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(dst, 0o755); err != nil {
				return files, fmt.Errorf("axclient: create dir %s: %w", name, err)
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return files, fmt.Errorf("axclient: create dir for %s: %w", name, err)
			}
			f, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
			if err != nil {
				return files, fmt.Errorf("axclient: create %s: %w", name, err)
			}
			_, copyErr := io.Copy(f, tr)
			if closeErr := f.Close(); copyErr == nil {
				copyErr = closeErr
			}
			if copyErr != nil {
				return files, fmt.Errorf("axclient: extract %s: %w", name, copyErr)
			}
			files = append(files, name)
		default:
			// Skip symlinks, hardlinks, devices, and other non-regular entries.
		}
	}
}

func safeJoin(root, name string) (string, error) {
	if name == "" || path.IsAbs(name) || filepath.IsAbs(name) {
		return "", fmt.Errorf("axclient: unsafe archive path %q", name)
	}
	clean := path.Clean(name)
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("axclient: unsafe archive path %q", name)
	}
	dst := filepath.Join(root, filepath.FromSlash(clean))
	rel, err := filepath.Rel(root, dst)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("axclient: unsafe archive path %q", name)
	}
	return dst, nil
}
