/* AgentForge kagent Control Plane — Declarative Agents, AX Workspaces/Gateways/Models, and Substrate Observability */
(() => {
  'use strict';

  const $ = (sel, root = document) => root.querySelector(sel);
  const $$ = (sel, root = document) => Array.from(root.querySelectorAll(sel));
  const af = () => window.AF;
  const wsApi = () => window.AFWorkspace;

  const pState = {
    agents: [],
    workspaces: [],
    gateways: [],
    models: [],
    tasks: [],
    overview: null,
    egress: [],
    infraTab: 'substrate',
    egressActorFilter: '',
  };

  function canMutateAX() {
    const u = af() && af().state && af().state.user;
    if (!u) return false;
    return u.role === 'admin' || (u.atespace && u.atespace !== 'default');
  }

  function isAdmin() {
    const u = af() && af().state && af().state.user;
    return !!(u && u.role === 'admin');
  }

  function openYAMLModal(title, rawYAML) {
    $('#yaml-modal-title').textContent = title || 'Resource YAML';
    $('#yaml-modal-pre').textContent = rawYAML || '# No YAML available';
    $('#yaml-modal').hidden = false;
    document.body.classList.add('modal-open');
  }

  function closeYAMLModal() {
    $('#yaml-modal').hidden = true;
    if ($('#account-modal').hidden && $('#agent-modal').hidden) {
      document.body.classList.remove('modal-open');
    }
  }

  /* ---------- Agents View ---------- */
  async function loadAgents() {
    const grid = $('#agents-grid');
    if (!grid) return;
    grid.replaceChildren(af().h('p', { class: 'ws-muted-small', text: 'Loading agents…' }));
    try {
      const list = await af().api('/api/agents');
      pState.agents = Array.isArray(list) ? list : [];
      if (wsApi() && wsApi().setAgents) wsApi().setAgents(pState.agents);
      renderAgents();
    } catch (err) {
      grid.replaceChildren(af().h('p', { class: 'form-error', text: err.message }));
    }
  }

  function renderAgents() {
    const grid = $('#agents-grid');
    if (!grid) return;
    if (!pState.agents.length) {
      grid.replaceChildren(af().h('p', { class: 'ws-muted-small', text: 'No agents configured yet. Click + New Agent to create one.' }));
      return;
    }
    grid.replaceChildren(...pState.agents.map((ag) => {
      const canEdit = !ag.isSystem || isAdmin();
      const modeLabel = ag.engine === 'omp' ? 'AX Zero-Secret' : 'Builtin';
      return af().h('article', { class: 'agent-card' },
        af().h('div', { class: 'agent-card-head' },
          af().h('h3', { class: 'agent-card-title', text: ag.name }),
          af().h('div', { class: 'agent-card-badges' },
            af().h('span', { class: 'badge-pill', text: ag.isSystem ? 'system' : 'custom' }),
            af().h('span', { class: 'pill', 'data-status': ag.engine === 'omp' ? 'completed' : 'running', text: modeLabel }))),
        af().h('p', { class: 'agent-card-desc', text: ag.description || 'No description.' }),
        af().h('div', { class: 'agent-meta-list' },
          af().h('div', { class: 'agent-meta-item' },
            af().h('span', {}, 'Workspace'),
            af().h('code', { text: ag.axWorkspace || 'default' })),
          af().h('div', { class: 'agent-meta-item' },
            af().h('span', {}, 'Gateway'),
            af().h('code', { text: ag.axGateway || 'default' })),
          af().h('div', { class: 'agent-meta-item' },
            af().h('span', {}, 'Model'),
            af().h('code', { text: ag.model || (ag.engine === 'omp' ? 'workspace models.yml' : 'default') })),
          af().h('div', { class: 'agent-meta-item' },
            af().h('span', {}, 'gVisor Quota'),
            af().h('code', { text: `${ag.cpuLimit || '1'} CPU · ${ag.memoryLimit || '2Gi'}` }))),
        af().h('div', { class: 'agent-tools-row' },
          ...(ag.tools || []).map((t) => af().h('span', { class: 'tool-tag', text: t }))),
        af().h('div', { class: 'agent-card-actions' },
          af().h('button', {
            type: 'button',
            class: 'btn primary small',
            on: { click: () => launchAgentSession(ag) },
          }, 'Launch Session'),
          af().h('button', {
            type: 'button',
            class: 'btn ghost small',
            on: { click: () => openAgentModal(ag, true) },
          }, 'Clone'),
          canEdit ? af().h('button', {
            type: 'button',
            class: 'btn ghost small',
            on: { click: () => openAgentModal(ag, false) },
          }, 'Edit') : null,
          canEdit ? af().h('button', {
            type: 'button',
            class: 'btn ghost small danger-text',
            on: { click: () => deleteAgent(ag) },
          }, 'Delete') : null));
    }));
  }

  async function launchAgentSession(ag) {
    try {
      const created = await af().api('/api/threads', {
        method: 'POST',
        body: JSON.stringify({
          agentId: ag.id,
          title: ag.name,
        }),
      });
      if (af().setConsoleMode) af().setConsoleMode('workspace');
      if (wsApi()) {
        await wsApi().loadThreads();
        await wsApi().selectThread(created.id);
      }
      af().showToast(`Started session with ${ag.name}.`, 'success');
    } catch (err) {
      af().showToast(err.message, 'error');
    }
  }

  async function deleteAgent(ag) {
    if (!window.confirm(`Delete agent "${ag.name}"?`)) return;
    try {
      await af().api(`/api/agents/${encodeURIComponent(ag.id)}`, { method: 'DELETE' });
      af().showToast('Agent deleted.', 'success');
      await loadAgents();
    } catch (err) {
      af().showToast(err.message, 'error');
    }
  }

  async function openAgentModal(agent = null, isClone = false) {
    // Populate model, workspace, and gateway dropdowns.
    const modelSel = $('#agent-model');
    const models = (wsApi() && wsApi().getModels) ? wsApi().getModels() : [];
    modelSel.replaceChildren(af().h('option', { value: '' }, '(Use default model)'));
    for (const m of models) {
      modelSel.append(af().h('option', { value: m.id }, `${m.providerName} · ${m.name}`));
    }

    if (!pState.workspaces.length) {
      try { pState.workspaces = await af().api('/api/ax/workspaces'); } catch (_) { /* ignore */ }
    }
    if (!pState.gateways.length) {
      try { pState.gateways = await af().api('/api/ax/gateways'); } catch (_) { /* ignore */ }
    }
    const wsSel = $('#agent-workspace');
    wsSel.replaceChildren(af().h('option', { value: '' }, '(Default workspace)'));
    for (const w of pState.workspaces) {
      wsSel.append(af().h('option', { value: w.name }, w.name));
    }
    const gwSel = $('#agent-gateway');
    gwSel.replaceChildren(af().h('option', { value: '' }, '(Default gateway)'));
    for (const g of pState.gateways) {
      gwSel.append(af().h('option', { value: g.name }, g.name));
    }

    const editing = agent && !isClone;
    $('#agent-modal-title').textContent = editing ? `Edit ${agent.name}` : isClone ? `Clone ${agent.name}` : 'New Agent';
    $('#agent-edit-id').value = editing ? agent.id : '';
    $('#agent-name').value = agent ? (isClone ? `${agent.name} Copy` : agent.name) : '';
    $('#agent-engine').value = agent ? (agent.engine || 'builtin') : 'builtin';
    $('#agent-model').value = agent ? (agent.model || '') : '';
    $('#agent-workspace').value = agent ? (agent.axWorkspace || '') : '';
    $('#agent-gateway').value = agent ? (agent.axGateway || '') : '';
    $('#agent-cpu').value = agent ? (agent.cpuLimit || '1') : '1';
    $('#agent-mem').value = agent ? (agent.memoryLimit || '2Gi') : '2Gi';
    $('#agent-desc').value = agent ? (agent.description || '') : '';
    $('#agent-prompt').value = agent ? (agent.systemPrompt || '') : '';

    const toolSet = new Set(agent && Array.isArray(agent.tools) ? agent.tools : ['bash', 'read_file', 'write_file', 'edit_file', 'list_files', 'grep']);
    $$('#agent-tools-grid input[type="checkbox"]').forEach((cb) => {
      cb.checked = toolSet.has(cb.value);
    });

    $('#agent-modal').hidden = false;
    document.body.classList.add('modal-open');
  }

  function closeAgentModal() {
    $('#agent-modal').hidden = true;
    if ($('#account-modal').hidden && $('#yaml-modal').hidden) {
      document.body.classList.remove('modal-open');
    }
  }

  async function saveAgentForm(ev) {
    ev.preventDefault();
    const editId = $('#agent-edit-id').value.trim();
    const tools = $$('#agent-tools-grid input[type="checkbox"]:checked').map((cb) => cb.value);
    const payload = {
      name: $('#agent-name').value.trim(),
      engine: $('#agent-engine').value,
      model: $('#agent-model').value,
      axWorkspace: $('#agent-workspace').value,
      axGateway: $('#agent-gateway').value,
      cpuLimit: $('#agent-cpu').value.trim() || '1',
      memoryLimit: $('#agent-mem').value.trim() || '2Gi',
      description: $('#agent-desc').value.trim(),
      systemPrompt: $('#agent-prompt').value.trim(),
      tools,
    };
    $('#agent-save-btn').disabled = true;
    try {
      if (editId) {
        await af().api(`/api/agents/${encodeURIComponent(editId)}`, { method: 'PATCH', body: JSON.stringify(payload) });
        af().showToast('Agent updated.', 'success');
      } else {
        await af().api('/api/agents', { method: 'POST', body: JSON.stringify(payload) });
        af().showToast('Agent created.', 'success');
      }
      closeAgentModal();
      await loadAgents();
    } catch (err) {
      af().showToast(err.message, 'error');
    } finally {
      $('#agent-save-btn').disabled = false;
    }
  }

  /* ---------- Infrastructure View ---------- */
  function switchInfraTab(tab) {
    pState.infraTab = tab;
    const tabs = ['substrate', 'workspaces', 'gateways', 'models', 'egress'];
    for (const t of tabs) {
      $(`#infra-tab-${t}`).setAttribute('aria-selected', t === tab ? 'true' : 'false');
      $(`#infra-pane-${t}`).hidden = t !== tab;
    }
    refreshInfraTab();
  }

  async function refreshInfraTab() {
    const t = pState.infraTab;
    if (t === 'substrate') await loadInfraSubstrate();
    else if (t === 'workspaces') await loadInfraWorkspaces();
    else if (t === 'gateways') await loadInfraGateways();
    else if (t === 'models') await loadInfraModels();
    else if (t === 'egress') await loadInfraEgress();
  }

  async function loadInfraSubstrate() {
    const pane = $('#infra-pane-substrate');
    pane.replaceChildren(af().h('p', { class: 'ws-muted-small', text: 'Querying Agent Substrate & AX Tasks…' }));
    try {
      const [ov, tasks] = await Promise.all([
        af().api('/api/substrate/overview'),
        af().api('/api/ax/tasks').catch(() => []),
      ]);
      pState.overview = ov;
      pState.tasks = Array.isArray(tasks) ? tasks : [];

      const parts = [];
      if (!ov.available) {
        parts.push(af().h('div', { class: 'ws-banner-warn', text: 'In-cluster Kubernetes telemetry unavailable (running outside cluster).' }));
      } else if (ov.error) {
        parts.push(af().h('div', { class: 'ws-banner-warn', text: `Partial telemetry warning: ${ov.error}` }));
      }

      const pools = Array.isArray(ov.workerPools) ? ov.workerPools : [];
      parts.push(af().h('div', {},
        af().h('div', { class: 'infra-section-title', text: 'gVisor WorkerPools (ate.dev/v1)' }),
        pools.length ? af().h('div', { class: 'infra-cards' }, ...pools.map((p) => af().h('div', { class: 'infra-card' },
          af().h('div', { class: 'infra-card-head' },
            af().h('strong', { text: `${p.namespace}/${p.name}` }),
            af().h('span', { class: 'pill', 'data-status': p.ready ? 'completed' : 'queued', text: `${p.readyReplicas}/${p.replicas} ready` })),
          af().h('dl', { class: 'infra-kv' },
            af().h('dt', {}, 'Sandbox'), af().h('dd', { text: `${p.sandboxClass || 'gvisor'} (${p.configRef || 'default'})` }),
            af().h('dt', {}, 'Resources'), af().h('dd', { text: `${p.cpuRequest || '?'}..${p.cpuLimit || '?'} CPU · ${p.memoryRequest || '?'}..${p.memoryLimit || '?'}` }),
            af().h('dt', {}, 'Worker Image'), af().h('dd', { text: p.workerImage || '—' }))))) : af().h('p', { class: 'ws-muted-small', text: 'No WorkerPools reported.' })));

      const cfgs = Array.isArray(ov.sandboxConfigs) ? ov.sandboxConfigs : [];
      parts.push(af().h('div', {},
        af().h('div', { class: 'infra-section-title', text: 'SandboxConfigs (runsc)' }),
        cfgs.length ? af().h('div', { class: 'infra-cards' }, ...cfgs.map((c) => af().h('div', { class: 'infra-card' },
          af().h('div', { class: 'infra-card-head' },
            af().h('strong', { text: c.name }),
            af().h('span', { class: 'badge-pill', text: c.sandboxClass })),
          af().h('dl', { class: 'infra-kv' },
            af().h('dt', {}, 'Default'), af().h('dd', { text: c.defaultVersion || '—' }),
            af().h('dt', {}, 'Versions'), af().h('dd', { text: (c.versions || []).join(', ') || '—' }))))) : af().h('p', { class: 'ws-muted-small', text: 'No SandboxConfigs reported.' })));

      parts.push(af().h('div', {},
        af().h('div', { class: 'infra-section-title', text: 'Active & Suspended AX Tasks (gVisor Actors)' }),
        pState.tasks.length ? af().h('div', { class: 'admin-table-wrap' },
          af().h('table', { class: 'admin-table' },
            af().h('thead', {}, af().h('tr', {},
              af().h('th', {}, 'Task / Actor'), af().h('th', {}, 'Atespace'), af().h('th', {}, 'State'), af().h('th', {}, 'Age'), af().h('th', {}, 'Inspect'))),
            af().h('tbody', {}, ...pState.tasks.map((t) => af().h('tr', {},
              af().h('td', {}, af().h('code', { text: t.name })),
              af().h('td', { text: t.atespace }),
              af().h('td', {}, af().h('span', { class: 'pill', 'data-status': String(t.state).toLowerCase() === 'running' ? 'completed' : 'queued', text: t.state || '—' })),
              af().h('td', { text: t.age || '—' }),
              af().h('td', {}, af().h('button', {
                type: 'button',
                class: 'btn ghost small',
                on: {
                  click: async () => {
                    try {
                      const d = await af().api(`/api/ax/tasks/${encodeURIComponent(t.name)}`);
                      openYAMLModal(`Task ${t.name}`, d.rawYaml);
                    } catch (err) {
                      af().showToast(err.message, 'error');
                    }
                  },
                },
              }, 'YAML'))))))) : af().h('p', { class: 'ws-muted-small', text: 'No AX Tasks found.' })));

      pane.replaceChildren(...parts);
    } catch (err) {
      pane.replaceChildren(af().h('p', { class: 'form-error', text: err.message }));
    }
  }

  async function loadInfraWorkspaces() {
    const pane = $('#infra-pane-workspaces');
    pane.replaceChildren(af().h('p', { class: 'ws-muted-small', text: 'Loading AX Workspaces…' }));
    try {
      const [wss, gws] = await Promise.all([
        af().api('/api/ax/workspaces'),
        af().api('/api/ax/gateways').catch(() => []),
      ]);
      pState.workspaces = Array.isArray(wss) ? wss : [];
      pState.gateways = Array.isArray(gws) ? gws : [];

      const parts = [];
      if (canMutateAX()) {
        const nameIn = af().h('input', { type: 'text', placeholder: 'Workspace name (e.g. node-app)', required: true });
        const imgIn = af().h('input', { type: 'text', placeholder: 'Runner image (blank = default)' });
        const cpuIn = af().h('input', { type: 'text', value: '1', placeholder: 'CPU limit' });
        const memIn = af().h('input', { type: 'text', value: '2Gi', placeholder: 'Memory limit' });
        const gwSel = af().h('select', {},
          af().h('option', { value: '' }, '(No setup gateway)'),
          ...pState.gateways.map((g) => af().h('option', { value: g.name }, `Setup GW: ${g.name}`)));
        const cmdIn = af().h('input', { type: 'text', placeholder: 'Setup command (optional)' });
        const gitIn = af().h('input', { type: 'text', placeholder: 'Git repo URL (optional)' });

        parts.push(af().h('form', {
          class: 'infra-form-card',
          on: {
            submit: async (ev) => {
              ev.preventDefault();
              try {
                await af().api('/api/ax/workspaces', {
                  method: 'POST',
                  body: JSON.stringify({
                    name: nameIn.value.trim(),
                    image: imgIn.value.trim(),
                    cpuLimit: cpuIn.value.trim() || '1',
                    memoryLimit: memIn.value.trim() || '2Gi',
                    setupGateway: gwSel.value,
                    setupCommands: cmdIn.value.trim() ? [cmdIn.value.trim()] : [],
                    gitRepos: gitIn.value.trim() ? [{ url: gitIn.value.trim() }] : [],
                  }),
                });
                af().showToast('AX Workspace applied.', 'success');
                await loadInfraWorkspaces();
              } catch (err) {
                af().showToast(err.message, 'error');
              }
            },
          },
        },
        af().h('div', { class: 'infra-section-title', text: '+ Create / Update AX Workspace' }),
        af().h('div', { class: 'infra-form-grid' }, nameIn, imgIn, cpuIn, memIn, gwSel, cmdIn, gitIn),
        af().h('div', {}, af().h('button', { type: 'submit', class: 'btn primary small' }, 'Apply Workspace'))));
      }

      parts.push(af().h('div', { class: 'infra-cards' }, ...pState.workspaces.map((w) => af().h('div', { class: 'infra-card' },
        af().h('div', { class: 'infra-card-head' },
          af().h('strong', { text: w.name }),
          af().h('span', { class: 'pill', 'data-status': String(w.phase).toLowerCase() === 'ready' ? 'completed' : 'queued', text: w.phase || 'unknown' })),
        af().h('dl', { class: 'infra-kv' },
          af().h('dt', {}, 'Snapshot'), af().h('dd', { text: w.snapshotTag || '—' }),
          af().h('dt', {}, 'Setup GW'), af().h('dd', { text: w.setupGateway || '—' }),
          af().h('dt', {}, 'Limits'), af().h('dd', { text: `${w.cpuLimit || '1'} CPU · ${w.memoryLimit || '2Gi'}` }),
          af().h('dt', {}, 'Git / MCP'), af().h('dd', { text: `${(w.gitRepos || []).length} repos · ${(w.mcpServers || []).length} MCP` })),
        af().h('div', { class: 'agent-card-actions' },
          af().h('button', { type: 'button', class: 'btn ghost small', on: { click: () => openYAMLModal(`Workspace ${w.name}`, w.rawYaml) } }, 'View YAML'),
          canMutateAX() ? af().h('button', {
            type: 'button',
            class: 'btn ghost small danger-text',
            on: {
              click: async () => {
                if (!window.confirm(`Delete AX Workspace "${w.name}"?`)) return;
                try {
                  await af().api(`/api/ax/workspaces/${encodeURIComponent(w.name)}`, { method: 'DELETE' });
                  af().showToast('Workspace deleted.', 'success');
                  await loadInfraWorkspaces();
                } catch (err) {
                  af().showToast(err.message, 'error');
                }
              },
            },
          }, 'Delete') : null)))));

      pane.replaceChildren(...parts);
    } catch (err) {
      pane.replaceChildren(af().h('p', { class: 'form-error', text: err.message }));
    }
  }

  async function loadInfraGateways() {
    const pane = $('#infra-pane-gateways');
    pane.replaceChildren(af().h('p', { class: 'ws-muted-small', text: 'Loading AX Gateways…' }));
    try {
      const [gws, ov] = await Promise.all([
        af().api('/api/ax/gateways'),
        af().api('/api/substrate/overview').catch(() => ({ credentials: [] })),
      ]);
      pState.gateways = Array.isArray(gws) ? gws : [];
      const creds = Array.isArray(ov.credentials) ? ov.credentials : [];
      const allURIs = creds.flatMap((c) => c.uris || []);

      const parts = [];
      if (canMutateAX()) {
        const nameIn = af().h('input', { type: 'text', placeholder: 'Gateway name (e.g. github-egress)', required: true });
        const hostsIn = af().h('input', { type: 'text', placeholder: 'Hostnames (comma-separated, e.g. api.github.com,github.com)', required: true });
        const hdrIn = af().h('input', { type: 'text', placeholder: 'Inject header (optional, e.g. authorization)' });
        const pfxIn = af().h('input', { type: 'text', value: 'Bearer ', placeholder: 'Header prefix (e.g. Bearer )' });
        const uriSel = af().h('select', {},
          af().h('option', { value: '' }, '(No credential injection)'),
          ...allURIs.map((u) => af().h('option', { value: u }, u)));

        parts.push(af().h('form', {
          class: 'infra-form-card',
          on: {
            submit: async (ev) => {
              ev.preventDefault();
              const hostnames = hostsIn.value.split(',').map((s) => s.trim()).filter(Boolean);
              const rule = { hostnames };
              if (hdrIn.value.trim() && uriSel.value) {
                rule.replaceHeaders = [{
                  header: hdrIn.value.trim(),
                  prefix: pfxIn.value,
                  credentialUri: uriSel.value,
                }];
              }
              try {
                await af().api('/api/ax/gateways', {
                  method: 'POST',
                  body: JSON.stringify({ name: nameIn.value.trim(), egress: [rule] }),
                });
                af().showToast('AX Gateway applied.', 'success');
                await loadInfraGateways();
              } catch (err) {
                af().showToast(err.message, 'error');
              }
            },
          },
        },
        af().h('div', { class: 'infra-section-title', text: '+ Create / Update Zero-Trust AX Gateway' }),
        af().h('div', { class: 'infra-form-grid' }, nameIn, hostsIn, hdrIn, pfxIn, uriSel),
        af().h('div', {}, af().h('button', { type: 'submit', class: 'btn primary small' }, 'Apply Gateway'))));
      }

      parts.push(af().h('div', { class: 'infra-cards' }, ...pState.gateways.map((g) => af().h('div', { class: 'infra-card' },
        af().h('div', { class: 'infra-card-head' },
          af().h('strong', { text: g.name }),
          af().h('span', { class: 'badge-pill', text: `${(g.egress || []).length} rules` })),
        af().h('div', { class: 'rt-egress-list' }, ...(g.egress || []).map((r) => {
          const rh = (r.replaceHeaders || [])[0];
          return af().h('div', { class: 'rt-egress-row' },
            af().h('span', { class: 'rt-egress-host', text: (r.hostnames || []).join(', ') }),
            rh ? af().h('span', { class: 'cred-inject-badge', title: rh.credentialUri, text: `${rh.header} ← ate-secret://` }) : af().h('span', { class: 'tool-tag', text: 'HTTPS allow' }));
        })),
        af().h('div', { class: 'agent-card-actions' },
          af().h('button', { type: 'button', class: 'btn ghost small', on: { click: () => openYAMLModal(`Gateway ${g.name}`, g.rawYaml) } }, 'View YAML'),
          canMutateAX() ? af().h('button', {
            type: 'button',
            class: 'btn ghost small danger-text',
            on: {
              click: async () => {
                if (!window.confirm(`Delete AX Gateway "${g.name}"?`)) return;
                try {
                  await af().api(`/api/ax/gateways/${encodeURIComponent(g.name)}`, { method: 'DELETE' });
                  af().showToast('Gateway deleted.', 'success');
                  await loadInfraGateways();
                } catch (err) {
                  af().showToast(err.message, 'error');
                }
              },
            },
          }, 'Delete') : null)))));

      pane.replaceChildren(...parts);
    } catch (err) {
      pane.replaceChildren(af().h('p', { class: 'form-error', text: err.message }));
    }
  }

  async function loadInfraModels() {
    const pane = $('#infra-pane-models');
    pane.replaceChildren(af().h('p', { class: 'ws-muted-small', text: 'Loading AX Models…' }));
    try {
      const [models, ov] = await Promise.all([
        af().api('/api/ax/models'),
        af().api('/api/substrate/overview').catch(() => ({ credentials: [] })),
      ]);
      pState.models = Array.isArray(models) ? models : [];
      const creds = Array.isArray(ov.credentials) ? ov.credentials : [];
      const secretOpts = creds.flatMap((c) => (c.keys || []).map((k) => ({ name: c.name, key: k })));

      const parts = [];
      if (canMutateAX()) {
        const nameIn = af().h('input', { type: 'text', placeholder: 'Resource name (e.g. openai-flash)', required: true });
        const provSel = af().h('select', {},
          af().h('option', { value: 'openai' }, 'openai'),
          af().h('option', { value: 'anthropic' }, 'anthropic'));
        const modelIn = af().h('input', { type: 'text', placeholder: 'Model ID (e.g. deepseek-v4.1-flash-1017)', required: true });
        const secSel = af().h('select', {},
          af().h('option', { value: '' }, '(No k8s secretKey)'),
          ...secretOpts.map((s) => af().h('option', { value: `${s.name}::${s.key}` }, `${s.name} / ${s.key}`)));

        parts.push(af().h('form', {
          class: 'infra-form-card',
          on: {
            submit: async (ev) => {
              ev.preventDefault();
              const [secretName, secretKey] = secSel.value ? secSel.value.split('::') : ['', ''];
              try {
                await af().api('/api/ax/models', {
                  method: 'POST',
                  body: JSON.stringify({
                    name: nameIn.value.trim(),
                    provider: provSel.value,
                    model: modelIn.value.trim(),
                    secretName,
                    secretKey,
                  }),
                });
                af().showToast('AX Model applied.', 'success');
                await loadInfraModels();
              } catch (err) {
                af().showToast(err.message, 'error');
              }
            },
          },
        },
        af().h('div', { class: 'infra-section-title', text: '+ Create / Update AX Model' }),
        af().h('div', { class: 'infra-form-grid' }, nameIn, provSel, modelIn, secSel),
        af().h('div', {}, af().h('button', { type: 'submit', class: 'btn primary small' }, 'Apply Model'))));
      }

      parts.push(af().h('div', { class: 'infra-cards' }, ...pState.models.map((m) => af().h('div', { class: 'infra-card' },
        af().h('div', { class: 'infra-card-head' },
          af().h('strong', { text: m.name }),
          af().h('span', { class: 'badge-pill', text: m.provider })),
        af().h('dl', { class: 'infra-kv' },
          af().h('dt', {}, 'Model'), af().h('dd', { text: m.model }),
          af().h('dt', {}, 'Secret'), af().h('dd', { text: m.secretName ? `${m.secretName}/${m.secretKey}` : '—' })),
        af().h('div', { class: 'agent-card-actions' },
          af().h('button', { type: 'button', class: 'btn ghost small', on: { click: () => openYAMLModal(`Model ${m.name}`, m.rawYaml) } }, 'View YAML'),
          canMutateAX() ? af().h('button', {
            type: 'button',
            class: 'btn ghost small danger-text',
            on: {
              click: async () => {
                if (!window.confirm(`Delete AX Model "${m.name}"?`)) return;
                try {
                  await af().api(`/api/ax/models/${encodeURIComponent(m.name)}`, { method: 'DELETE' });
                  af().showToast('Model deleted.', 'success');
                  await loadInfraModels();
                } catch (err) {
                  af().showToast(err.message, 'error');
                }
              },
            },
          }, 'Delete') : null)))));

      pane.replaceChildren(...parts);
    } catch (err) {
      pane.replaceChildren(af().h('p', { class: 'form-error', text: err.message }));
    }
  }

  async function loadInfraEgress() {
    const pane = $('#infra-pane-egress');
    pane.replaceChildren(af().h('p', { class: 'ws-muted-small', text: 'Reading atenet-egress Envoy logs…' }));
    try {
      const q = pState.egressActorFilter.trim() ? `?actor=${encodeURIComponent(pState.egressActorFilter.trim())}&limit=80` : '?limit=80';
      const evs = await af().api(`/api/substrate/egress${q}`);
      pState.egress = Array.isArray(evs) ? evs : [];

      const filterIn = af().h('input', {
        type: 'search',
        value: pState.egressActorFilter,
        placeholder: 'Filter by actor/thread ID (e.g. th-...)',
      });
      const filterForm = af().h('form', {
        class: 'key-create-form',
        on: {
          submit: (ev) => {
            ev.preventDefault();
            pState.egressActorFilter = filterIn.value;
            loadInfraEgress();
          },
        },
      }, filterIn, af().h('button', { type: 'submit', class: 'btn ghost small' }, 'Filter'));

      const table = pState.egress.length
        ? af().h('div', { class: 'admin-table-wrap' },
          af().h('table', { class: 'admin-table' },
            af().h('thead', {}, af().h('tr', {},
              af().h('th', {}, 'Actor'), af().h('th', {}, 'Leg'), af().h('th', {}, 'Destination / SNI'),
              af().h('th', {}, 'Verdict'), af().h('th', {}, 'Bytes'))),
            af().h('tbody', {}, ...pState.egress.map((e) => af().h('tr', {},
              af().h('td', {}, af().h('code', { text: e.actor || '—' })),
              af().h('td', { text: e.leg || '—' }),
              af().h('td', {}, af().h('code', { text: `${e.sni || e.authority || '—'} ${e.path || ''}`.trim() })),
              af().h('td', {}, af().h('span', { class: `egress-pill ${e.allowed ? 'allow' : 'deny'}`, text: `${e.allowed ? 'ALLOW' : 'DENY'} ${e.status || e.flags || ''}`.trim() })),
              af().h('td', { text: `${e.bytesSent || 0}↑ / ${e.bytesRcvd || 0}↓` }))))) )
        : af().h('p', { class: 'ws-muted-small', text: 'No Envoy egress events captured yet.' });

      pane.replaceChildren(filterForm, table);
    } catch (err) {
      pane.replaceChildren(af().h('p', { class: 'form-error', text: err.message }));
    }
  }

  function bindPlatformEvents() {
    $('#agents-refresh-btn').addEventListener('click', loadAgents);
    $('#agent-new-btn').addEventListener('click', () => openAgentModal(null, false));
    $('#agent-modal-close').addEventListener('click', closeAgentModal);
    $('#agent-modal-cancel').addEventListener('click', closeAgentModal);
    $('#agent-form').addEventListener('submit', saveAgentForm);
    $('#agent-modal').addEventListener('click', (e) => {
      if (e.target === $('#agent-modal')) closeAgentModal();
    });

    $('#yaml-modal-close').addEventListener('click', closeYAMLModal);
    $('#yaml-copy-btn').addEventListener('click', async () => {
      try {
        await navigator.clipboard.writeText($('#yaml-modal-pre').textContent);
        af().showToast('YAML copied.', 'success');
      } catch (_) { /* ignore */ }
    });
    $('#yaml-modal').addEventListener('click', (e) => {
      if (e.target === $('#yaml-modal')) closeYAMLModal();
    });

    $('#infra-refresh-btn').addEventListener('click', refreshInfraTab);
    for (const t of ['substrate', 'workspaces', 'gateways', 'models', 'egress']) {
      $(`#infra-tab-${t}`).addEventListener('click', () => switchInfraTab(t));
    }

    document.addEventListener('keydown', (e) => {
      if (e.key === 'Escape') {
        if (!$('#agent-modal').hidden) closeAgentModal();
        if (!$('#yaml-modal').hidden) closeYAMLModal();
      }
    });
  }

  window.AFPlatform = {
    onLogin() {
      loadAgents();
    },
    onModeChange(mode) {
      if (mode === 'agents') loadAgents();
      else if (mode === 'infra') refreshInfraTab();
    },
  };

  bindPlatformEvents();
  if (af() && af().state && af().state.user) {
    window.AFPlatform.onLogin(af().state.user);
  }
})();
