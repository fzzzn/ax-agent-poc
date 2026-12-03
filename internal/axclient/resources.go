package axclient

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

var resourceNameRx = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// ValidResourceName checks Kubernetes/AX DNS-label naming rules.
func ValidResourceName(name string) bool {
	return resourceNameRx.MatchString(strings.TrimSpace(name))
}

// AXCondition captures an AX status condition.
type AXCondition struct {
	Type       string `json:"type"`
	Status     string `json:"status"`
	Reason     string `json:"reason,omitempty"`
	Message    string `json:"message,omitempty"`
	UpdateTime string `json:"updateTime,omitempty"`
}

// AXSetupFile describes a seeded file in an AX Workspace.
type AXSetupFile struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

// AXGitRepo describes a git repository mounted/cloned into an AX Workspace.
type AXGitRepo struct {
	URL  string `json:"url"`
	Path string `json:"path,omitempty"`
	Ref  string `json:"ref,omitempty"`
}

// AXMCPServer describes an MCP server configured on an AX Workspace.
type AXMCPServer struct {
	Name    string   `json:"name"`
	Command string   `json:"command,omitempty"`
	Args    []string `json:"args,omitempty"`
	URL     string   `json:"url,omitempty"`
}

// AXWorkspace represents an ax.io/v1alpha1 Workspace resource.
type AXWorkspace struct {
	Name          string        `json:"name"`
	Atespace      string        `json:"atespace"`
	UID           string        `json:"uid,omitempty"`
	Image         string        `json:"image,omitempty"`
	CPULimit      string        `json:"cpuLimit,omitempty"`
	MemoryLimit   string        `json:"memoryLimit,omitempty"`
	SetupGateway  string        `json:"setupGateway,omitempty"`
	SetupCommands []string      `json:"setupCommands,omitempty"`
	SetupFiles    []AXSetupFile `json:"setupFiles,omitempty"`
	GitRepos      []AXGitRepo   `json:"gitRepos,omitempty"`
	MCPServers    []AXMCPServer `json:"mcpServers,omitempty"`
	Phase         string        `json:"phase,omitempty"`
	SnapshotTag   string        `json:"snapshotTag,omitempty"`
	Conditions    []AXCondition `json:"conditions,omitempty"`
	CreateTime    string        `json:"createTime,omitempty"`
	RawYAML       string        `json:"rawYaml,omitempty"`
}

// AXHeaderEffect describes an Envoy header replacement using an ate-secret:// URI.
type AXHeaderEffect struct {
	Header        string `json:"header"`
	Prefix        string `json:"prefix,omitempty"`
	CredentialURI string `json:"credentialUri"`
}

// AXEgressRule describes one HTTPS egress allowlist + credential injection rule.
type AXEgressRule struct {
	Hostnames      []string         `json:"hostnames"`
	ReplaceHeaders []AXHeaderEffect `json:"replaceHeaders,omitempty"`
}

// AXGateway represents an ax.io/v1alpha1 Gateway resource.
type AXGateway struct {
	Name       string         `json:"name"`
	Atespace   string         `json:"atespace"`
	UID        string         `json:"uid,omitempty"`
	Egress     []AXEgressRule `json:"egress"`
	CreateTime string         `json:"createTime,omitempty"`
	RawYAML    string         `json:"rawYaml,omitempty"`
}

// AXModel represents an ax.io/v1alpha1 Model resource.
type AXModel struct {
	Name       string `json:"name"`
	Atespace   string `json:"atespace"`
	UID        string `json:"uid,omitempty"`
	Provider   string `json:"provider"`
	Model      string `json:"model"`
	SecretName string `json:"secretName,omitempty"`
	SecretKey  string `json:"secretKey,omitempty"`
	CreateTime string `json:"createTime,omitempty"`
	RawYAML    string `json:"rawYaml,omitempty"`
}

// AXTaskSummary is one row from `ax get tasks`.
type AXTaskSummary struct {
	Name     string `json:"name"`
	Atespace string `json:"atespace"`
	State    string `json:"state"`
	Actor    string `json:"actor"`
	Age      string `json:"age"`
}

