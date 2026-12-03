// Package substrate queries live Agent Substrate Kubernetes resources
// (WorkerPool, SandboxConfig, credential Secret names, and atenet-egress Envoy logs)
// using only the Go standard library.
package substrate

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	saTokenPath = "/var/run/secrets/kubernetes.io/serviceaccount/token"
	saCAPath    = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"
)

// WorkerPoolInfo summarizes an ate.dev/v1 WorkerPool.
type WorkerPoolInfo struct {
	Name          string `json:"name"`
	Namespace     string `json:"namespace"`
	WorkerImage   string `json:"workerImage"`
	SandboxClass  string `json:"sandboxClass"`
	ConfigRef     string `json:"configRef"`
	CPURequest    string `json:"cpuRequest"`
	CPULimit      string `json:"cpuLimit"`
	MemoryRequest string `json:"memoryRequest"`
	MemoryLimit   string `json:"memoryLimit"`
	Replicas      int    `json:"replicas"`
	ReadyReplicas int    `json:"readyReplicas"`
	Ready         bool   `json:"ready"`
}

// SandboxConfigInfo summarizes an ate.dev/v1 SandboxConfig.
type SandboxConfigInfo struct {
	Name           string   `json:"name"`
	SandboxClass   string   `json:"sandboxClass"`
	DefaultVersion string   `json:"defaultVersion"`
	Versions       []string `json:"versions"`
}

// CredentialSecretRef lists ONLY Secret metadata and key names (never secret values).
type CredentialSecretRef struct {
	Name      string   `json:"name"`
	Namespace string   `json:"namespace"`
	Keys      []string `json:"keys"`
	URIs      []string `json:"uris"`
}

// ClusterOverview aggregates Substrate infrastructure state.
type ClusterOverview struct {
	Available      bool                  `json:"available"`
	WorkerPools    []WorkerPoolInfo      `json:"workerPools"`
	SandboxConfigs []SandboxConfigInfo   `json:"sandboxConfigs"`
	Credentials    []CredentialSecretRef `json:"credentials"`
	Error          string                `json:"error,omitempty"`
}

// EgressEvent represents one parsed line from atenet-egress Envoy logs.
type EgressEvent struct {
	Time       string `json:"time,omitempty"`
	Leg        string `json:"leg"`
	Actor      string `json:"actor"`
	Atespace   string `json:"atespace"`
	SPIFFEID   string `json:"spiffeId,omitempty"`
	SNI        string `json:"sni,omitempty"`
	Authority  string `json:"authority,omitempty"`
	Method     string `json:"method,omitempty"`
	Path       string `json:"path,omitempty"`
	Protocol   string `json:"protocol,omitempty"`
	Flags      string `json:"flags,omitempty"`
	Status     string `json:"status,omitempty"`
	DurationMS int64  `json:"durationMs,omitempty"`
	BytesSent  int64  `json:"bytesSent,omitempty"`
	BytesRcvd  int64  `json:"bytesRcvd,omitempty"`
	Allowed    bool   `json:"allowed"`
}

// Inspector reads live Agent Substrate telemetry from Kubernetes.
type Inspector interface {
	Overview(ctx context.Context) (ClusterOverview, error)
	EgressAudit(ctx context.Context, atespace, actor string, limit int) ([]EgressEvent, error)
	CredentialSecrets(ctx context.Context) ([]CredentialSecretRef, error)
}

// K8sClient talks directly to the Kubernetes API server using ServiceAccount credentials.
type K8sClient struct {
	baseURL    string
	tokenPath  string
	httpClient *http.Client
	available  bool
}

