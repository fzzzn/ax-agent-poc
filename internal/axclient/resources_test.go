package axclient

import "testing"

func TestParseWorkspaceGatewayModelTaskYAML(t *testing.T) {
	wsYAML := `apiVersion: ax.io/v1alpha1
kind: Workspace
metadata:
  name: omp-9router
  atespace: default
  uid: ws-uid-1
spec:
  profile:
    image: ghcr.io/google/ax/ax-runner:latest
    resources:
      limits:
        cpu: "1"
        memory: 2Gi
  setup:
    commands:
      - echo hi
    gateway:
      name: nine-router
  gitRepos:
    - url: https://github.com/example/repo
      path: repo
      ref: main
  mcpServers:
    - name: fs
      command: npx
      args: ["-y", "mcp-fs"]
status:
  phase: Ready
  conditions:
    - type: SnapshotReady
      status: "True"
      reason: SnapshotReady
      message: Snapshot tag ws-abc-r1 ready
`
	ws, err := ParseWorkspaceYAML(wsYAML)
	if err != nil {
		t.Fatalf("ParseWorkspaceYAML: %v", err)
	}
	if ws.Name != "omp-9router" || ws.Phase != "Ready" || ws.SnapshotTag != "ws-abc-r1" || ws.SetupGateway != "nine-router" {
		t.Fatalf("unexpected ws: %+v", ws)
	}
	if len(ws.GitRepos) != 1 || len(ws.MCPServers) != 1 {
		t.Fatalf("expected gitRepos and mcpServers, got %+v", ws)
	}

	gwYAML := `apiVersion: ax.io/v1alpha1
kind: Gateway
metadata:
  name: nine-router
  atespace: default
spec:
  egress:
    - https:
        hostnames:
          - ai-api.local.my.id
        effects:
          replaceHeaders:
            - header: authorization
              prefix: "Bearer "
              credentialUri: ate-secret://k8s.io/default/ax-system/nine-router-creds/OPENAI_API_KEY
`
	gw, err := ParseGatewayYAML(gwYAML)
	if err != nil {
		t.Fatalf("ParseGatewayYAML: %v", err)
	}
	if gw.Name != "nine-router" || len(gw.Egress) != 1 || len(gw.Egress[0].ReplaceHeaders) != 1 {
		t.Fatalf("unexpected gw: %+v", gw)
	}

	mYAML := `apiVersion: ax.io/v1alpha1
kind: Model
metadata:
  name: nine-router
  atespace: default
spec:
  provider: openai
  model: deepseek-v4.1-flash-1017
  secretKey:
    name: nine-router-creds
    key: OPENAI_API_KEY
`
	m, err := ParseModelYAML(mYAML)
	if err != nil {
		t.Fatalf("ParseModelYAML: %v", err)
	}
	if m.Provider != "openai" || m.SecretName != "nine-router-creds" || m.SecretKey != "OPENAI_API_KEY" {
		t.Fatalf("unexpected model: %+v", m)
	}

	taskYAML := `apiVersion: ax.io/v1alpha1
kind: Task
metadata:
  name: th-123
  atespace: default
spec:
  workspace:
    name: omp-9router
  gateway:
    name: nine-router
status:
  actor: th-123
  actorUid: act-uid
  ateTemplate:
    name: tpl-1
    atespace: default
  conditions:
    - type: WorkspaceReady
      status: "True"
      message: Workspace seeded from snapshot tag ws-abc-r1
    - type: Ready
      status: "True"
      reason: TaskRunning
`
	td, err := ParseTaskYAML(taskYAML)
	if err != nil {
		t.Fatalf("ParseTaskYAML: %v", err)
	}
	wantSPIFFE := "spiffe://substrate-actor.local/worker-for-actor/default/th-123"
	if td.SPIFFEID != wantSPIFFE || td.SnapshotTag != "ws-abc-r1" || td.State != "TaskRunning" {
		t.Fatalf("unexpected task detail: %+v", td)
	}
}

func TestBuildManifestsValidation(t *testing.T) {
	if _, err := BuildWorkspaceManifest(AXWorkspace{Name: "Bad_Name"}, "img"); err == nil {
		t.Fatal("expected invalid workspace name error")
	}
	ws, err := BuildWorkspaceManifest(AXWorkspace{Name: "dev-ws", SetupGateway: "gw-1"}, "img:1")
	if err != nil || ws["kind"] != "Workspace" {
		t.Fatalf("BuildWorkspaceManifest = %+v, %v", ws, err)
	}
	if _, err := BuildGatewayManifest(AXGateway{Name: "gw-1"}); err == nil {
		t.Fatal("expected empty egress error")
	}
	gw, err := BuildGatewayManifest(AXGateway{
		Name:   "gw-1",
		Egress: []AXEgressRule{{Hostnames: []string{"api.github.com"}}},
	})
	if err != nil || gw["kind"] != "Gateway" {
		t.Fatalf("BuildGatewayManifest = %+v, %v", gw, err)
	}
	m, err := BuildModelManifest(AXModel{Name: "m-1", Provider: "openai", Model: "gpt-4.1"})
	if err != nil || m["kind"] != "Model" {
		t.Fatalf("BuildModelManifest = %+v, %v", m, err)
	}
}