// AXTaskDetail represents an ax.io/v1alpha1 Task resource with Substrate identity metadata.
type AXTaskDetail struct {
	Name        string        `json:"name"`
	Atespace    string        `json:"atespace"`
	UID         string        `json:"uid,omitempty"`
	State       string        `json:"state,omitempty"`
	Actor       string        `json:"actor,omitempty"`
	ActorUID    string        `json:"actorUid,omitempty"`
	SPIFFEID    string        `json:"spiffeId,omitempty"`
	Template    string        `json:"template,omitempty"`
	SessionID   string        `json:"sessionId,omitempty"`
	Workspace   string        `json:"workspace,omitempty"`
	Gateway     string        `json:"gateway,omitempty"`
	Image       string        `json:"image,omitempty"`
	CPULimit    string        `json:"cpuLimit,omitempty"`
	MemoryLimit string        `json:"memoryLimit,omitempty"`
	SnapshotTag string        `json:"snapshotTag,omitempty"`
	Conditions  []AXCondition `json:"conditions,omitempty"`
	CreateTime  string        `json:"createTime,omitempty"`
	RawYAML     string        `json:"rawYaml,omitempty"`
}

// ControlPlane manages AX Workspaces, Gateways, Models, and Tasks via ax-server.
type ControlPlane interface {
	ListWorkspaces(ctx context.Context, atespace string) ([]AXWorkspace, error)
	GetWorkspace(ctx context.Context, atespace, name string) (AXWorkspace, error)
	ApplyWorkspace(ctx context.Context, ws AXWorkspace) (AXWorkspace, error)
	DeleteWorkspace(ctx context.Context, atespace, name string) error

	ListGateways(ctx context.Context, atespace string) ([]AXGateway, error)
	GetGateway(ctx context.Context, atespace, name string) (AXGateway, error)
	ApplyGateway(ctx context.Context, gw AXGateway) (AXGateway, error)
	DeleteGateway(ctx context.Context, atespace, name string) error

	ListModels(ctx context.Context, atespace string) ([]AXModel, error)
	GetModel(ctx context.Context, atespace, name string) (AXModel, error)
	ApplyModel(ctx context.Context, m AXModel) (AXModel, error)
	DeleteModel(ctx context.Context, atespace, name string) error

	ListTasks(ctx context.Context, atespace string) ([]AXTaskSummary, error)
	GetTaskDetail(ctx context.Context, atespace, name string) (AXTaskDetail, error)
}

var _ ControlPlane = (*CLIRunner)(nil)

func normAtespace(atespace string) string {
	a := strings.TrimSpace(atespace)
	if a == "" {
		return "default"
	}
	return a
}

func (c *CLIRunner) runAX(ctx context.Context, atespace string, args ...string) (string, error) {
	full := append([]string{"-a", normAtespace(atespace)}, args...)
	cmd := exec.CommandContext(ctx, c.bin(), full...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		return "", fmt.Errorf("ax %s: %w: %s", strings.Join(args, " "), err, msg)
	}
	return stdout.String(), nil
}

func (c *CLIRunner) applyJSON(ctx context.Context, atespace string, payload any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("axclient: marshal manifest: %w", err)
	}
	cmd := exec.CommandContext(ctx, c.bin(), "-a", normAtespace(atespace), "apply", "-f", "-")
	cmd.Stdin = bytes.NewReader(raw)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("ax apply: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func parseTableRows(raw string) [][]string {
	var rows [][]string
	lines := strings.Split(raw, "\n")
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "NAME ") || strings.HasPrefix(trimmed, "NAME\t") || strings.HasPrefix(trimmed, "No ") {
			continue
		}
		fields := strings.Fields(trimmed)
		if len(fields) > 0 {
			rows = append(rows, fields)
		}
	}
	return rows
}

func extractSnapshotTag(conds []AXCondition) string {
	for _, cond := range conds {
		if idx := strings.Index(cond.Message, "Snapshot tag "); idx >= 0 {
			rest := cond.Message[idx+len("Snapshot tag "):]
			fields := strings.Fields(rest)
			if len(fields) > 0 {
				return fields[0]
			}
		}
		if idx := strings.Index(cond.Message, "snapshot tag "); idx >= 0 {
			rest := cond.Message[idx+len("snapshot tag "):]
			fields := strings.Fields(rest)
			if len(fields) > 0 {
				return fields[0]
			}
		}
	}
	return ""
}

