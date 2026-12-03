/* AgentForge 2.0 — 3-pane Workspace, SSE Streaming Chat, File Tree, Preview & Admin Providers */
(() => {
  'use strict';

  const $ = (sel, root = document) => root.querySelector(sel);
  const $$ = (sel, root = document) => Array.from(root.querySelectorAll(sel));

  const ws = {
    threads: [],
    selectedId: null,
    selected: null,
    messages: [],
    events: [],
    files: [],
    tree: [],
    models: [],
    agents: [],
    defaultModel: '',
    search: '',
    wbTab: 'files',
    viewport: 'desktop',
    openFile: null,
    savedContent: '',
    savingFile: false,
    es: null,
    liveMsg: null, // { id, thinking, text, tools: Map }
  };
  const chatEmptyEl = $('#ws-chat-empty');

  const af = () => window.AF;

  function renderMarkdown(src) {
    const frag = document.createDocumentFragment();
    const lines = String(src || '').replace(/\r\n/g, '\n').split('\n');
    let i = 0;

    const isTableSep = (line) => /^\s*\|?\s*:?-{3,}:?\s*(\|\s*:?-{3,}:?\s*)*\|?\s*$/.test(line);

    const splitTableRow = (line) => {
      let s = line.trim();
      if (s.startsWith('|')) s = s.slice(1);
      if (s.endsWith('|') && !s.endsWith('\\|')) s = s.slice(0, -1);
      const cells = [];
      let cur = '';
      let inCode = false;
      for (let idx = 0; idx < s.length; idx++) {
        const ch = s[idx];
        if (ch === '\\' && idx + 1 < s.length && s[idx + 1] === '|') {
          cur += '|';
          idx++;
          continue;
        }
        if (ch === '`') {
          inCode = !inCode;
          cur += ch;
          continue;
        }
        if (ch === '|' && !inCode) {
          cells.push(cur.trim());
          cur = '';
          continue;
        }
        cur += ch;
      }
      cells.push(cur.trim());
      return cells;
    };

    const parseAligns = (sepLine) => splitTableRow(sepLine).map((cell) => {
      const left = cell.startsWith(':');
      const right = cell.endsWith(':');
      if (left && right) return 'center';
      if (right) return 'right';
      return 'left';
    });

    const isBlockStart = (idx) => {
      if (idx >= lines.length) return true;
      const l = lines[idx];
      if (l.trim() === '') return true;
      if (/^\s*```/.test(l)) return true;
      if (/^#{1,6}\s+/.test(l)) return true;
      if (/^\s*(?:---+|\*\*\*+|___+)\s*$/.test(l)) return true;
      if (/^\s*>\s?/.test(l)) return true;
      if (/^\s*[-*+]\s+/.test(l)) return true;
      if (/^\s*\d+\.\s+/.test(l)) return true;
      if (l.includes('|') && idx + 1 < lines.length && isTableSep(lines[idx + 1])) return true;
      return false;
    };

    const appendInline = (parent, text) => {
      const rx = /(`[^`\n]+`|\[[^\]\n]+\]\([^\s)]+\)|\*\*[^*\n]+\*\*|__[^_\n]+__|~~[^~\n]+~~|\*[^*\n]+\*|(?:^|(?<=[\s(\["']))_[^_\n]+_(?=$|[\s.,!?;:)\]"']))/g;
      let last = 0;
      let m;
      while ((m = rx.exec(text)) !== null) {
        if (m.index > last) parent.append(document.createTextNode(text.slice(last, m.index)));
        const tok = m[0];
        if (tok.startsWith('`')) {
          const code = document.createElement('code');
          code.textContent = tok.slice(1, -1);
          parent.append(code);
        } else if (tok.startsWith('[')) {
          const sep = tok.indexOf('](');
          const label = tok.slice(1, sep);
          const url = tok.slice(sep + 2, -1);
          if (/^(https?:\/\/|mailto:)/i.test(url)) {
            const a = document.createElement('a');
            a.href = url;
            a.target = '_blank';
            a.rel = 'noopener noreferrer';
            appendInline(a, label);
            parent.append(a);
          } else {
            parent.append(document.createTextNode(tok));
          }
        } else if (tok.startsWith('**') || tok.startsWith('__')) {
          const strong = document.createElement('strong');
          appendInline(strong, tok.slice(2, -2));
          parent.append(strong);
        } else if (tok.startsWith('~~')) {
          const del = document.createElement('del');
          appendInline(del, tok.slice(2, -2));
          parent.append(del);
        } else {
          const em = document.createElement('em');
          appendInline(em, tok.slice(1, -1));
          parent.append(em);
        }
        last = rx.lastIndex;
      }
      if (last < text.length) parent.append(document.createTextNode(text.slice(last)));
    };

    while (i < lines.length) {
      const line = lines[i];
      if (/^\s*```/.test(line)) {
        const lang = line.replace(/^\s*```/, '').trim();
        const codeLines = [];
        i++;
        while (i < lines.length && !/^\s*```/.test(lines[i])) {
          codeLines.push(lines[i]);
          i++;
        }
        if (i < lines.length) i++;
        const rawCode = codeLines.join('\n');
        const wrap = document.createElement('div');
        wrap.className = 'md-code';
        const head = document.createElement('div');
        head.className = 'md-code-head';
        const langSpan = document.createElement('span');
        langSpan.textContent = lang || 'code';
        const copyBtn = document.createElement('button');
        copyBtn.type = 'button';
        copyBtn.className = 'md-code-copy';
        copyBtn.textContent = 'Copy';
        copyBtn.addEventListener('click', async () => {
          try {
            await navigator.clipboard.writeText(rawCode);
            copyBtn.textContent = 'Copied';
            setTimeout(() => { copyBtn.textContent = 'Copy'; }, 1500);
          } catch (_) { /* ignore */ }
        });
        head.append(langSpan, copyBtn);
        const pre = document.createElement('pre');
        const code = document.createElement('code');
        code.textContent = rawCode;
        pre.append(code);
        wrap.append(head, pre);
        frag.append(wrap);
        continue;
      }

      if (line.includes('|') && i + 1 < lines.length && isTableSep(lines[i + 1])) {
        const headers = splitTableRow(line);
        const aligns = parseAligns(lines[i + 1]);
        i += 2;
        const wrap = document.createElement('div');
        wrap.className = 'md-table-wrap';
        const table = document.createElement('table');
        table.className = 'md-table';
        const thead = document.createElement('thead');
        const htr = document.createElement('tr');
        headers.forEach((hText, colIdx) => {
          const th = document.createElement('th');
          if (aligns[colIdx] && aligns[colIdx] !== 'left') th.style.textAlign = aligns[colIdx];
          appendInline(th, hText);
          htr.append(th);
        });
        thead.append(htr);
        table.append(thead);
        const tbody = document.createElement('tbody');
        while (i < lines.length && lines[i].trim() !== '' && lines[i].includes('|') && !/^\s*```/.test(lines[i])) {
          const cells = splitTableRow(lines[i]);
          const tr = document.createElement('tr');
          for (let colIdx = 0; colIdx < Math.max(headers.length, cells.length); colIdx++) {
            const td = document.createElement('td');
            if (aligns[colIdx] && aligns[colIdx] !== 'left') td.style.textAlign = aligns[colIdx];
            appendInline(td, cells[colIdx] || '');
            tr.append(td);
          }
          tbody.append(tr);
          i++;
        }
        table.append(tbody);
        wrap.append(table);
        frag.append(wrap);
        continue;
      }

      if (/^#{1,6}\s+/.test(line)) {
        const lvl = line.match(/^(#{1,6})/)[1].length;
        const hEl = document.createElement(`h${lvl}`);
        appendInline(hEl, line.replace(/^#{1,6}\s+/, ''));
        frag.append(hEl);
        i++;
        continue;
      }

      if (/^\s*(?:---+|\*\*\*+|___+)\s*$/.test(line)) {
        frag.append(document.createElement('hr'));
        i++;
        continue;
      }

      if (/^\s*>\s?/.test(line)) {
        const qLines = [];
        while (i < lines.length && /^\s*>\s?/.test(lines[i])) {
          qLines.push(lines[i].replace(/^\s*>\s?/, ''));
          i++;
        }
        const bq = document.createElement('blockquote');
        bq.append(renderMarkdown(qLines.join('\n')));
        frag.append(bq);
        continue;
      }

      if (/^\s*[-*+]\s+/.test(line)) {
        const ul = document.createElement('ul');
        while (i < lines.length && /^\s*[-*+]\s+/.test(lines[i])) {
          const itemText = lines[i].replace(/^\s*[-*+]\s+/, '');
          const li = document.createElement('li');
          const taskMatch = itemText.match(/^\[([ xX])\]\s+(.*)$/);
          if (taskMatch) {
            li.className = 'md-task-item';
            const cb = document.createElement('input');
            cb.type = 'checkbox';
            cb.disabled = true;
            cb.checked = taskMatch[1].toLowerCase() === 'x';
            const span = document.createElement('span');
            appendInline(span, taskMatch[2]);
            li.append(cb, span);
          } else {
            appendInline(li, itemText);
          }
          ul.append(li);
          i++;
        }
        frag.append(ul);
        continue;
      }

      if (/^\s*\d+\.\s+/.test(line)) {
        const ol = document.createElement('ol');
        while (i < lines.length && /^\s*\d+\.\s+/.test(lines[i])) {
          const li = document.createElement('li');
          appendInline(li, lines[i].replace(/^\s*\d+\.\s+/, ''));
          ol.append(li);
          i++;
        }
        frag.append(ol);
        continue;
      }

      if (line.trim() === '') {
        i++;
        continue;
      }

      const pLines = [];
      while (i < lines.length && !isBlockStart(i)) {
        pLines.push(lines[i]);
        i++;
      }
      const p = document.createElement('p');
      pLines.forEach((pl, idx) => {
        if (idx > 0) p.append(document.createElement('br'));
        appendInline(p, pl);
      });
      frag.append(p);
    }
    return frag;
  }

  function setMobilePane(pane) {
    if (pane !== 'threads' && pane !== 'chat' && pane !== 'workbench') pane = 'chat';
    $('#workspace-view').setAttribute('data-mobile-pane', pane);
    $$('#ws-mobile-nav .ws-mobile-btn').forEach((b) => {
      b.setAttribute('aria-selected', b.dataset.mobilePane === pane ? 'true' : 'false');
    });
  }

  function closeStream() {
    if (ws.es) {
      ws.es.close();
      ws.es = null;
    }
  }

  async function loadModels() {
    try {
      const data = await af().api('/api/models');
      ws.models = Array.isArray(data.models) ? data.models : [];
      ws.defaultModel = data.defaultModel || (ws.models[0] ? ws.models[0].id : '');
      const fillSelect = (sel, current) => {
        sel.replaceChildren();
        if (!ws.models.length) {
          sel.append(af().h('option', { value: '' }, 'No builtin models'));
          return;
        }
        for (const m of ws.models) {
          sel.append(af().h('option', { value: m.id }, `${m.providerName} · ${m.name}`));
        }
        if (current && ws.models.some((m) => m.id === current)) sel.value = current;
        else if (ws.defaultModel) sel.value = ws.defaultModel;
      };
      fillSelect($('#ws-model-select'), ws.selected && ws.selected.model);
      fillSelect($('#ws-new-model'), ws.defaultModel);
      updateModelBanner();
    } catch (_) { /* ignore */ }
  }

  function updateModelBanner() {
    const engine = $('#ws-engine-select').value;
    $('#ws-no-models-banner').hidden = !(engine === 'builtin' && ws.models.length === 0);
  }

  async function loadThreads({ selectFirst = false } = {}) {
    try {
      const list = await af().api('/api/threads');
      ws.threads = Array.isArray(list) ? list : [];
      renderThreadList();
      if (selectFirst && !ws.selectedId && ws.threads.length > 0) {
        await selectThread(ws.threads[0].id);
      } else if (ws.selectedId && !ws.threads.some((t) => t.id === ws.selectedId)) {
        clearThreadSelection();
      }
    } catch (err) {
      if (err.status !== 401) af().showToast(`Could not load threads: ${err.message}`, 'error');
    }
  }

  function clearThreadSelection() {
    closeStream();
    ws.selectedId = null;
    ws.selected = null;
    ws.messages = [];
    ws.events = [];
    ws.files = [];
    ws.tree = [];
    ws.liveMsg = null;
    $('#ws-chat-title').textContent = 'New Workspace';
    const metaEl = $('#ws-agent-meta');
    if (metaEl) {
      metaEl.hidden = true;
      metaEl.textContent = '';
    }
    $('#ws-rename-btn').hidden = true;
    $('#ws-sandbox-toggle').hidden = true;
    $('#ws-download-link').hidden = true;
    updateSandboxPill('cold');
    $('#ws-stop-btn').hidden = true;
    $('#ws-send-btn').disabled = false;
    renderMessages();
    renderFileTree();
    closeEditor();
    syncPreview();
  }

  function renderThreadList() {
    const ul = $('#ws-thread-list');
    const q = ws.search.trim().toLowerCase();
    const filtered = q ? ws.threads.filter((t) => (t.title || '').toLowerCase().includes(q) || t.id.toLowerCase().includes(q)) : ws.threads;
    $('#ws-threads-empty').hidden = filtered.length > 0;
    ul.replaceChildren(...filtered.map((t) => {
      const li = af().h('li', {
        class: `ws-thread-item ${t.id === ws.selectedId ? 'is-selected' : ''}`.trim(),
        on: {
          click: () => {
            selectThread(t.id);
            setMobilePane('chat');
          },
        },
      },
      af().h('div', { class: 'ws-thread-main' },
        af().h('div', { class: 'ws-thread-title-row' },
          af().h('span', { class: `sb-dot ${t.sandboxState || 'cold'}`, title: `Sandbox: ${t.sandboxState || 'cold'}` }),
          af().h('span', { class: 'ws-thread-title', text: t.title || 'New Thread' })),
        af().h('span', { class: 'ws-thread-meta', text: `${t.engine || 'builtin'} · ${af().fmtDate(t.updatedAt)}` })),
      af().h('button', {
        type: 'button',
        class: 'ws-thread-del',
        title: 'Delete thread',
        'aria-label': `Delete ${t.title || t.id}`,
        on: {
          click: async (ev) => {
            ev.stopPropagation();
            if (!window.confirm(`Delete thread "${t.title || t.id}" and its sandbox?`)) return;
            try {
              await af().api(`/api/threads/${encodeURIComponent(t.id)}`, { method: 'DELETE' });
              if (ws.selectedId === t.id) clearThreadSelection();
              await loadThreads({ selectFirst: true });
              af().showToast('Thread deleted.', 'success');
            } catch (err) {
              af().showToast(err.message, 'error');
            }
          },
        },
      }, '×'));
      return li;
    }));
  }

  function updateSandboxPill(stateStr) {
    const s = stateStr || 'cold';
    const pill = $('#ws-sandbox-pill');
    pill.dataset.state = s;
    const dot = pill.querySelector('.sb-dot');
    dot.className = `sb-dot ${s}`;
    $('#ws-sandbox-label').textContent = s;
    const toggle = $('#ws-sandbox-toggle');
    if (!ws.selectedId) {
      toggle.hidden = true;
    } else {
      toggle.hidden = false;
      toggle.textContent = s === 'running' ? 'Suspend' : 'Wake';
    }
  }

  async function selectThread(id) {
    if (ws.selectedId !== id) closeStream();
    ws.selectedId = id;
    ws.liveMsg = null;
    closeEditor();
    renderThreadList();
    try {
      const data = await af().api(`/api/threads/${encodeURIComponent(id)}`);
      if (ws.selectedId !== id) return;
      ws.selected = data.thread;
      ws.messages = Array.isArray(data.messages) ? data.messages : [];
      ws.events = Array.isArray(data.events) ? data.events : [];
      ws.files = Array.isArray(data.files) ? data.files : [];

      $('#ws-chat-title').textContent = ws.selected.title || 'New Thread';
      const metaEl = $('#ws-agent-meta');
      if (metaEl) {
        const parts = [];
        if (ws.selected.axWorkspace) parts.push(`ws:${ws.selected.axWorkspace}`);
        if (ws.selected.axGateway) parts.push(`gw:${ws.selected.axGateway}`);
        if (ws.selected.engine === 'omp') parts.push('AX zero-secret');
        if (parts.length > 0) {
          metaEl.textContent = parts.join(' · ');
          metaEl.hidden = false;
        } else {
          metaEl.hidden = true;
        }
      }
      $('#ws-rename-btn').hidden = false;
      $('#ws-engine-select').value = ws.selected.engine || 'builtin';
      if (ws.selected.model && ws.models.some((m) => m.id === ws.selected.model)) {
        $('#ws-model-select').value = ws.selected.model;
      }
      updateModelBanner();
      updateSandboxPill(ws.selected.sandboxState);
      $('#ws-download-link').href = `/threads/${encodeURIComponent(id)}/download`;
      $('#ws-download-link').hidden = ws.files.length === 0;
      $('#ws-stop-btn').hidden = !ws.selected.activeTurn;
      $('#ws-send-btn').disabled = !!ws.selected.activeTurn;

      renderMessages();
      await loadFiles();
      syncPreview();
      if (ws.wbTab === 'runtime') loadRuntimePane();
      openThreadStream(id);
    } catch (err) {
      if (err.status !== 401) af().showToast(`Could not open thread: ${err.message}`, 'error');
    }
  }

  function renderMessages() {
    const box = $('#ws-messages');
    if (!ws.selectedId || (ws.messages.length === 0 && !ws.liveMsg)) {
      if (chatEmptyEl) {
        chatEmptyEl.hidden = false;
        box.replaceChildren(chatEmptyEl);
      } else {
        box.replaceChildren();
      }
      return;
    }

    const eventsByMsg = new Map();
    for (const ev of ws.events) {
      if (!eventsByMsg.has(ev.messageId)) eventsByMsg.set(ev.messageId, []);
      eventsByMsg.get(ev.messageId).push(ev);
    }

    const nodes = [];
    ws.messages.forEach((msg, idx) => {
      nodes.push(renderMessageCard(msg, eventsByMsg.get(msg.id) || [], idx === ws.messages.length - 1));
    });
    if (ws.liveMsg && !ws.messages.some((m) => m.id === ws.liveMsg.id)) {
      nodes.push(renderLiveCard(ws.liveMsg));
    }
    box.replaceChildren(...nodes);
    box.scrollTop = box.scrollHeight;
  }

  function toolTimelineStage(toolName) {
    const n = String(toolName || '').toLowerCase();
    if (n === 'read_file' || n === 'list_files') {
      return { cls: 'tl-read', label: n === 'list_files' ? 'List' : 'Read' };
    }
    if (n === 'write_file' || n === 'edit_file' || n === 'delete_file') {
      return { cls: 'tl-edit', label: n === 'delete_file' ? 'Delete' : 'Edit' };
    }
    if (n === 'search_files' || n === 'grep') {
      return { cls: 'tl-grep', label: 'Grep' };
    }
    if (n === 'bash') {
      return { cls: 'tl-grep', label: 'Bash' };
    }
    return { cls: 'tl-thinking', label: toolName || 'Tool' };
  }

  function renderMessageCard(msg, evs, isLast = false) {
    const isUser = msg.role === 'user';
    const card = af().h('article', {
      class: `ws-msg ${isUser ? 'is-user' : 'is-assistant'}`,
      'data-msg-id': msg.id,
    });
    const metaRight = isUser
      ? af().fmtDate(msg.createdAt)
      : [msg.engine, msg.model, msg.inputTokens || msg.outputTokens ? `${msg.inputTokens || 0}in / ${msg.outputTokens || 0}out` : '', msg.durationSec ? `${msg.durationSec}s` : ''].filter(Boolean).join(' · ');

    card.append(af().h('div', { class: 'ws-msg-head' },
      af().h('span', { class: 'ws-msg-role', text: isUser ? 'You' : `Assistant (${msg.status || 'completed'})` }),
      af().h('span', { text: metaRight })));

    if (!isUser && evs.length > 0) {
      const toolCards = new Map();
      for (const ev of evs) {
        const p = ev.payload || {};
        if (ev.kind === 'tool_call') {
          const stage = toolTimelineStage(p.toolName);
          const det = af().h('details', { class: 'tool-card is-running' },
            af().h('summary', {},
              af().h('span', { class: `tl-pill ${stage.cls}`, text: stage.label }),
              af().h('span', { class: 'tool-summary-arg', text: p.input ? p.input.slice(0, 80) : '' }),
              af().h('span', { class: 'tl-pill tl-running', 'data-tool-status': 'true', text: 'Running' })),
            af().h('pre', { class: 'tool-body', text: `Input:\n${p.input || '{}'}` }));
          toolCards.set(p.toolCallId, det);
          card.append(det);
        } else if (ev.kind === 'tool_result') {
          const det = toolCards.get(p.toolCallId);
          if (det) {
            det.className = `tool-card ${p.isError ? 'is-error' : 'is-ok'}`;
            const statusPill = det.querySelector('[data-tool-status]');
            if (statusPill) {
              statusPill.className = `tl-pill ${p.isError ? 'tl-error' : 'tl-done'}`;
              statusPill.textContent = p.isError ? 'Error' : 'Done';
            }
            const body = det.querySelector('.tool-body');
            body.textContent += `\n\nOutput:\n${p.output || ''}`;
          }
        }
      }
    }

    if (msg.status === 'running' && ws.liveMsg && ws.liveMsg.id === msg.id) {
      card.append(buildLiveSubtree(ws.liveMsg));
    } else if (msg.content) {
      const body = af().h('div', { class: 'ws-msg-body' });
      body.append(renderMarkdown(msg.content));
      card.append(body);
    }

    const canRetry = !isUser && isLast && (msg.status === 'failed' || msg.status === 'cancelled') && !(ws.selected && ws.selected.activeTurn);
    if (msg.error || canRetry) {
      const row = af().h('div', { class: 'ws-msg-error-row' });
      if (msg.error) {
        row.append(af().h('div', { class: 'ws-msg-error', text: msg.error }));
      }
      if (canRetry) {
        row.append(af().h('button', {
          type: 'button',
          class: 'btn primary small ws-retry-btn',
          on: { click: () => retryLastTurn() },
        }, 'Retry'));
      }
      card.append(row);
    }
    return card;
  }

  async function retryLastTurn() {
    if (!ws.selectedId) return;
    const engine = $('#ws-engine-select').value || 'builtin';
    const model = $('#ws-model-select').value || '';
    $('#ws-send-btn').disabled = true;
    try {
      const resp = await af().api(`/api/threads/${encodeURIComponent(ws.selectedId)}/retry`, {
        method: 'POST',
        body: JSON.stringify({ engine, model }),
      });
      if (resp.assistantMessage) {
        if (ws.messages.length > 0 && ws.messages[ws.messages.length - 1].role === 'assistant') {
          ws.messages[ws.messages.length - 1] = resp.assistantMessage;
        } else {
          ws.messages.push(resp.assistantMessage);
        }
        ws.liveMsg = { id: resp.assistantMessage.id, thinking: '', text: '', tools: new Map() };
      }
      $('#ws-stop-btn').hidden = false;
      renderMessages();
      af().loadMe();
    } catch (err) {
      $('#ws-send-btn').disabled = false;
      af().showToast(err.message, 'error');
    }
  }

  function renderLiveCard(live) {
    const card = af().h('article', { class: 'ws-msg is-assistant', 'data-msg-id': live.id });
    card.append(af().h('div', { class: 'ws-msg-head' },
      af().h('span', { class: 'ws-msg-role', text: 'Assistant (running)' }),
      af().h('span', { text: 'streaming…' })));
    card.append(buildLiveSubtree(live));
    return card;
  }

  function buildLiveSubtree(live) {
    const wrap = af().h('div', { class: 'ws-live-wrap' });
    if (live.thinking) {
      wrap.append(af().h('details', { class: 'thinking-card' },
        af().h('summary', {},
          af().h('span', { class: 'tl-pill tl-thinking', text: 'Thinking' }),
          af().h('span', { class: 'tool-summary-arg', text: 'Reasoning trace' })),
        af().h('pre', { class: 'thinking-body', text: live.thinking })));
    }
    for (const tc of live.tools.values()) {
      const stage = toolTimelineStage(tc.name);
      const cls = tc.done ? (tc.isError ? 'is-error' : 'is-ok') : 'is-running';
      const statusCls = tc.done ? (tc.isError ? 'tl-error' : 'tl-done') : 'tl-running';
      const statusText = tc.done ? (tc.isError ? 'Error' : 'Done') : 'Running';
      const content = tc.done ? `Input:\n${tc.input}\n\nOutput:\n${tc.output}` : `Input:\n${tc.input}`;
      wrap.append(af().h('details', { class: `tool-card ${cls}` },
        af().h('summary', {},
          af().h('span', { class: `tl-pill ${stage.cls}`, text: stage.label }),
          af().h('span', { class: 'tool-summary-arg', text: tc.input ? tc.input.slice(0, 80) : '' }),
          af().h('span', { class: `tl-pill ${statusCls}`, text: statusText })),
        af().h('pre', { class: 'tool-body', text: content })));
    }
    if (live.text) {
      const body = af().h('div', { class: 'ws-msg-body' });
      body.append(renderMarkdown(live.text));
      wrap.append(body);
    }
    return wrap;
  }

  function refreshLiveMessageDOM() {
    if (!ws.liveMsg) return;
    const box = $('#ws-messages');
    const stick = box.scrollHeight - box.scrollTop - box.clientHeight < 64;
    const existing = box.querySelector(`[data-msg-id="${CSS.escape(ws.liveMsg.id)}"]`);
    if (existing) {
      const liveWrap = existing.querySelector('.ws-live-wrap');
      const nextSub = buildLiveSubtree(ws.liveMsg);
      if (liveWrap) liveWrap.replaceWith(nextSub);
      else existing.append(nextSub);
    } else {
      renderMessages();
    }
    if (stick) box.scrollTop = box.scrollHeight;
  }

  function openThreadStream(id) {
    closeStream();
    const es = new EventSource(`/api/threads/${encodeURIComponent(id)}/events`);
    ws.es = es;

    const parseData = (ev) => {
      try { return JSON.parse(ev.data); } catch (_) { return {}; }
    };

    es.addEventListener('turn_start', (ev) => {
      if (ws.selectedId !== id) return;
      const d = parseData(ev);
      ws.liveMsg = { id: d.messageId, thinking: '', text: '', tools: new Map() };
      $('#ws-stop-btn').hidden = false;
      $('#ws-send-btn').disabled = true;
      renderMessages();
    });

    es.addEventListener('thinking_delta', (ev) => {
      if (ws.selectedId !== id || !ws.liveMsg) return;
      const d = parseData(ev);
      ws.liveMsg.thinking += d.delta || '';
      refreshLiveMessageDOM();
    });

    es.addEventListener('text_delta', (ev) => {
      if (ws.selectedId !== id || !ws.liveMsg) return;
      const d = parseData(ev);
      ws.liveMsg.text += d.delta || '';
      refreshLiveMessageDOM();
    });

    es.addEventListener('tool_call', (ev) => {
      if (ws.selectedId !== id || !ws.liveMsg) return;
      const d = parseData(ev);
      ws.liveMsg.tools.set(d.toolCallId, {
        id: d.toolCallId,
        name: d.toolName || 'tool',
        input: d.input || '{}',
        output: '',
        done: false,
        isError: false,
      });
      refreshLiveMessageDOM();
    });

    es.addEventListener('tool_result', (ev) => {
      if (ws.selectedId !== id || !ws.liveMsg) return;
      const d = parseData(ev);
      const tc = ws.liveMsg.tools.get(d.toolCallId);
      if (tc) {
        tc.done = true;
        tc.output = d.output || '';
        tc.isError = !!d.isError;
      }
      refreshLiveMessageDOM();
    });

    es.addEventListener('sandbox_state', (ev) => {
      if (ws.selectedId !== id) return;
      const d = parseData(ev);
      if (ws.selected) ws.selected.sandboxState = d.sandboxState;
      updateSandboxPill(d.sandboxState);
      loadThreads();
    });

    es.addEventListener('turn_done', async () => {
      if (ws.selectedId !== id) return;
      ws.liveMsg = null;
      $('#ws-stop-btn').hidden = true;
      $('#ws-send-btn').disabled = false;
      await selectThread(id);
      await loadThreads();
      af().loadMe();
    });
  }

  async function sendPrompt(ev) {
    if (ev) ev.preventDefault();
    const textarea = $('#ws-prompt');
    const content = textarea.value.trim();
    if (!content) return;
    const engine = $('#ws-engine-select').value || 'builtin';
    const model = $('#ws-model-select').value || '';

    $('#ws-send-btn').disabled = true;
    try {
      if (!ws.selectedId) {
        const created = await af().api('/api/threads', {
          method: 'POST',
          body: JSON.stringify({ engine, model }),
        });
        ws.selectedId = created.id;
        ws.selected = created;
        openThreadStream(created.id);
      }
      const tid = ws.selectedId;
      const resp = await af().api(`/api/threads/${encodeURIComponent(tid)}/messages`, {
        method: 'POST',
        body: JSON.stringify({ content, engine, model }),
      });
      textarea.value = '';
      if (resp.userMessage && resp.assistantMessage) {
        ws.messages.push(resp.userMessage, resp.assistantMessage);
        ws.liveMsg = { id: resp.assistantMessage.id, thinking: '', text: '', tools: new Map() };
      }
      $('#ws-stop-btn').hidden = false;
      renderMessages();
      await loadThreads();
      af().loadMe();
    } catch (err) {
      $('#ws-send-btn').disabled = false;
      af().showToast(err.message, 'error');
    }
  }

  async function loadFiles() {
    if (!ws.selectedId) return;
    try {
      const data = await af().api(`/api/threads/${encodeURIComponent(ws.selectedId)}/files`);
      ws.files = Array.isArray(data.files) ? data.files : [];
      ws.tree = Array.isArray(data.tree) ? data.tree : [];
      $('#wb-files-count').textContent = `${ws.files.length} ${ws.files.length === 1 ? 'file' : 'files'}`;
      $('#ws-download-link').hidden = ws.files.length === 0;
      renderFileTree();
    } catch (_) { /* ignore */ }
  }

  function renderFileTree() {
    const box = $('#wb-file-tree');
    if (!ws.selectedId || !ws.tree.length) {
      box.replaceChildren(af().h('p', { class: 'ws-muted-small', text: ws.selectedId ? 'No files in workspace yet.' : 'Select a thread to view files.' }));
      return;
    }
    const buildNodes = (nodes) => nodes.map((n) => {
      if (n.type === 'dir') {
        return af().h('details', { class: 'tree-dir', open: true },
          af().h('summary', { text: `${n.name}/` }),
          af().h('div', { class: 'tree-children' }, ...buildNodes(n.children || [])));
      }
      return af().h('button', {
        type: 'button',
        class: `tree-file ${ws.openFile === n.path ? 'is-open' : ''}`.trim(),
        text: n.name,
        title: n.path,
        on: { click: () => openFile(n.path) },
      });
    });
    box.replaceChildren(...buildNodes(ws.tree));
  }

  function closeEditor() {
    ws.openFile = null;
    ws.savedContent = '';
    $('#wb-editor-path').textContent = 'Select a file';
    $('#wb-dirty').hidden = true;
    $('#wb-editor').value = '';
    $('#wb-editor').disabled = true;
    $('#wb-save-btn').disabled = true;
    $('#wb-delete-btn').disabled = true;
  }

  async function openFile(filePath) {
    if (!ws.selectedId) return;
    ws.openFile = filePath;
    renderFileTree();
    $('#wb-editor-path').textContent = filePath;
    $('#wb-editor').value = 'Loading…';
    $('#wb-editor').disabled = true;
    $('#wb-save-btn').disabled = true;
    $('#wb-delete-btn').disabled = true;
    try {
      const enc = filePath.split('/').map(encodeURIComponent).join('/');
      const data = await af().api(`/api/threads/${encodeURIComponent(ws.selectedId)}/files/${enc}`);
      if (ws.openFile !== filePath) return;
      ws.savedContent = data.content || '';
      $('#wb-editor').value = ws.savedContent;
      $('#wb-editor').disabled = false;
      $('#wb-save-btn').disabled = false;
      $('#wb-delete-btn').disabled = false;
      $('#wb-dirty').hidden = true;
    } catch (err) {
      closeEditor();
      af().showToast(`Could not open ${filePath}: ${err.message}`, 'error');
    }
  }

  async function saveOpenFile() {
    if (!ws.selectedId || !ws.openFile || ws.savingFile) return;
    const filePath = ws.openFile;
    const content = $('#wb-editor').value;
    ws.savingFile = true;
    $('#wb-save-btn').disabled = true;
    try {
      const enc = filePath.split('/').map(encodeURIComponent).join('/');
      await af().api(`/api/threads/${encodeURIComponent(ws.selectedId)}/files/${enc}`, {
        method: 'PUT',
        body: JSON.stringify({ content }),
      });
      ws.savedContent = content;
      $('#wb-dirty').hidden = true;
      af().showToast(`Saved ${filePath}.`, 'success');
      syncPreview(true);
    } catch (err) {
      af().showToast(`Save failed: ${err.message}`, 'error');
    } finally {
      ws.savingFile = false;
      $('#wb-save-btn').disabled = false;
    }
  }

  async function deleteOpenFile() {
    if (!ws.selectedId || !ws.openFile) return;
    const filePath = ws.openFile;
    if (!window.confirm(`Delete ${filePath}?`)) return;
    try {
      const enc = filePath.split('/').map(encodeURIComponent).join('/');
      await af().api(`/api/threads/${encodeURIComponent(ws.selectedId)}/files/${enc}`, { method: 'DELETE' });
      closeEditor();
      await loadFiles();
      syncPreview(true);
      af().showToast(`Deleted ${filePath}.`, 'success');
    } catch (err) {
      af().showToast(err.message, 'error');
    }
  }

  function syncPreview(forceReload = false) {
    const hasIndex = ws.files.some((f) => f === 'index.html' || f.endsWith('/index.html'));
    const frame = $('#wb-preview-frame');
    const empty = $('#wb-preview-empty');
    const openLink = $('#wb-preview-open');
    if (!ws.selectedId || !hasIndex) {
      frame.hidden = true;
      frame.src = 'about:blank';
      empty.hidden = false;
      openLink.hidden = true;
      return;
    }
    const url = `/threads/${encodeURIComponent(ws.selectedId)}/preview/index.html`;
    if (af() && af().previewSandboxAttr) {
      frame.setAttribute('sandbox', af().previewSandboxAttr());
    }
    openLink.href = url;
    openLink.hidden = false;
    empty.hidden = true;
    frame.hidden = false;
    if (forceReload || !frame.getAttribute('src') || frame.getAttribute('src') === 'about:blank' || !frame.getAttribute('src').startsWith(url)) {
      frame.src = `${url}?_t=${Date.now()}`;
    }
  }

  function switchWorkbenchTab(tab) {
    ws.wbTab = tab;
    $('#wb-tab-files').setAttribute('aria-selected', tab === 'files' ? 'true' : 'false');
    $('#wb-tab-preview').setAttribute('aria-selected', tab === 'preview' ? 'true' : 'false');
    $('#wb-tab-runtime').setAttribute('aria-selected', tab === 'runtime' ? 'true' : 'false');
    $('#wb-files-pane').hidden = tab !== 'files';
    $('#wb-preview-pane').hidden = tab !== 'preview';
    $('#wb-runtime-pane').hidden = tab !== 'runtime';
    if (tab === 'preview') syncPreview();
    if (tab === 'runtime') loadRuntimePane();
  }

  function renderAgentOptions() {
    const sel = $('#ws-new-agent');
    if (!sel) return;
    const prev = sel.value;
    sel.replaceChildren(af().h('option', { value: '' }, '(Custom session — no agent)'));
    for (const ag of ws.agents) {
      const mode = ag.engine === 'omp' ? 'AX Zero-Secret' : 'Builtin';
      sel.append(af().h('option', { value: ag.id }, `${ag.name} (${mode})`));
    }
    if (prev && ws.agents.some((a) => a.id === prev)) sel.value = prev;
  }

  async function loadAgentsForWorkspace() {
    try {
      const list = await af().api('/api/agents');
      ws.agents = Array.isArray(list) ? list : [];
      renderAgentOptions();
    } catch (_) { /* ignore */ }
  }

  async function loadRuntimePane() {
    const box = $('#wb-runtime-body');
    if (!box) return;
    if (!ws.selectedId) {
      box.replaceChildren(af().h('p', { class: 'ws-muted-small', text: 'Select or start a thread to inspect its gVisor Actor, SPIFFE identity, RustFS snapshot, and live Envoy egress audit.' }));
      return;
    }
    box.replaceChildren(af().h('p', { class: 'ws-muted-small', text: 'Loading AX + Substrate runtime…' }));
    try {
      const data = await af().api(`/api/threads/${encodeURIComponent(ws.selectedId)}/runtime`);
      const th = data.thread || {};
      const task = data.task || {};
      const gw = data.gateway || {};
      const ag = data.agent || null;
      const egress = Array.isArray(data.egress) ? data.egress : [];

      const cards = [];
      cards.push(af().h('div', { class: 'rt-card' },
        af().h('div', { class: 'rt-card-title', text: 'gVisor Actor & Substrate Identity' }),
        af().h('dl', { class: 'rt-kv' },
          af().h('dt', {}, 'Actor'), af().h('dd', { text: task.actor || th.axTaskName || '—' }),
          af().h('dt', {}, 'State'), af().h('dd', { text: task.state || th.sandboxState || 'cold' }),
          af().h('dt', {}, 'SPIFFE ID'), af().h('dd', { text: task.spiffeId || 'Not provisioned yet (cold)' }),
          af().h('dt', {}, 'Workspace'), af().h('dd', { text: task.workspace || th.axWorkspace || 'default' }),
          af().h('dt', {}, 'Snapshot'), af().h('dd', { text: task.snapshotTag || '—' }),
          af().h('dt', {}, 'Resources'), af().h('dd', { text: `${task.cpuLimit || th.cpuLimit || '1'} CPU · ${task.memoryLimit || th.memoryLimit || '2Gi'} RAM` }),
          ag ? af().h('dt', {}, 'Agent') : null,
          ag ? af().h('dd', { text: `${ag.name} (${(ag.tools || []).join(', ')})` }) : null)));

      const gwRules = Array.isArray(gw.egress) ? gw.egress : [];
      cards.push(af().h('div', { class: 'rt-card' },
        af().h('div', { class: 'rt-card-title', text: `AX Gateway Policy (${gw.name || th.axGateway || 'none'})` }),
        gwRules.length
          ? af().h('div', { class: 'rt-egress-list' }, ...gwRules.map((r) => {
            const hasCred = Array.isArray(r.replaceHeaders) && r.replaceHeaders.length > 0;
            return af().h('div', { class: 'rt-egress-row' },
              af().h('span', { class: 'rt-egress-host', text: (r.hostnames || []).join(', ') }),
              hasCred ? af().h('span', { class: 'cred-inject-badge', text: 'Envoy ate-secret://' }) : af().h('span', { class: 'tool-tag', text: 'HTTPS allow' }));
          }))
          : af().h('p', { class: 'ws-muted-small', text: 'No gateway egress rules loaded.' })));

      cards.push(af().h('div', { class: 'rt-card' },
        af().h('div', { class: 'rt-card-title', text: 'Live Envoy Egress Audit (atenet-egress)' }),
        egress.length
          ? af().h('div', { class: 'rt-egress-list' }, ...egress.slice(0, 15).map((e) => af().h('div', { class: 'rt-egress-row' },
            af().h('span', { class: 'rt-egress-host', text: `${e.sni || e.authority || '—'} ${e.path || ''}`.trim() }),
            af().h('span', { class: `egress-pill ${e.allowed ? 'allow' : 'deny'}`, text: `${e.status || e.flags || (e.allowed ? 'OK' : 'DENY')}` }))))
          : af().h('p', { class: 'ws-muted-small', text: 'No recent Envoy egress events for this actor.' })));

      box.replaceChildren(...cards);
    } catch (err) {
      box.replaceChildren(af().h('p', { class: 'form-error', text: err.message }));
    }
  }

  async function loadAdminProviders() {
    const box = $('#admin-providers-list');
    box.replaceChildren(af().h('p', { class: 'ws-muted-small', text: 'Loading providers…' }));
    try {
      const list = await af().api('/api/admin/providers');
      if (!list.length) {
        box.replaceChildren(af().h('p', { class: 'ws-muted-small', text: 'No providers configured yet.' }));
        return;
      }
      box.replaceChildren(...list.map((p) => af().h('div', { class: 'provider-row' },
        af().h('div', { class: 'provider-meta' },
          af().h('div', { class: 'provider-top' },
            af().h('strong', { text: p.name }),
            af().h('span', { class: 'pill', 'data-status': p.enabled ? 'completed' : 'failed', text: p.enabled ? 'enabled' : 'disabled' }),
            af().h('code', { text: p.kind }),
            af().h('span', { class: 'count-pill', text: p.source })),
          af().h('small', { text: `${p.baseUrl} · models: ${(p.models || []).join(', ') || '—'}` })),
        af().h('div', { class: 'provider-actions' },
          af().h('button', {
            type: 'button',
            class: 'btn ghost small',
            on: {
              click: async () => {
                try {
                  const res = await af().api(`/api/admin/providers/${encodeURIComponent(p.id)}/test`, { method: 'POST' });
                  af().showToast(`Provider ${p.name} OK: ${res.output || 'connected'}`, 'success');
                } catch (err) {
                  af().showToast(`Test failed: ${err.message}`, 'error');
                }
              },
            },
          }, 'Test'),
          !p.readOnly ? af().h('button', {
            type: 'button',
            class: 'btn ghost small',
            on: {
              click: async () => {
                try {
                  await af().api(`/api/admin/providers/${encodeURIComponent(p.id)}`, {
                    method: 'PATCH',
                    body: JSON.stringify({ enabled: !p.enabled }),
                  });
                  await loadAdminProviders();
                  await loadModels();
                } catch (err) {
                  af().showToast(err.message, 'error');
                }
              },
            },
          }, p.enabled ? 'Disable' : 'Enable') : null,
          !p.readOnly ? af().h('button', {
            type: 'button',
            class: 'btn ghost small danger-text',
            on: {
              click: async () => {
                if (!window.confirm(`Delete provider "${p.name}"?`)) return;
                try {
                  await af().api(`/api/admin/providers/${encodeURIComponent(p.id)}`, { method: 'DELETE' });
                  await loadAdminProviders();
                  await loadModels();
                } catch (err) {
                  af().showToast(err.message, 'error');
                }
              },
            },
          }, 'Delete') : null))));
    } catch (err) {
      box.replaceChildren(af().h('p', { class: 'form-error', text: err.message }));
    }
  }

  function bindWorkspaceEvents() {
    $$('#ws-mobile-nav .ws-mobile-btn').forEach((b) => {
      b.addEventListener('click', () => setMobilePane(b.dataset.mobilePane));
    });
    $('#ws-search').addEventListener('input', (e) => {
      ws.search = e.target.value;
      renderThreadList();
    });
    $('#ws-new-btn').addEventListener('click', () => {
      $('#ws-new-form').hidden = !$('#ws-new-form').hidden;
    });
    $('#ws-new-cancel').addEventListener('click', () => { $('#ws-new-form').hidden = true; });
    $('#ws-new-agent').addEventListener('change', (e) => {
      const ag = ws.agents.find((a) => a.id === e.target.value);
      if (!ag) return;
      $('#ws-new-engine').value = ag.engine || 'builtin';
      if (ag.model && ws.models.some((m) => m.id === ag.model)) {
        $('#ws-new-model').value = ag.model;
      }
    });
    $('#ws-new-form').addEventListener('submit', async (ev) => {
      ev.preventDefault();
      try {
        const created = await af().api('/api/threads', {
          method: 'POST',
          body: JSON.stringify({
            agentId: $('#ws-new-agent').value || '',
            title: $('#ws-new-title').value.trim(),
            engine: $('#ws-new-engine').value,
            model: $('#ws-new-model').value,
          }),
        });
        $('#ws-new-title').value = '';
        $('#ws-new-agent').value = '';
        $('#ws-new-form').hidden = true;
        await loadThreads();
        await selectThread(created.id);
        setMobilePane('chat');
      } catch (err) {
        af().showToast(err.message, 'error');
      }
    });
    $('#ws-refresh-btn').addEventListener('click', () => loadThreads());
    $('#ws-rename-btn').addEventListener('click', async () => {
      if (!ws.selectedId) return;
      const next = window.prompt('Rename thread:', ws.selected ? ws.selected.title : '');
      if (!next || !next.trim()) return;
      try {
        const updated = await af().api(`/api/threads/${encodeURIComponent(ws.selectedId)}`, {
          method: 'PATCH',
          body: JSON.stringify({ title: next.trim() }),
        });
        ws.selected = updated;
        $('#ws-chat-title').textContent = updated.title;
        await loadThreads();
      } catch (err) {
        af().showToast(err.message, 'error');
      }
    });
    $('#ws-sandbox-toggle').addEventListener('click', async () => {
      if (!ws.selectedId || !ws.selected) return;
      const act = ws.selected.sandboxState === 'running' ? 'suspend' : 'wake';
      try {
        const updated = await af().api(`/api/threads/${encodeURIComponent(ws.selectedId)}/${act}`, { method: 'POST' });
        ws.selected = updated;
        updateSandboxPill(updated.sandboxState);
        await loadThreads();
        af().showToast(`Sandbox ${updated.sandboxState}.`, 'success');
      } catch (err) {
        af().showToast(err.message, 'error');
      }
    });
    $('#ws-engine-select').addEventListener('change', updateModelBanner);
    $('#ws-composer').addEventListener('submit', sendPrompt);
    $('#ws-prompt').addEventListener('keydown', (e) => {
      if ((e.metaKey || e.ctrlKey) && e.key === 'Enter') {
        e.preventDefault();
        sendPrompt();
      }
    });
    $('#ws-stop-btn').addEventListener('click', async () => {
      if (!ws.selectedId) return;
      try {
        await af().api(`/api/threads/${encodeURIComponent(ws.selectedId)}/cancel`, { method: 'POST' });
      } catch (err) {
        af().showToast(err.message, 'error');
      }
    });

    $('#wb-tab-files').addEventListener('click', () => switchWorkbenchTab('files'));
    $('#wb-tab-preview').addEventListener('click', () => switchWorkbenchTab('preview'));
    $('#wb-tab-runtime').addEventListener('click', () => switchWorkbenchTab('runtime'));
    $('#wb-runtime-refresh').addEventListener('click', loadRuntimePane);
    $('#wb-refresh-files-btn').addEventListener('click', loadFiles);
    $('#wb-new-file-btn').addEventListener('click', () => {
      if (!ws.selectedId) return af().showToast('Select or create a thread first.', 'error');
      $('#wb-new-file-form').hidden = !$('#wb-new-file-form').hidden;
    });
    $('#wb-new-file-cancel').addEventListener('click', () => { $('#wb-new-file-form').hidden = true; });
    $('#wb-new-file-form').addEventListener('submit', async (ev) => {
      ev.preventDefault();
      if (!ws.selectedId) return;
      const filePath = $('#wb-new-file-path').value.trim();
      if (!filePath) return;
      try {
        const enc = filePath.split('/').map(encodeURIComponent).join('/');
        await af().api(`/api/threads/${encodeURIComponent(ws.selectedId)}/files/${enc}`, {
          method: 'POST',
          body: JSON.stringify({ content: '' }),
        });
        $('#wb-new-file-path').value = '';
        $('#wb-new-file-form').hidden = true;
        await loadFiles();
        await openFile(filePath);
      } catch (err) {
        af().showToast(err.message, 'error');
      }
    });
    $('#wb-editor').addEventListener('input', () => {
      $('#wb-dirty').hidden = $('#wb-editor').value === ws.savedContent;
    });
    $('#wb-editor').addEventListener('keydown', (e) => {
      if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === 's') {
        e.preventDefault();
        saveOpenFile();
      } else if (e.key === 'Tab') {
        e.preventDefault();
        const el = e.target;
        const start = el.selectionStart;
        el.value = el.value.slice(0, start) + '  ' + el.value.slice(el.selectionEnd);
        el.selectionStart = el.selectionEnd = start + 2;
      }
    });
    $('#wb-save-btn').addEventListener('click', saveOpenFile);
    $('#wb-delete-btn').addEventListener('click', deleteOpenFile);

    $$('.wb-vp-btn').forEach((btn) => {
      btn.addEventListener('click', () => {
        ws.viewport = btn.dataset.vp;
        $$('.wb-vp-btn').forEach((b) => b.setAttribute('aria-pressed', b.dataset.vp === ws.viewport ? 'true' : 'false'));
        $('#wb-preview-stage').className = `wb-preview-stage vp-${ws.viewport}`;
      });
    });
    $('#wb-preview-refresh').addEventListener('click', () => syncPreview(true));
    $$('.ws-starter-chip').forEach((chip) => {
      chip.addEventListener('click', () => {
        $('#ws-prompt').value = chip.dataset.prompt || '';
        $('#ws-prompt').focus();
      });
    });

    $('#admin-provider-form').addEventListener('submit', async (ev) => {
      ev.preventDefault();
      const models = $('#prov-models').value.split(',').map((s) => s.trim()).filter(Boolean);
      try {
        await af().api('/api/admin/providers', {
          method: 'POST',
          body: JSON.stringify({
            name: $('#prov-name').value.trim(),
            kind: $('#prov-kind').value,
            baseUrl: $('#prov-baseurl').value.trim(),
            apiKey: $('#prov-apikey').value.trim(),
            models,
            enabled: $('#prov-enabled').checked,
          }),
        });
        $('#admin-provider-form').reset();
        $('#prov-enabled').checked = true;
        af().showToast('Provider added.', 'success');
        await loadAdminProviders();
        await loadModels();
      } catch (err) {
        af().showToast(err.message, 'error');
      }
    });
  }

  window.AFWorkspace = {
    onLogin() {
      loadModels();
      loadAgentsForWorkspace();
      loadThreads({ selectFirst: true });
    },
    onLogout() {
      clearThreadSelection();
      ws.threads = [];
      ws.agents = [];
      renderThreadList();
      renderAgentOptions();
    },
    loadThreads,
    selectThread,
    loadModels,
    setAgents(list) {
      ws.agents = Array.isArray(list) ? list : [];
      renderAgentOptions();
    },
    getModels() { return ws.models; },
    loadAdminProviders,
  };

  bindWorkspaceEvents();
  if (af() && af().state && af().state.user) {
    window.AFWorkspace.onLogin(af().state.user);
  }
})();