// NewInCluster builds a K8sClient from the Pod's ServiceAccount mount.
// Outside Kubernetes it returns a non-nil client with Available=false.
func NewInCluster() *K8sClient {
	host := strings.TrimSpace(os.Getenv("KUBERNETES_SERVICE_HOST"))
	port := strings.TrimSpace(os.Getenv("KUBERNETES_SERVICE_PORT"))
	if host == "" || port == "" {
		return &K8sClient{available: false}
	}
	caPEM, err := os.ReadFile(saCAPath)
	if err != nil {
		return &K8sClient{available: false}
	}
	if _, err := os.Stat(saTokenPath); err != nil {
		return &K8sClient{available: false}
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return &K8sClient{available: false}
	}
	tr := &http.Transport{
		TLSClientConfig: &tls.Config{
			RootCAs:    pool,
			MinVersion: tls.VersionTLS12,
		},
	}
	return &K8sClient{
		baseURL:    fmt.Sprintf("https://%s:%s", host, port),
		tokenPath:  saTokenPath,
		httpClient: &http.Client{Transport: tr, Timeout: 10 * time.Second},
		available:  true,
	}
}

// NewClientForTest constructs a K8sClient targeting an httptest server.
func NewClientForTest(baseURL string, httpClient *http.Client) *K8sClient {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 5 * time.Second}
	}
	return &K8sClient{
		baseURL:    strings.TrimRight(baseURL, "/"),
		httpClient: httpClient,
		available:  true,
	}
}