// ListWorkspaces returns all Workspaces in atespace.
func (c *CLIRunner) ListWorkspaces(ctx context.Context, atespace string) ([]AXWorkspace, error) {
	raw, err := c.runAX(ctx, atespace, "get", "workspaces")
	if err != nil {
		return nil, err
	}
	rows := parseTableRows(raw)
	out := make([]AXWorkspace, 0, len(rows))
	for _, cols := range rows {
		name := cols[0]
		ws, err := c.GetWorkspace(ctx, atespace, name)
		if err != nil {
			ws = AXWorkspace{Name: name, Atespace: normAtespace(atespace)}
			if len(cols) >= 3 {
				ws.Phase = cols[2]
			}
		}
		out = append(out, ws)
	}
	return out, nil
}

// GetWorkspace fetches and parses one Workspace YAML.
func (c *CLIRunner) GetWorkspace(ctx context.Context, atespace, name string) (AXWorkspace, error) {
	if !ValidResourceName(name) {
		return AXWorkspace{}, fmt.Errorf("invalid workspace name %q", name)
	}
	raw, err := c.runAX(ctx, atespace, "get", "workspace", name)
	if err != nil {
		return AXWorkspace{}, err
	}
	return ParseWorkspaceYAML(raw)
}

// ParseWorkspaceYAML parses `ax get workspace <name>` YAML output.
func ParseWorkspaceYAML(raw string) (AXWorkspace, error) {
	var doc struct {
		Metadata struct {
			Name       string `yaml:"name"`
			Atespace   string `yaml:"atespace"`
			UID        string `yaml:"uid"`
			CreateTime string `yaml:"createTime"`
		} `yaml:"metadata"`
		Spec struct {
			Profile struct {
				Image     string `yaml:"image"`
				Resources struct {
					Limits struct {
						CPU    string `yaml:"cpu"`
						Memory string `yaml:"memory"`
					} `yaml:"limits"`
				} `yaml:"resources"`
			} `yaml:"profile"`
			Setup struct {
				Files []struct {
					Path    string `yaml:"path"`
					Content string `yaml:"content"`
				} `yaml:"files"`
				Commands []string `yaml:"commands"`
				Gateway  struct {
					Name string `yaml:"name"`
				} `yaml:"gateway"`
			} `yaml:"setup"`
			GitRepos []struct {
				URL  string `yaml:"url"`
				Path string `yaml:"path"`
				Ref  string `yaml:"ref"`
			} `yaml:"gitRepos"`
			MCPServers []struct {
				Name    string   `yaml:"name"`
				Command string   `yaml:"command"`
				Args    []string `yaml:"args"`
				URL     string   `yaml:"url"`
			} `yaml:"mcpServers"`
		} `yaml:"spec"`
		Status struct {
			Phase      string        `yaml:"phase"`
			Conditions []AXCondition `yaml:"conditions"`
		} `yaml:"status"`
	}
	if err := yaml.Unmarshal([]byte(raw), &doc); err != nil {
		return AXWorkspace{}, fmt.Errorf("parse workspace yaml: %w", err)
	}
	ws := AXWorkspace{
		Name:          doc.Metadata.Name,
		Atespace:      doc.Metadata.Atespace,
		UID:           doc.Metadata.UID,
		CreateTime:    doc.Metadata.CreateTime,
		Image:         doc.Spec.Profile.Image,
		CPULimit:      doc.Spec.Profile.Resources.Limits.CPU,
		MemoryLimit:   doc.Spec.Profile.Resources.Limits.Memory,
		SetupGateway:  doc.Spec.Setup.Gateway.Name,
		SetupCommands: doc.Spec.Setup.Commands,
		Phase:         doc.Status.Phase,
		Conditions:    doc.Status.Conditions,
		SnapshotTag:   extractSnapshotTag(doc.Status.Conditions),
		RawYAML:       raw,
	}
	for _, f := range doc.Spec.Setup.Files {
		ws.SetupFiles = append(ws.SetupFiles, AXSetupFile{Path: f.Path, Content: f.Content})
	}
	for _, g := range doc.Spec.GitRepos {
		ws.GitRepos = append(ws.GitRepos, AXGitRepo{URL: g.URL, Path: g.Path, Ref: g.Ref})
	}
	for _, m := range doc.Spec.MCPServers {
		ws.MCPServers = append(ws.MCPServers, AXMCPServer{Name: m.Name, Command: m.Command, Args: m.Args, URL: m.URL})
	}
	return ws, nil
}

// BuildWorkspaceManifest constructs an ax.io/v1alpha1 Workspace object.
func BuildWorkspaceManifest(ws AXWorkspace, defaultImage string) (map[string]any, error) {
	name := strings.TrimSpace(ws.Name)
	if !ValidResourceName(name) {
		return nil, fmt.Errorf("invalid workspace name %q (lowercase alphanumeric and hyphens only)", ws.Name)
	}
	atespace := normAtespace(ws.Atespace)
	img := strings.TrimSpace(ws.Image)
	if img == "" {
		img = defaultImage
	}
	cpu := strings.TrimSpace(ws.CPULimit)
	if cpu == "" {
		cpu = "1"
	}
	mem := strings.TrimSpace(ws.MemoryLimit)
	if mem == "" {
		mem = "2Gi"
	}

	spec := map[string]any{
		"profile": map[string]any{
			"image": img,
			"resources": map[string]any{
				"limits": map[string]string{
					"cpu":    cpu,
					"memory": mem,
				},
			},
		},
	}

	setup := map[string]any{}
	if len(ws.SetupFiles) > 0 {
		setup["files"] = ws.SetupFiles
	}
	if len(ws.SetupCommands) > 0 {
		setup["commands"] = ws.SetupCommands
	}
	if strings.TrimSpace(ws.SetupGateway) != "" {
		setup["gateway"] = namedRef{Name: strings.TrimSpace(ws.SetupGateway)}
	}
	if len(setup) > 0 {
		spec["setup"] = setup
	}
	if len(ws.GitRepos) > 0 {
		spec["gitRepos"] = ws.GitRepos
	}
	if len(ws.MCPServers) > 0 {
		spec["mcpServers"] = ws.MCPServers
	}

	return map[string]any{
		"apiVersion": "ax.io/v1alpha1",
		"kind":       "Workspace",
		"metadata": map[string]any{
			"name":     name,
			"atespace": atespace,
		},
		"spec": spec,
	}, nil
}

// ApplyWorkspace creates or updates an AX Workspace.
func (c *CLIRunner) ApplyWorkspace(ctx context.Context, ws AXWorkspace) (AXWorkspace, error) {
	manifest, err := BuildWorkspaceManifest(ws, c.Image)
	if err != nil {
		return AXWorkspace{}, err
	}
	if err := c.applyJSON(ctx, ws.Atespace, manifest); err != nil {
		return AXWorkspace{}, err
	}
	return c.GetWorkspace(ctx, ws.Atespace, ws.Name)
}

// DeleteWorkspace deletes an AX Workspace.
func (c *CLIRunner) DeleteWorkspace(ctx context.Context, atespace, name string) error {
	if !ValidResourceName(name) {
		return fmt.Errorf("invalid workspace name %q", name)
	}
	_, err := c.runAX(ctx, atespace, "delete", "workspace", name)
	return err
}

// ListGateways returns all Gateways in atespace.
func (c *CLIRunner) ListGateways(ctx context.Context, atespace string) ([]AXGateway, error) {
	raw, err := c.runAX(ctx, atespace, "get", "gateways")
	if err != nil {
		return nil, err
	}
	rows := parseTableRows(raw)
	out := make([]AXGateway, 0, len(rows))
	for _, cols := range rows {
		name := cols[0]
		gw, err := c.GetGateway(ctx, atespace, name)
		if err != nil {
			gw = AXGateway{Name: name, Atespace: normAtespace(atespace)}
		}
		out = append(out, gw)
	}
	return out, nil
}

// GetGateway fetches and parses one Gateway YAML.
func (c *CLIRunner) GetGateway(ctx context.Context, atespace, name string) (AXGateway, error) {
	if !ValidResourceName(name) {
		return AXGateway{}, fmt.Errorf("invalid gateway name %q", name)
	}
	raw, err := c.runAX(ctx, atespace, "get", "gateway", name)
	if err != nil {
		return AXGateway{}, err
	}
	return ParseGatewayYAML(raw)
}