func (c *K8sClient) get(ctx context.Context, path string) ([]byte, error) {
	if !c.available {
		return nil, fmt.Errorf("substrate: kubernetes in-cluster config not available")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return nil, err
	}
	if c.tokenPath != "" {
		tok, err := os.ReadFile(c.tokenPath)
		if err != nil {
			return nil, fmt.Errorf("substrate: read serviceaccount token: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(tok)))
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("k8s GET %s: status %d: %s", path, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return body, nil
}

// Overview returns WorkerPools, SandboxConfigs, and Credential Secret key references.
func (c *K8sClient) Overview(ctx context.Context) (ClusterOverview, error) {
	if !c.available {
		return ClusterOverview{Available: false}, nil
	}
	out := ClusterOverview{Available: true}
	var errs []string

	if pools, err := c.listWorkerPools(ctx); err != nil {
		errs = append(errs, err.Error())
	} else {
		out.WorkerPools = pools
	}
	if cfgs, err := c.listSandboxConfigs(ctx); err != nil {
		errs = append(errs, err.Error())
	} else {
		out.SandboxConfigs = cfgs
	}
	if creds, err := c.CredentialSecrets(ctx); err != nil {
		errs = append(errs, err.Error())
	} else {
		out.Credentials = creds
	}
	if len(errs) > 0 {
		out.Error = strings.Join(errs, "; ")
	}
	return out, nil
}

func (c *K8sClient) listWorkerPools(ctx context.Context) ([]WorkerPoolInfo, error) {
	raw, err := c.get(ctx, "/apis/ate.dev/v1/workerpools")
	if err != nil {
		return nil, err
	}
	var list struct {
		Items []struct {
			Metadata struct {
				Name      string `json:"name"`
				Namespace string `json:"namespace"`
			} `json:"metadata"`
			Spec struct {
				Replicas       int    `json:"replicas"`
				WorkerImage    string `json:"workerImage"`
				SandboxClasses []struct {
					Name      string `json:"name"`
					ConfigRef struct {
						Name string `json:"name"`
					} `json:"configRef"`
				} `json:"sandboxClasses"`
				Template struct {
					Resources struct {
						Requests map[string]string `json:"requests"`
						Limits   map[string]string `json:"limits"`
					} `json:"resources"`
				} `json:"template"`
			} `json:"spec"`
			Status struct {
				ReadyReplicas int `json:"readyReplicas"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, fmt.Errorf("decode workerpools: %w", err)
	}
	out := make([]WorkerPoolInfo, 0, len(list.Items))
	for _, it := range list.Items {
		info := WorkerPoolInfo{
			Name:          it.Metadata.Name,
			Namespace:     it.Metadata.Namespace,
			WorkerImage:   it.Spec.WorkerImage,
			CPURequest:    it.Spec.Template.Resources.Requests["cpu"],
			CPULimit:      it.Spec.Template.Resources.Limits["cpu"],
			MemoryRequest: it.Spec.Template.Resources.Requests["memory"],
			MemoryLimit:   it.Spec.Template.Resources.Limits["memory"],
			Replicas:      it.Spec.Replicas,
			ReadyReplicas: it.Status.ReadyReplicas,
			Ready:         it.Status.ReadyReplicas >= it.Spec.Replicas && it.Spec.Replicas > 0,
		}
		if len(it.Spec.SandboxClasses) > 0 {
			info.SandboxClass = it.Spec.SandboxClasses[0].Name
			info.ConfigRef = it.Spec.SandboxClasses[0].ConfigRef.Name
		}
		out = append(out, info)
	}
	return out, nil
}

func (c *K8sClient) listSandboxConfigs(ctx context.Context) ([]SandboxConfigInfo, error) {
	raw, err := c.get(ctx, "/apis/ate.dev/v1/sandboxconfigs")
	if err != nil {
		return nil, err
	}
	var list struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Spec struct {
				SandboxClass   string `json:"sandboxClass"`
				DefaultVersion string `json:"defaultVersion"`
				Versions       []struct {
					Name  string `json:"name"`
					State string `json:"state"`
				} `json:"versions"`
			} `json:"spec"`
		} `json:"items"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, fmt.Errorf("decode sandboxconfigs: %w", err)
	}
	out := make([]SandboxConfigInfo, 0, len(list.Items))
	for _, it := range list.Items {
		vers := make([]string, 0, len(it.Spec.Versions))
		for _, v := range it.Spec.Versions {
			vers = append(vers, v.Name)
		}
		out = append(out, SandboxConfigInfo{
			Name:           it.Metadata.Name,
			SandboxClass:   it.Spec.SandboxClass,
			DefaultVersion: it.Spec.DefaultVersion,
			Versions:       vers,
		})
	}
	return out, nil
}

// CredentialSecrets lists ax.io/credential=true Secrets in ax-system (names and key names ONLY).
func (c *K8sClient) CredentialSecrets(ctx context.Context) ([]CredentialSecretRef, error) {
	if !c.available {
		return nil, nil
	}
	raw, err := c.get(ctx, "/api/v1/namespaces/ax-system/secrets?labelSelector=ax.io%2Fcredential%3Dtrue")
	if err != nil {
		return nil, err
	}
	return ParseCredentialSecretsList(raw)
}

// ParseCredentialSecretsList extracts only Secret metadata and sorted key names, discarding values.
func ParseCredentialSecretsList(raw []byte) ([]CredentialSecretRef, error) {
	var list struct {
		Items []struct {
			Metadata struct {
				Name      string `json:"name"`
				Namespace string `json:"namespace"`
			} `json:"metadata"`
			Data map[string]json.RawMessage `json:"data"`
		} `json:"items"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, fmt.Errorf("decode credential secrets: %w", err)
	}
	out := make([]CredentialSecretRef, 0, len(list.Items))
	for _, it := range list.Items {
		keys := make([]string, 0, len(it.Data))
		for k := range it.Data {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		uris := make([]string, 0, len(keys))
		for _, k := range keys {
			uris = append(uris, fmt.Sprintf("ate-secret://k8s.io/default/%s/%s/%s", it.Metadata.Namespace, it.Metadata.Name, k))
		}
		out = append(out, CredentialSecretRef{
			Name:      it.Metadata.Name,
			Namespace: it.Metadata.Namespace,
			Keys:      keys,
			URIs:      uris,
		})
	}
	return out, nil
}

// EgressAudit reads recent Envoy access logs from the running atenet-egress pod.
func (c *K8sClient) EgressAudit(ctx context.Context, atespace, actor string, limit int) ([]EgressEvent, error) {
	if !c.available {
		return nil, nil
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	podsRaw, err := c.get(ctx, "/api/v1/namespaces/ate-system/pods")
	if err != nil {
		return nil, err
	}
	var podList struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Status struct {
				Phase string `json:"phase"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal(podsRaw, &podList); err != nil {
		return nil, err
	}
	podName := ""
	for _, p := range podList.Items {
		if strings.HasPrefix(p.Metadata.Name, "atenet-egress-") && p.Status.Phase == "Running" {
			podName = p.Metadata.Name
			break
		}
	}
	if podName == "" {
		return nil, nil
	}
	logRaw, err := c.get(ctx, fmt.Sprintf("/api/v1/namespaces/ate-system/pods/%s/log?container=envoy&tailLines=300", podName))
	if err != nil {
		return nil, err
	}
	return ParseEnvoyLogs(string(logRaw), atespace, actor, limit), nil
}

func parseSPIFFE(spiffe string) (atespace, actor string) {
	const prefix = "spiffe://substrate-actor.local/worker-for-actor/"
	if !strings.HasPrefix(spiffe, prefix) {
		return "", ""
	}
	rest := strings.TrimPrefix(spiffe, prefix)
	parts := strings.SplitN(rest, "/", 2)
	if len(parts) == 2 {
		return parts[0], parts[1]
	}
	return "", ""
}

// ParseEnvoyLogs parses both `[egress] ...` CONNECT lines and JSON MITM/cleartext lines,
// returning newest-first up to limit.
func ParseEnvoyLogs(raw, filterAtespace, filterActor string, limit int) []EgressEvent {
	var events []EgressEvent
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var ev EgressEvent
		var parsed bool
		if strings.HasPrefix(line, "{") {
			var doc struct {
				Leg        string `json:"leg"`
				Time       string `json:"time"`
				Actor      string `json:"actor"`
				SNI        string `json:"sni"`
				Authority  string `json:"authority"`
				Method     string `json:"method"`
				Path       string `json:"path"`
				Protocol   string `json:"protocol"`
				Status     any    `json:"status"`
				Flags      string `json:"flags"`
				DurationMS any    `json:"duration_ms"`
				BytesSent  any    `json:"bytes_sent"`
				BytesRcvd  any    `json:"bytes_rcvd"`
			}
			if err := json.Unmarshal([]byte(line), &doc); err == nil && doc.Leg != "" {
				parsed = true
				ate, act := parseSPIFFE(doc.Actor)
				ev = EgressEvent{
					Time:       doc.Time,
					Leg:        doc.Leg,
					Actor:      act,
					Atespace:   ate,
					SPIFFEID:   doc.Actor,
					SNI:        doc.SNI,
					Authority:  doc.Authority,
					Method:     doc.Method,
					Path:       doc.Path,
					Protocol:   doc.Protocol,
					Flags:      doc.Flags,
					Status:     anyToString(doc.Status),
					DurationMS: anyToInt64(doc.DurationMS),
					BytesSent:  anyToInt64(doc.BytesSent),
					BytesRcvd:  anyToInt64(doc.BytesRcvd),
				}
			}
		} else if strings.HasPrefix(line, "[egress] ") {
			parsed = true
			ev = EgressEvent{Leg: "connect"}
			for _, tok := range strings.Fields(strings.TrimPrefix(line, "[egress] ")) {
				k, v, ok := strings.Cut(tok, "=")
				if !ok {
					continue
				}
				switch k {
				case "authority":
					ev.Authority = v
				case "peer_san":
					ev.SPIFFEID = v
					ev.Atespace, ev.Actor = parseSPIFFE(v)
				case "protocol":
					ev.Protocol = v
				case "code":
					ev.Status = v
				case "flags":
					ev.Flags = v
				case "up_bytes":
					ev.BytesSent, _ = strconv.ParseInt(v, 10, 64)
				case "down_bytes":
					ev.BytesRcvd, _ = strconv.ParseInt(v, 10, 64)
				}
			}
		}
		if !parsed {
			continue
		}
		ev.Allowed = ev.Status != "403" && ev.Flags != "NR" && !strings.Contains(ev.Flags, "NR")
		if filterAtespace != "" && ev.Atespace != filterAtespace {
			continue
		}
		if filterActor != "" && ev.Actor != filterActor {
			continue
		}
		events = append(events, ev)
	}
	slices.Reverse(events)
	if limit > 0 && len(events) > limit {
		events = events[:limit]
	}
	return events
}

func anyToString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case float64:
		return strconv.FormatInt(int64(x), 10)
	default:
		return ""
	}
}

func anyToInt64(v any) int64 {
	switch x := v.(type) {
	case float64:
		return int64(x)
	case string:
		n, _ := strconv.ParseInt(x, 10, 64)
		return n
	default:
		return 0
	}
}