// ParseGatewayYAML parses `ax get gateway <name>` YAML output.
func ParseGatewayYAML(raw string) (AXGateway, error) {
	var doc struct {
		Metadata struct {
			Name       string `yaml:"name"`
			Atespace   string `yaml:"atespace"`
			UID        string `yaml:"uid"`
			CreateTime string `yaml:"createTime"`
		} `yaml:"metadata"`
		Spec struct {
			Egress []struct {
				HTTPS *struct {
					Hostnames []string `yaml:"hostnames"`
					Effects   *struct {
						ReplaceHeaders []struct {
							Header        string `yaml:"header"`
							Prefix        string `yaml:"prefix"`
							CredentialURI string `yaml:"credentialUri"`
						} `yaml:"replaceHeaders"`
					} `yaml:"effects"`
				} `yaml:"https"`
			} `yaml:"egress"`
		} `yaml:"spec"`
	}
	if err := yaml.Unmarshal([]byte(raw), &doc); err != nil {
		return AXGateway{}, fmt.Errorf("parse gateway yaml: %w", err)
	}
	gw := AXGateway{
		Name:       doc.Metadata.Name,
		Atespace:   doc.Metadata.Atespace,
		UID:        doc.Metadata.UID,
		CreateTime: doc.Metadata.CreateTime,
		RawYAML:    raw,
	}
	for _, rule := range doc.Spec.Egress {
		if rule.HTTPS == nil {
			continue
		}
		r := AXEgressRule{Hostnames: rule.HTTPS.Hostnames}
		if rule.HTTPS.Effects != nil {
			for _, h := range rule.HTTPS.Effects.ReplaceHeaders {
				r.ReplaceHeaders = append(r.ReplaceHeaders, AXHeaderEffect{
					Header:        h.Header,
					Prefix:        h.Prefix,
					CredentialURI: h.CredentialURI,
				})
			}
		}
		gw.Egress = append(gw.Egress, r)
	}
	return gw, nil
}

// BuildGatewayManifest constructs an ax.io/v1alpha1 Gateway object.
func BuildGatewayManifest(gw AXGateway) (map[string]any, error) {
	name := strings.TrimSpace(gw.Name)
	if !ValidResourceName(name) {
		return nil, fmt.Errorf("invalid gateway name %q (lowercase alphanumeric and hyphens only)", gw.Name)
	}
	egress := make([]map[string]any, 0, len(gw.Egress))
	for _, rule := range gw.Egress {
		var hosts []string
		for _, h := range rule.Hostnames {
			if trimmed := strings.TrimSpace(h); trimmed != "" {
				hosts = append(hosts, trimmed)
			}
		}
		if len(hosts) == 0 {
			continue
		}
		httpsSpec := map[string]any{
			"hostnames": hosts,
		}
		if len(rule.ReplaceHeaders) > 0 {
			httpsSpec["effects"] = map[string]any{
				"replaceHeaders": rule.ReplaceHeaders,
			}
		}
		egress = append(egress, map[string]any{"https": httpsSpec})
	}
	if len(egress) == 0 {
		return nil, fmt.Errorf("at least one egress rule with hostnames is required")
	}
	return map[string]any{
		"apiVersion": "ax.io/v1alpha1",
		"kind":       "Gateway",
		"metadata": map[string]any{
			"name":     name,
			"atespace": normAtespace(gw.Atespace),
		},
		"spec": map[string]any{
			"egress": egress,
		},
	}, nil
}

// ApplyGateway creates or updates an AX Gateway.
func (c *CLIRunner) ApplyGateway(ctx context.Context, gw AXGateway) (AXGateway, error) {
	manifest, err := BuildGatewayManifest(gw)
	if err != nil {
		return AXGateway{}, err
	}
	if err := c.applyJSON(ctx, gw.Atespace, manifest); err != nil {
		return AXGateway{}, err
	}
	return c.GetGateway(ctx, gw.Atespace, gw.Name)
}

// DeleteGateway deletes an AX Gateway.
func (c *CLIRunner) DeleteGateway(ctx context.Context, atespace, name string) error {
	if !ValidResourceName(name) {
		return fmt.Errorf("invalid gateway name %q", name)
	}
	_, err := c.runAX(ctx, atespace, "delete", "gateway", name)
	return err
}

// ListModels returns all Models in atespace.
func (c *CLIRunner) ListModels(ctx context.Context, atespace string) ([]AXModel, error) {
	raw, err := c.runAX(ctx, atespace, "get", "models")
	if err != nil {
		return nil, err
	}
	rows := parseTableRows(raw)
	out := make([]AXModel, 0, len(rows))
	for _, cols := range rows {
		name := cols[0]
		m, err := c.GetModel(ctx, atespace, name)
		if err != nil {
			m = AXModel{Name: name, Atespace: normAtespace(atespace)}
			if len(cols) >= 4 {
				m.Provider = cols[2]
				m.Model = cols[3]
			}
		}
		out = append(out, m)
	}
	return out, nil
}

// GetModel fetches and parses one Model YAML.
func (c *CLIRunner) GetModel(ctx context.Context, atespace, name string) (AXModel, error) {
	if !ValidResourceName(name) {
		return AXModel{}, fmt.Errorf("invalid model name %q", name)
	}
	raw, err := c.runAX(ctx, atespace, "get", "model", name)
	if err != nil {
		return AXModel{}, err
	}
	return ParseModelYAML(raw)
}

// ParseModelYAML parses `ax get model <name>` YAML output.
func ParseModelYAML(raw string) (AXModel, error) {
	var doc struct {
		Metadata struct {
			Name       string `yaml:"name"`
			Atespace   string `yaml:"atespace"`
			UID        string `yaml:"uid"`
			CreateTime string `yaml:"createTime"`
		} `yaml:"metadata"`
		Spec struct {
			Provider  string `yaml:"provider"`
			Model     string `yaml:"model"`
			SecretKey struct {
				Name string `yaml:"name"`
				Key  string `yaml:"key"`
			} `yaml:"secretKey"`
		} `yaml:"spec"`
	}
	if err := yaml.Unmarshal([]byte(raw), &doc); err != nil {
		return AXModel{}, fmt.Errorf("parse model yaml: %w", err)
	}
	return AXModel{
		Name:       doc.Metadata.Name,
		Atespace:   doc.Metadata.Atespace,
		UID:        doc.Metadata.UID,
		CreateTime: doc.Metadata.CreateTime,
		Provider:   doc.Spec.Provider,
		Model:      doc.Spec.Model,
		SecretName: doc.Spec.SecretKey.Name,
		SecretKey:  doc.Spec.SecretKey.Key,
		RawYAML:    raw,
	}, nil
}

// BuildModelManifest constructs an ax.io/v1alpha1 Model object.
func BuildModelManifest(m AXModel) (map[string]any, error) {
	name := strings.TrimSpace(m.Name)
	if !ValidResourceName(name) {
		return nil, fmt.Errorf("invalid model name %q (lowercase alphanumeric and hyphens only)", m.Name)
	}
	provider := strings.TrimSpace(m.Provider)
	modelID := strings.TrimSpace(m.Model)
	if provider == "" || modelID == "" {
		return nil, fmt.Errorf("provider and model are required")
	}
	spec := map[string]any{
		"provider": provider,
		"model":    modelID,
	}
	if strings.TrimSpace(m.SecretName) != "" && strings.TrimSpace(m.SecretKey) != "" {
		spec["secretKey"] = map[string]string{
			"name": strings.TrimSpace(m.SecretName),
			"key":  strings.TrimSpace(m.SecretKey),
		}
	}
	return map[string]any{
		"apiVersion": "ax.io/v1alpha1",
		"kind":       "Model",
		"metadata": map[string]any{
			"name":     name,
			"atespace": normAtespace(m.Atespace),
		},
		"spec": spec,
	}, nil
}

// ApplyModel creates or updates an AX Model.
func (c *CLIRunner) ApplyModel(ctx context.Context, m AXModel) (AXModel, error) {
	manifest, err := BuildModelManifest(m)
	if err != nil {
		return AXModel{}, err
	}
	if err := c.applyJSON(ctx, m.Atespace, manifest); err != nil {
		return AXModel{}, err
	}
	return c.GetModel(ctx, m.Atespace, m.Name)
}

// DeleteModel deletes an AX Model.
func (c *CLIRunner) DeleteModel(ctx context.Context, atespace, name string) error {
	if !ValidResourceName(name) {
		return fmt.Errorf("invalid model name %q", name)
	}
	_, err := c.runAX(ctx, atespace, "delete", "model", name)
	return err
}

// ListTasks returns task summaries in atespace.
func (c *CLIRunner) ListTasks(ctx context.Context, atespace string) ([]AXTaskSummary, error) {
	raw, err := c.runAX(ctx, atespace, "get", "tasks")
	if err != nil {
		return nil, err
	}
	rows := parseTableRows(raw)
	out := make([]AXTaskSummary, 0, len(rows))
	for _, cols := range rows {
		item := AXTaskSummary{Name: cols[0], Atespace: normAtespace(atespace)}
		if len(cols) >= 2 {
			item.Atespace = cols[1]
		}
		if len(cols) >= 3 {
			item.State = cols[2]
		}
		if len(cols) >= 4 {
			item.Actor = cols[3]
		}
		if len(cols) >= 5 {
			item.Age = cols[4]
		}
		out = append(out, item)
	}
	return out, nil
}

// GetTaskDetail fetches and parses one Task YAML.
func (c *CLIRunner) GetTaskDetail(ctx context.Context, atespace, name string) (AXTaskDetail, error) {
	if !ValidResourceName(name) {
		return AXTaskDetail{}, fmt.Errorf("invalid task name %q", name)
	}
	raw, err := c.runAX(ctx, atespace, "get", "task", name)
	if err != nil {
		return AXTaskDetail{}, err
	}
	return ParseTaskYAML(raw)
}

// ParseTaskYAML parses `ax get task <name>` YAML output.
func ParseTaskYAML(raw string) (AXTaskDetail, error) {
	var doc struct {
		Metadata struct {
			Name       string `yaml:"name"`
			Atespace   string `yaml:"atespace"`
			UID        string `yaml:"uid"`
			CreateTime string `yaml:"createTime"`
		} `yaml:"metadata"`
		Spec struct {
			Profile struct {
				Image     string `yaml:"image"`
				Resources struct {
					Limits struct {
						CPU    string `yaml:"cpu"`
						Memory string `yaml:"memory"`
					} `yaml:"limits"`
				} `yaml:"resources"`
			} `yaml:"profile"`
			Workspace struct {
				Name string `yaml:"name"`
			} `yaml:"workspace"`
			Gateway struct {
				Name string `yaml:"name"`
			} `yaml:"gateway"`
			SessionID string `yaml:"sessionId"`
		} `yaml:"spec"`
		Status struct {
			Actor       string `yaml:"actor"`
			ActorUID    string `yaml:"actorUid"`
			State       string `yaml:"state"`
			AteTemplate struct {
				Name     string `yaml:"name"`
				Atespace string `yaml:"atespace"`
			} `yaml:"ateTemplate"`
			Conditions []AXCondition `yaml:"conditions"`
		} `yaml:"status"`
	}
	if err := yaml.Unmarshal([]byte(raw), &doc); err != nil {
		return AXTaskDetail{}, fmt.Errorf("parse task yaml: %w", err)
	}
	atespace := normAtespace(doc.Metadata.Atespace)
	spiffe := ""
	if doc.Status.Actor != "" {
		spiffe = fmt.Sprintf("spiffe://substrate-actor.local/worker-for-actor/%s/%s", atespace, doc.Status.Actor)
	}
	tpl := doc.Status.AteTemplate.Name
	if doc.Status.AteTemplate.Atespace != "" && tpl != "" {
		tpl = doc.Status.AteTemplate.Atespace + "/" + tpl
	}
	state := doc.Status.State
	if state == "" {
		for _, cond := range doc.Status.Conditions {
			if cond.Type == "Ready" && cond.Reason != "" {
				state = cond.Reason
			}
		}
	}
	return AXTaskDetail{
		Name:        doc.Metadata.Name,
		Atespace:    atespace,
		UID:         doc.Metadata.UID,
		CreateTime:  doc.Metadata.CreateTime,
		State:       state,
		Actor:       doc.Status.Actor,
		ActorUID:    doc.Status.ActorUID,
		SPIFFEID:    spiffe,
		Template:    tpl,
		SessionID:   doc.Spec.SessionID,
		Workspace:   doc.Spec.Workspace.Name,
		Gateway:     doc.Spec.Gateway.Name,
		Image:       doc.Spec.Profile.Image,
		CPULimit:    doc.Spec.Profile.Resources.Limits.CPU,
		MemoryLimit: doc.Spec.Profile.Resources.Limits.Memory,
		SnapshotTag: extractSnapshotTag(doc.Status.Conditions),
		Conditions:  doc.Status.Conditions,
		RawYAML:     raw,
	}, nil
}
