/* AgentForge console — session cookie auth, API keys, ledger, inline editing, and AI follow-ups. */
(() => {
  'use strict';

  const ACTIVE = new Set(['queued', 'running']);
  const $ = (sel, root = document) => root.querySelector(sel);
  const $$ = (sel, root = document) => Array.from(root.querySelectorAll(sel));

  const state = {
    user: null,
    authMode: 'login',
    providers: { emailPassword: true, github: false },
    templates: [],
    selectedTemplateId: null,
    jobs: [],
    jobsLoaded: false,
    selectedJobId: null,
    selectedJob: null,
    eventSource: null,
    jobsSeq: 0,
    detailSeq: 0,
    submitting: false,
    adminOpen: false,
    adminTab: 'users',
    adminJobStatus: '',
    mobileTab: 'compose',
    mode: 'workspace',
  };
  let detailRefs = null;

  function h(tag, attrs = {}, ...kids) {
    const node = document.createElement(tag);
    for (const [key, value] of Object.entries(attrs)) {
      if (value == null || value === false) continue;
      if (key === 'class') node.className = value;
      else if (key === 'text') node.textContent = value;
      else if (key === 'on') for (const [ev, fn] of Object.entries(value)) node.addEventListener(ev, fn);
      else if (key.startsWith('on') && typeof value === 'function') node.addEventListener(key.slice(2), value);
      else node.setAttribute(key, value === true ? '' : value);
    }
    for (const kid of kids.flat(Infinity)) {
      if (kid == null || kid === false) continue;
      node.append(kid.nodeType ? kid : document.createTextNode(String(kid)));
    }
    return node;
  }

  const isActive = (status) => ACTIVE.has(status);

  function fmtDuration(sec) {
    const n = Number(sec);
    if (!Number.isFinite(n) || n < 0) return '—';
    const s = Math.round(n);
    if (s < 60) return `${s}s`;
    const m = Math.floor(s / 60);
    if (m < 60) return `${m}m ${s % 60}s`;
    return `${Math.floor(m / 60)}h ${m % 60}m`;
  }

  function durationOf(job) {
    if (job.durationSec != null && job.durationSec !== '') return fmtDuration(job.durationSec);
    const start = Date.parse(job.startedAt || job.createdAt);
    if (Number.isNaN(start)) return '—';
    const end = job.finishedAt ? Date.parse(job.finishedAt) : isActive(job.status) ? Date.now() : NaN;
    return Number.isFinite(end) ? fmtDuration((end - start) / 1000) : '—';
  }

  function fmtDate(value) {
    if (!value) return '—';
    const d = new Date(value);
    return Number.isNaN(d.getTime()) ? '—' : d.toLocaleString([], { month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit' });
  }

  function paintPill(node, status) {
    const s = status || 'queued';
    node.dataset.status = s;
    node.textContent = s;
  }

  function snippet(value, max = 180) {
    return String(value || '').replace(/\s+/g, ' ').trim().slice(0, max);
  }

  function hasIndex(files) {
    return Array.isArray(files) && files.some((f) => {
      const p = String(f).replace(/^\.\//, '');
      return p === 'index.html' || p.endsWith('/index.html');
    });
  }

  const previewUrl = (id) => `/jobs/${encodeURIComponent(id)}/preview/index.html`;
  const downloadUrl = (id) => `/jobs/${encodeURIComponent(id)}/download`;

  async function api(path, options = {}) {
    const headers = new Headers(options.headers || {});
    if (options.body && !headers.has('Content-Type')) headers.set('Content-Type', 'application/json');
    const res = await fetch(path, { ...options, headers, credentials: 'same-origin', cache: 'no-store' });
    let data = null;
    const type = res.headers.get('content-type') || '';
    try { data = type.includes('json') ? await res.json() : await res.text(); } catch (_) { /* empty */ }
    if (!res.ok) {
      if (res.status === 401 && !options.skipAuthReset && state.user) {
        enterLoggedOut();
      }
      const detail = data && typeof data === 'object' ? data.error || data.message : typeof data === 'string' ? data.trim() : '';
      const err = new Error(detail || `Request failed (${res.status})`);
      err.status = res.status;
      throw err;
    }
    return data;
  }

  let lastToast = { msg: '', at: 0 };
  let toastTimer = 0;
  function showToast(message, kind = '') {
    const now = Date.now();
    if (message === lastToast.msg && now - lastToast.at < 1500) return;
    lastToast = { msg: message, at: now };
    const node = $('#toast');
    node.textContent = message;
    node.className = `toast show ${kind}`.trim();
    clearTimeout(toastTimer);
    toastTimer = setTimeout(() => { node.className = 'toast'; }, 4200);
  }

  function setCredits(credits) {
    const n = Number(credits);
    const known = credits != null && Number.isFinite(n);
    $('#credit-count').textContent = known ? String(n) : '—';
    $('#credit-label').textContent = known && n === 1 ? 'credit' : 'credits';
    $('#credit-badge').classList.toggle('is-low', known && n <= 0);
  }

  function hideBootLoader() {
    const loader = $('#boot-loader');
    if (loader) loader.hidden = true;
  }

  function setMobileTab(tab) {
    if (tab !== 'compose' && tab !== 'jobs' && tab !== 'detail') tab = 'compose';
    state.mobileTab = tab;
    $('#main').setAttribute('data-mobile-tab', tab);
    $$('#mobile-nav .mobile-nav-btn').forEach((btn) => {
      btn.setAttribute('aria-selected', btn.dataset.mobileTab === tab ? 'true' : 'false');
    });
  }

  function currentTheme() {
    return document.documentElement.dataset.theme === 'dark' ? 'dark' : 'light';
  }

  function applyTheme(theme, { persist = false } = {}) {
    const t = theme === 'dark' ? 'dark' : 'light';
    document.documentElement.dataset.theme = t;
    const btn = $('#theme-toggle-btn');
    if (btn) {
      const isDark = t === 'dark';
      const label = isDark ? 'Switch to light mode' : 'Switch to dark mode';
      btn.setAttribute('aria-pressed', isDark ? 'true' : 'false');
      btn.setAttribute('title', label);
      btn.setAttribute('aria-label', label);
    }
    if (persist) {
      try { localStorage.setItem('af_theme', t); } catch (_) { /* ignore */ }
    }
  }

  function initTheme() {
    applyTheme(currentTheme());
  }

  function closeAccountDropdown() {
    const dd = $('#account-dropdown');
    const btn = $('#account-menu-btn');
    if (dd) dd.hidden = true;
    if (btn) btn.setAttribute('aria-expanded', 'false');
  }

  function toggleAccountDropdown() {
    const dd = $('#account-dropdown');
    const btn = $('#account-menu-btn');
    if (!dd || !btn) return;
    const open = dd.hidden;
    dd.hidden = !open;
    btn.setAttribute('aria-expanded', open ? 'true' : 'false');
    if (open) closeMobileDrawer();
  }

  function closeMobileDrawer() {
    const drawer = $('#mobile-drawer');
    const btn = $('#nav-drawer-btn');
    if (drawer) drawer.hidden = true;
    if (btn) btn.setAttribute('aria-expanded', 'false');
  }

  function toggleMobileDrawer() {
    const drawer = $('#mobile-drawer');
    const btn = $('#nav-drawer-btn');
    if (!drawer || !btn) return;
    const open = drawer.hidden;
    drawer.hidden = !open;
    btn.setAttribute('aria-expanded', open ? 'true' : 'false');
    if (open) closeAccountDropdown();
  }

  function syncNavActiveState() {
    const adminActive = !!state.adminOpen;
    const agentsActive = !adminActive && state.mode === 'agents';
    const wsActive = !adminActive && state.mode === 'workspace';
    const infraActive = !adminActive && state.mode === 'infra';
    const jobsActive = !adminActive && state.mode === 'jobs';

    const setPressed = (el, active) => {
      if (el) el.setAttribute('aria-pressed', active ? 'true' : 'false');
    };
    setPressed($('#mode-agents-btn'), agentsActive);
    setPressed($('#mode-workspace-btn'), wsActive);
    setPressed($('#mode-infra-btn'), infraActive);
    setPressed($('#mode-jobs-btn'), jobsActive);
    setPressed($('#admin-btn'), adminActive);
    setPressed($('[data-drawer-mode="agents"]'), agentsActive);
    setPressed($('[data-drawer-mode="workspace"]'), wsActive);
    setPressed($('[data-drawer-mode="infra"]'), infraActive);
    setPressed($('[data-drawer-mode="jobs"]'), jobsActive);
    setPressed($('#drawer-admin-btn'), adminActive);
  }

  function setConsoleMode(mode) {
    if (mode !== 'agents' && mode !== 'workspace' && mode !== 'infra' && mode !== 'jobs') mode = 'workspace';
    state.mode = mode;
    syncNavActiveState();
    closeMobileDrawer();
    if (!state.user || state.adminOpen) return;
    $('#agents-view').hidden = mode !== 'agents';
    $('#workspace-view').hidden = mode !== 'workspace';
    $('#infra-view').hidden = mode !== 'infra';
    $('#main').hidden = mode !== 'jobs';
    if (window.AFPlatform && window.AFPlatform.onModeChange) {
      window.AFPlatform.onModeChange(mode);
    }
  }

  function enterLoggedOut() {
    hideBootLoader();
    closeStream();
    closeAccountDropdown();
    closeMobileDrawer();
    state.user = null;
    state.adminOpen = false;
    state.jobs = [];
    state.jobsLoaded = false;
    state.selectedJobId = null;
    state.selectedJob = null;
    clearDetail();
    document.body.classList.remove('modal-open');
    $('#user-bar').hidden = true;
    $('#admin-btn').hidden = true;
    const drawerAdminBtn = $('#drawer-admin-btn');
    if (drawerAdminBtn) drawerAdminBtn.hidden = true;
    const drawerBtn = $('#nav-drawer-btn');
    if (drawerBtn) drawerBtn.hidden = true;
    $('#admin-view').hidden = true;
    $('#agents-view').hidden = true;
    $('#workspace-view').hidden = true;
    $('#infra-view').hidden = true;
    $('#main').hidden = true;
    $('#account-modal').hidden = true;
    $('#auth-view').hidden = false;
    if (window.AFWorkspace) window.AFWorkspace.onLogout();
  }

  function enterLoggedIn(user) {
    const firstLogin = !state.user;
    hideBootLoader();
    state.user = user;
    $('#auth-view').hidden = true;
    $('#user-bar').hidden = false;
    const isAdmin = user.role === 'admin';
    $('#admin-btn').hidden = !isAdmin;
    const drawerAdminBtn = $('#drawer-admin-btn');
    if (drawerAdminBtn) drawerAdminBtn.hidden = !isAdmin;
    const drawerBtn = $('#nav-drawer-btn');
    if (drawerBtn) drawerBtn.hidden = false;
    $('#admin-view').hidden = !state.adminOpen;
    setConsoleMode(state.mode);
    const fullIdentity = user.email || user.name || 'Signed in';
    $('#user-identity').textContent = fullIdentity;
    const drawerIdentity = $('#drawer-identity');
    if (drawerIdentity) drawerIdentity.textContent = fullIdentity;
    const shortName = user.name || (user.email ? user.email.split('@')[0] : 'Account');
    const nameShortEl = $('#user-name-short');
    if (nameShortEl) nameShortEl.textContent = shortName;
    const avatarEl = $('#user-avatar');
    if (avatarEl) avatarEl.textContent = (shortName || 'U').trim().charAt(0).toUpperCase() || 'U';
    const roleBadgeEl = $('#user-role-badge');
    if (roleBadgeEl) roleBadgeEl.textContent = user.role || 'user';
    setCredits(user.credits);
    const storageLabel = user.storageBackend ? ` · storage ${user.storageBackend}` : '';
    $('#jobs-tenant').textContent = `atespace ${user.atespace || 'default'}${storageLabel}`;
    syncNavActiveState();
    if (firstLogin && window.AFWorkspace) window.AFWorkspace.onLogin(user);
    if (firstLogin && window.AFPlatform) window.AFPlatform.onLogin(user);
  }

  function setAuthMode(mode) {
    state.authMode = mode;
    const isReg = mode === 'register';
    $('#tab-login').setAttribute('aria-selected', isReg ? 'false' : 'true');
    $('#tab-register').setAttribute('aria-selected', isReg ? 'true' : 'false');
    $('#auth-title').textContent = isReg ? 'Create account' : 'Sign in';
    $('#auth-submit-label').textContent = isReg ? 'Create account' : 'Sign in';
    $('#auth-name-wrap').hidden = !isReg;
    $('#auth-password').setAttribute('autocomplete', isReg ? 'new-password' : 'current-password');
    $('#auth-error').hidden = true;
  }

  async function handleAuthSubmit(event) {
    event.preventDefault();
    const email = $('#auth-email').value.trim();
    const password = $('#auth-password').value;
    const name = $('#auth-name').value.trim();
    $('#auth-error').hidden = true;
    const endpoint = state.authMode === 'register' ? '/api/auth/register' : '/api/auth/login';
    const payload = state.authMode === 'register' ? { email, password, name } : { email, password };
    $('#auth-submit').disabled = true;
    try {
      await api(endpoint, { method: 'POST', body: JSON.stringify(payload), skipAuthReset: true });
      $('#auth-password').value = '';
      await bootstrapSession();
    } catch (err) {
      $('#auth-error').textContent = err.message;
      $('#auth-error').hidden = false;
    } finally {
      $('#auth-submit').disabled = false;
    }
  }

  async function logout() {
    try {
      await api('/api/auth/logout', { method: 'POST', skipAuthReset: true });
    } catch (_) { /* ignore */ }
    enterLoggedOut();
    showToast('Signed out.');
  }

  function currentTemplate() {
    return state.templates.find((t) => t.id === state.selectedTemplateId) || null;
  }

  function clearDetail() {
    detailRefs = null;
    const body = $('#detail-body');
    body.hidden = true;
    body.replaceChildren();
    showDetailMessage('Select a job', 'Status, live logs, and exported artifacts appear here.');
  }

  function showDetailMessage(title, text) {
    $('#detail-body').hidden = true;
    const empty = $('#detail-empty');
    empty.hidden = false;
    empty.querySelector('.empty-title').textContent = title;
    empty.querySelector('p:last-child').textContent = text;
  }

  async function loadMe() {
    try {
      const me = await api('/api/me');
      if (!me) return null;
      enterLoggedIn(me);
      return me;
    } catch (err) {
      if (err.status === 401) {
        enterLoggedOut();
        return null;
      }
      showToast(`Could not load account: ${err.message}`, 'error');
      return null;
    }
  }

  async function loadProviders() {
    try {
      const p = await api('/api/auth/providers', { skipAuthReset: true });
      if (p) {
        state.providers = p;
        $('#github-oauth-wrap').hidden = !p.github;
      }
    } catch (_) { /* default false */ }
  }

  async function bootstrapSession() {
    const me = await loadMe();
    if (!me) return;
    await Promise.allSettled([loadTemplates(), loadJobs()]);
  }

  async function loadTemplates() {
    try {
      const list = await api('/api/templates');
      state.templates = Array.isArray(list) ? list.filter((t) => t && t.id) : [];
      if (!state.templates.some((t) => t.id === state.selectedTemplateId)) {
        state.selectedTemplateId = state.templates.length ? state.templates[0].id : null;
      }
      renderTemplates();
      renderFields();
      updateSubmitCost();
    } catch (err) {
      $('#template-list').replaceChildren(h('p', { class: 'form-error' }, err.message));
    }
  }

  function renderTemplates() {
    const list = $('#template-list');
    list.replaceChildren();
    if (!state.templates.length) {
      list.append(h('p', { class: 'preview-hint' }, 'No templates available.'));
      return;
    }
    for (const t of state.templates) {
      const selected = t.id === state.selectedTemplateId;
      const cost = Number(t.creditCost) || 0;
      list.append(h('button', {
        type: 'button', class: 'template-card', role: 'radio', 'aria-checked': selected ? 'true' : 'false',
        on: { click: () => selectTemplate(t.id) },
      },
        h('span', { class: 't-name' }, t.name || t.id, h('span', { class: 't-cost' }, `${cost} ${cost === 1 ? 'credit' : 'credits'}`)),
        h('span', { class: 't-desc' }, t.description || '')
      ));
    }
  }

  function selectTemplate(id) {
    if (state.selectedTemplateId === id) return;
    state.selectedTemplateId = id;
    $('#form-error').hidden = true;
    renderTemplates();
    renderFields();
    updateSubmitCost();
  }

  function renderFields() {
    const box = $('#dynamic-fields');
    box.replaceChildren();
    const t = currentTemplate();
    if (!t) return;
    const fields = Array.isArray(t.fields) ? t.fields : [];
    if (!fields.length) {
      box.append(h('p', { class: 'preview-hint' }, 'This template takes no inputs.'));
      return;
    }
    fields.forEach((f, i) => {
      const name = f.name || `field${i}`;
      const id = `field-${i}-${name.replace(/[^a-zA-Z0-9_-]/g, '')}`;
      const big = /prompt|description|brief|instructions/i.test(name);
      const input = h(big ? 'textarea' : 'input', {
        id, 'data-field': name,
        placeholder: f.placeholder || '',
        required: !!f.required,
        autocomplete: 'off',
        spellcheck: big ? 'true' : 'false',
        ...(big ? {} : { type: name === 'repoUrl' ? 'url' : 'text' }),
      });
      box.append(h('div', { class: 'field' },
        h('label', { for: id }, f.label || name, f.required ? h('span', { class: 'req' }, 'required') : null),
        input
      ));
    });
  }

  function updateSubmitCost() {
    const t = currentTemplate();
    const cost = t ? Number(t.creditCost) || 0 : null;
    $('#submit-cost').textContent = cost == null ? '—' : `${cost} ${cost === 1 ? 'credit' : 'credits'}`;
    $('#submit-btn').disabled = state.submitting || !t;
  }

  function formError(message) {
    const box = $('#form-error');
    box.textContent = message;
    box.hidden = false;
  }

  async function submitJob(event) {
    event.preventDefault();
    if (state.submitting) return;
    const t = currentTemplate();
    $('#form-error').hidden = true;
    if (!t) return formError('Choose a template first.');
    const values = {};
    $$('#dynamic-fields [data-field]').forEach((el) => { values[el.dataset.field] = el.value.trim(); });
    const missing = (t.fields || []).filter((f) => f.required && !values[f.name]).map((f) => f.label || f.name);
    if (missing.length) return formError(`Required: ${missing.join(', ')}`);
    let prompt = values.prompt || '';
    if (!prompt) {
      prompt = (t.fields || [])
        .filter((f) => f.name !== 'repoUrl' && values[f.name])
        .map((f) => `${f.label || f.name}: ${values[f.name]}`).join('\n');
    }
    if (!prompt) return formError('Enter a prompt for the agent.');
    state.submitting = true;
    updateSubmitCost();
    const label = $('#submit-btn span');
    const oldLabel = label.textContent;
    label.textContent = 'Submitting…';
    try {
      const job = await api('/api/jobs', { method: 'POST', body: JSON.stringify({ templateId: t.id, prompt, repoUrl: values.repoUrl || '' }) });
      if (job && job.id) {
        $$('#dynamic-fields [data-field]').forEach((el) => { el.value = ''; });
        mergeJob(job);
        renderJobs();
        selectJob(job.id);
        showToast(`Job ${job.id} queued.`, 'success');
      }
      loadMe();
      loadJobs({ silent: true });
    } catch (err) {
      formError(err.message);
      showToast(`Submit failed: ${err.message}`, 'error');
    } finally {
      state.submitting = false;
      label.textContent = oldLabel;
      updateSubmitCost();
    }
  }

  function mergeJob(job) {
    if (!job || job.id == null) return;
    const i = state.jobs.findIndex((j) => j.id === job.id);
    const merged = i === -1 ? job : { ...state.jobs[i], ...job };
    if (i === -1) state.jobs.push(merged);
    else state.jobs[i] = merged;
    if (state.selectedJobId === job.id) state.selectedJob = merged;
  }

  async function loadJobs({ silent = false } = {}) {
    const seq = ++state.jobsSeq;
    const list = $('#job-list');
    if (!silent) list.setAttribute('aria-busy', 'true');
    try {
      const data = await api('/api/jobs');
      if (seq !== state.jobsSeq) return;
      const seen = new Set();
      state.jobs = (Array.isArray(data) ? data : []).filter((j) => {
        if (!j || j.id == null || seen.has(j.id)) return false;
        seen.add(j.id);
        return true;
      });
      state.jobsLoaded = true;
      renderJobs();
    } catch (err) {
      if (!silent && err.status !== 401) {
        showToast(`Could not load jobs: ${err.message}`, 'error');
      }
    } finally {
      if (seq === state.jobsSeq) list.removeAttribute('aria-busy');
    }
  }

  function renderJobs() {
    const jobs = [...state.jobs].sort((a, b) => (Date.parse(b.createdAt) || 0) - (Date.parse(a.createdAt) || 0));
    const frag = document.createDocumentFragment();
    for (const job of jobs) frag.append(jobCard(job));
    $('#job-list').replaceChildren(frag);
    $('#jobs-count').textContent = String(jobs.length);
    const mCount = $('#mobile-jobs-count');
    if (mCount) mCount.textContent = String(jobs.length);
    $('#jobs-empty').hidden = !(state.jobsLoaded && jobs.length === 0);
  }

  function jobCard(job) {
    const pill = h('span', { class: 'pill' });
    paintPill(pill, job.status);
    return h('li', {},
      h('button', {
        type: 'button', class: 'job-card', 'data-job-id': job.id,
        'aria-current': job.id === state.selectedJobId ? 'true' : null,
        title: job.prompt || '',
        on: { click: () => selectJob(job.id) },
      },
        h('span', { class: 'job-card-top' },
          h('span', { class: 'job-id', text: job.id }),
          pill),
        h('span', { class: 'job-prompt', text: snippet(job.prompt) || '(no prompt)' }),
        h('span', { class: 'job-meta' },
          h('span', { class: 'job-template', text: job.templateId || '—' }),
          job.parentJobId ? h('span', { class: 'job-lineage', text: '↳ edit' }) : null,
          h('span', { class: 'job-duration', text: durationOf(job) }))
      ));
  }

  function updateSelection() {
    $$('#job-list .job-card').forEach((btn) => {
      if (btn.dataset.jobId === state.selectedJobId) btn.setAttribute('aria-current', 'true');
      else btn.removeAttribute('aria-current');
    });
  }

  function updateJobCard(job) {
    $$('#job-list .job-card').forEach((btn) => {
      if (btn.dataset.jobId !== job.id) return;
      paintPill($('.pill', btn), job.status);
      $('.job-duration', btn).textContent = durationOf(job);
    });
  }

  function selectJob(id) {
    if (!id) return;
    const same = state.selectedJobId === id && detailRefs && detailRefs.id === id;
    state.selectedJobId = id;
    state.selectedJob = state.jobs.find((j) => j.id === id) || null;
    updateSelection();
    if (window.innerWidth <= 900) {
      setMobileTab('detail');
      window.scrollTo({ top: 0, behavior: 'smooth' });
    }
    closeStream();
    if (!same) {
      if (state.selectedJob) renderDetail(state.selectedJob, Array.isArray(state.selectedJob.logs) ? state.selectedJob.logs : []);
      else showDetailMessage('Loading job', 'Fetching status and logs…');
    }
    loadJobDetail(id);
  }

  async function loadJobDetail(id, { silent = false } = {}) {
    const seq = ++state.detailSeq;
    try {
      const job = await api(`/api/jobs/${encodeURIComponent(id)}`);
      if (seq !== state.detailSeq || state.selectedJobId !== id) return;
      const logs = Array.isArray(job.logs) ? job.logs : [];
      mergeJob(job);
      const merged = state.jobs.find((j) => j.id === id) || job;
      state.selectedJob = merged;
      renderDetail(merged, logs);
      if (isActive(merged.status)) {
        if (!state.eventSource) openStream(id);
      } else {
        closeStream();
      }
    } catch (err) {
      if (seq !== state.detailSeq || state.selectedJobId !== id) return;
      if (!silent && err.status !== 401) {
        showDetailMessage('Could not load job', err.message);
        showToast(`Could not load job: ${err.message}`, 'error');
      }
    }
  }

  function renderDetail(job, logs) {
    if (detailRefs && detailRefs.id === job.id) {
      updateDetail(job, logs);
      return;
    }
    const refs = buildDetailShell(job);
    detailRefs = refs;
    const body = $('#detail-body');
    body.hidden = false;
    body.replaceChildren(refs.root);
    $('#detail-empty').hidden = true;
    updateDetail(job, logs);
  }

  function buildDetailShell(job) {
    const status = h('span', { class: 'pill lg' });
    const started = h('span', { text: fmtDate(job.startedAt || job.createdAt) });
    const duration = h('span', { text: durationOf(job) });
    const openLink = h('a', { class: 'btn link', target: '_blank', rel: 'noopener', href: '#' }, 'Open Preview');
    const downloadLink = h('a', { class: 'btn link subtle', href: '#' }, 'Download .tar.gz');
    const errorSlot = h('div');
    errorSlot.hidden = true;
    const task = h('dd', { class: 'mono' }, '—');
    const credits = h('dd', {}, '—');
    const created = h('dd', {}, '—');
    const finished = h('dd', {}, '—');
    const live = h('span', { class: 'live' }, 'live');
    const lineCount = h('span', { class: 'aside' });
    const log = h('pre', { class: 'log', role: 'log', 'aria-live': 'off', tabindex: '0' });
    const filesBox = h('div', { class: 'files' });
    const filesHint = h('p', { class: 'preview-hint' }, 'No exported files yet.');
    const editorPath = h('span', { class: 'file-editor-path' });
    const editorDirty = h('span', { class: 'file-editor-dirty', hidden: true }, 'unsaved');
    const editorSave = h('button', { type: 'button', class: 'btn primary small' }, 'Save');
    const editorClose = h('button', { type: 'button', class: 'btn ghost small' }, 'Close');
    const editorArea = h('textarea', { class: 'file-editor-input', spellcheck: 'false', 'aria-label': 'File content' });
    const editorWrap = h('div', { class: 'file-editor', hidden: true },
      h('div', { class: 'file-editor-bar' },
        editorPath,
        editorDirty,
        h('div', { class: 'file-editor-actions' }, editorSave, editorClose)),
      editorArea);

    const summaryEl = h('div', { class: 'summary-block' });
    const summaryWrap = h('section', {},
      h('div', { class: 'section-label' }, h('h3', {}, 'Summary')),
      summaryEl);
    summaryWrap.hidden = true;
    const previewMount = h('div');
    const previewSection = h('section', {},
      h('div', { class: 'section-label' },
        h('h3', {}, 'Live preview'),
        h('span', { class: 'aside' }, 'sandboxed iframe')),
      previewMount);
    previewSection.hidden = true;

    const iterateInput = h('textarea', {
      class: 'iterate-input',
      placeholder: 'Describe changes to make to these files (e.g. change color palette, add a section, fix layout)…',
      spellcheck: 'true',
      'aria-label': 'Follow-up instructions',
    });
    const iterateError = h('p', { class: 'form-error', hidden: true });
    const iterateCost = h('span', { class: 'cost', text: '1 credit' });
    const iterateBtn = h('button', { type: 'submit', class: 'btn primary iterate-btn' },
      h('span', {}, 'Iterate'),
      iterateCost);
    const iterateForm = h('form', { class: 'iterate-form' }, iterateInput, iterateError, iterateBtn);
    const iterateSection = h('section', { class: 'iterate-section', hidden: true },
      h('div', { class: 'section-label' },
        h('h3', {}, 'Iterate with agent'),
        h('span', { class: 'aside' }, 'edits current files · 1 credit')),
      iterateForm);

    const parentBtn = h('button', {
      type: 'button', class: 'inline-link',
      on: { click: () => { if (job.parentJobId) selectJob(job.parentJobId); } },
    }, job.parentJobId || '');
    const parentWrap = h('span', { hidden: !job.parentJobId }, h('span', { class: 'k' }, 'based on '), parentBtn);

    const mobileBackBtn = h('button', {
      type: 'button', class: 'btn ghost small mobile-back-btn',
      on: { click: () => setMobileTab('jobs') },
    }, '← Jobs');

    const head = h('div', { class: 'detail-head' },
      h('div', {},
        mobileBackBtn,
        h('div', { class: 'detail-title' },
          h('h2', { id: 'detail-title', text: job.id }),
          status),
        h('div', { class: 'detail-sub' },
          h('span', {}, h('span', { class: 'k' }, 'template '), h('code', { text: job.templateId || '—' })),
          parentWrap,
          h('span', {}, h('span', { class: 'k' }, 'started '), started),
          h('span', {}, h('span', { class: 'k' }, 'duration '), duration))),
      h('div', { class: 'detail-actions' }, openLink, downloadLink));

    const root = h('div', { class: 'detail-inner' },
      head,
      h('div', { class: 'detail-body' },
        errorSlot,
        h('section', {},
          h('div', { class: 'section-label' }, h('h3', {}, 'Prompt')),
          h('div', { class: 'prompt-block', text: job.prompt || '(no prompt)' })),
        summaryWrap,
        h('dl', { class: 'meta-grid' },
          h('div', { class: 'meta-cell' }, h('dt', {}, 'Agent task'), task),
          h('div', { class: 'meta-cell' }, h('dt', {}, 'Credits charged'), credits),
          h('div', { class: 'meta-cell' }, h('dt', {}, 'Created'), created),
          h('div', { class: 'meta-cell' }, h('dt', {}, 'Finished'), finished)),
        h('section', {},
          h('div', { class: 'section-label' }, h('h3', {}, 'Live log'), lineCount),
          h('div', { class: 'log-wrap' },
            h('div', { class: 'log-bar' },
              h('span', { class: 'dots', 'aria-hidden': 'true' }, h('i'), h('i'), h('i')),
              h('span', { class: 'log-name' }, 'agentforge · run.log'),
              live),
            log)),
        h('section', {},
          h('div', { class: 'section-label' },
            h('h3', {}, 'Exported files'),
            h('span', { class: 'aside' }, 'click a file to edit')),
          filesBox,
          filesHint,
          editorWrap),
        previewSection,
        iterateSection));

    const refs = {
      id: job.id, root, status, started, duration, openLink, downloadLink, errorSlot,
      task, credits, created, finished, live, lineCount, log, filesBox, filesHint, filesKey: null,
      editorWrap, editorPath, editorDirty, editorSave, editorClose, editorArea,
      openFile: null, savedContent: '', savingFile: false,
      summaryWrap, summaryEl, previewSection, previewMount, previewFrame: null,
      iterateSection, iterateInput, iterateError, iterateCost, iterateBtn, iterating: false,
    };

    editorArea.addEventListener('input', () => {
      if (!detailRefs || detailRefs !== refs) return;
      refs.editorDirty.hidden = editorArea.value === refs.savedContent;
    });
    editorClose.addEventListener('click', () => {
      if (!detailRefs || detailRefs !== refs) return;
      closeFileEditor(refs);
    });
    editorSave.addEventListener('click', () => saveOpenFile(refs));
    iterateForm.addEventListener('submit', (ev) => {
      ev.preventDefault();
      submitFollowUp(refs);
    });

    return refs;
  }

  function updateDetail(job, logs) {
    const r = detailRefs;
    if (!r || r.id !== job.id) return;
    paintPill(r.status, job.status);
    r.started.textContent = fmtDate(job.startedAt || job.createdAt);
    r.duration.textContent = durationOf(job);
    r.task.textContent = job.axTaskName || '—';
    r.credits.textContent = job.creditsCharged != null ? String(job.creditsCharged) : '—';
    r.created.textContent = fmtDate(job.createdAt);
    r.finished.textContent = job.finishedAt ? fmtDate(job.finishedAt) : '—';

    r.errorSlot.hidden = !job.error;
    r.errorSlot.replaceChildren();
    if (job.error) {
      r.errorSlot.append(h('div', { class: 'error-banner', role: 'alert' },
        h('span', { class: 'error-ico', 'aria-hidden': 'true' }, '!'),
        h('div', {},
          h('strong', {}, job.status === 'failed' ? 'Job failed' : 'Error'),
          h('code', {}, job.error))));
    }

    r.summaryWrap.hidden = !job.summary;
    if (job.summary) r.summaryEl.textContent = job.summary;

    if (Array.isArray(logs)) {
      const text = logs.join('\n');
      if (r.log.textContent !== text) {
        const stick = r.log.scrollHeight - r.log.scrollTop - r.log.clientHeight < 48;
        r.log.textContent = text;
        if (stick) r.log.scrollTop = r.log.scrollHeight;
      }
      r.lineCount.textContent = logs.length ? `${logs.length} lines` : '';
    }

    const active = isActive(job.status);
    r.live.className = active ? 'live' : 'live off';
    r.live.textContent = active ? 'live' : 'closed';

    const files = Array.isArray(job.files) ? job.files : [];
    const filesKey = files.join('\u0000') + (active ? '\u0001active' : '\u0001done');
    if (r.filesKey !== filesKey) {
      r.filesKey = filesKey;
      r.filesBox.replaceChildren(...files.map((f) => h('button', {
        type: 'button',
        class: 'file-chip',
        'data-path': f,
        'aria-pressed': r.openFile === f ? 'true' : 'false',
        disabled: active,
        title: active ? 'Wait for job to finish before editing' : `Edit ${f}`,
        on: { click: () => openFileEditor(r, f) },
      }, f)));
      r.filesHint.hidden = files.length > 0;
    }

    r.openLink.hidden = !hasIndex(files);
    r.openLink.href = previewUrl(job.id);
    r.downloadLink.hidden = files.length === 0;
    r.downloadLink.href = downloadUrl(job.id);
    r.iterateSection.hidden = active;
    const tpl = state.templates.find((t) => t.id === job.templateId);
    const cost = tpl ? Number(tpl.creditCost) || 1 : 1;
    r.iterateCost.textContent = `${cost} ${cost === 1 ? 'credit' : 'credits'}`;
    syncPreview(r, job);
  }

  function closeFileEditor(r) {
    r.openFile = null;
    r.savedContent = '';
    r.editorArea.value = '';
    r.editorDirty.hidden = true;
    r.editorWrap.hidden = true;
    $$('.file-chip', r.filesBox).forEach((btn) => btn.setAttribute('aria-pressed', 'false'));
  }

  async function openFileEditor(r, filePath) {
    if (!detailRefs || detailRefs !== r) return;
    if (r.openFile === filePath && !r.editorWrap.hidden) {
      closeFileEditor(r);
      return;
    }
    r.editorPath.textContent = filePath;
    r.editorDirty.hidden = true;
    r.editorArea.value = 'Loading…';
    r.editorArea.disabled = true;
    r.editorSave.disabled = true;
    r.editorWrap.hidden = false;
    r.openFile = filePath;
    $$('.file-chip', r.filesBox).forEach((btn) => {
      btn.setAttribute('aria-pressed', btn.dataset.path === filePath ? 'true' : 'false');
    });
    try {
      const encoded = filePath.split('/').map(encodeURIComponent).join('/');
      const data = await api(`/api/jobs/${encodeURIComponent(r.id)}/files/${encoded}`);
      if (!detailRefs || detailRefs !== r || r.openFile !== filePath) return;
      r.savedContent = data && typeof data.content === 'string' ? data.content : '';
      r.editorArea.value = r.savedContent;
      r.editorArea.disabled = false;
      r.editorSave.disabled = false;
      r.editorArea.focus();
    } catch (err) {
      if (!detailRefs || detailRefs !== r || r.openFile !== filePath) return;
      closeFileEditor(r);
      showToast(`Could not open ${filePath}: ${err.message}`, 'error');
    }
  }

  async function saveOpenFile(r) {
    if (!detailRefs || detailRefs !== r || !r.openFile || r.savingFile) return;
    const filePath = r.openFile;
    const content = r.editorArea.value;
    r.savingFile = true;
    r.editorSave.disabled = true;
    r.editorSave.textContent = 'Saving…';
    try {
      const encoded = filePath.split('/').map(encodeURIComponent).join('/');
      await api(`/api/jobs/${encodeURIComponent(r.id)}/files/${encoded}`, {
        method: 'PUT',
        body: JSON.stringify({ content }),
      });
      if (!detailRefs || detailRefs !== r || r.openFile !== filePath) return;
      r.savedContent = content;
      r.editorDirty.hidden = true;
      if (r.previewFrame) {
        r.previewFrame.src = `${previewUrl(r.id)}?_t=${Date.now()}`;
      }
      showToast(`Saved ${filePath}.`, 'success');
    } catch (err) {
      showToast(`Save failed: ${err.message}`, 'error');
    } finally {
      r.savingFile = false;
      if (detailRefs === r) {
        r.editorSave.disabled = false;
        r.editorSave.textContent = 'Save';
      }
    }
  }

  async function submitFollowUp(r) {
    if (!detailRefs || detailRefs !== r || r.iterating) return;
    const prompt = r.iterateInput.value.trim();
    r.iterateError.hidden = true;
    if (!prompt) {
      r.iterateError.textContent = 'Enter instructions for the follow-up run.';
      r.iterateError.hidden = false;
      return;
    }
    r.iterating = true;
    r.iterateBtn.disabled = true;
    const label = r.iterateBtn.querySelector('span');
    const oldLabel = label.textContent;
    label.textContent = 'Queueing…';
    try {
      const job = await api('/api/jobs', {
        method: 'POST',
        body: JSON.stringify({ parentJobId: r.id, prompt }),
      });
      if (job && job.id) {
        r.iterateInput.value = '';
        mergeJob(job);
        renderJobs();
        selectJob(job.id);
        showToast(`Follow-up job ${job.id} queued.`, 'success');
      }
      loadMe();
      loadJobs({ silent: true });
    } catch (err) {
      r.iterateError.textContent = err.message;
      r.iterateError.hidden = false;
      showToast(`Iterate failed: ${err.message}`, 'error');
    } finally {
      r.iterating = false;
      label.textContent = oldLabel;
      r.iterateBtn.disabled = false;
    }
  }

  function previewSandboxAttr() {
    if (state.user && state.user.previewOrigin) {
      try {
        if (new URL(state.user.previewOrigin).origin !== window.location.origin) {
          return 'allow-scripts allow-same-origin allow-forms allow-modals allow-popups';
        }
      } catch (_) { /* ignore */ }
    }
    return 'allow-scripts allow-forms';
  }

  function syncPreview(r, job) {
    const has = hasIndex(job.files);
    if (has) {
      if (!r.previewFrame) {
        r.previewFrame = h('iframe', {
          src: previewUrl(job.id),
          title: `Live preview of ${job.id}`,
          sandbox: previewSandboxAttr(),
          loading: 'lazy',
        });
        r.previewMount.replaceChildren(h('div', { class: 'preview-grid' },
          h('div', { class: 'preview-frame' }, r.previewFrame)));
      }
      r.previewSection.hidden = false;
    } else {
      r.previewSection.hidden = true;
      if (r.previewFrame) {
        r.previewFrame = null;
        r.previewMount.replaceChildren();
      }
    }
  }

  function closeStream() {
    if (state.eventSource) {
      state.eventSource.close();
      state.eventSource = null;
    }
  }

  function openStream(id) {
    closeStream();
    if (!state.user || !isActive(state.selectedJob && state.selectedJob.status)) return;
    const es = new EventSource(`/api/jobs/${encodeURIComponent(id)}/events`);
    state.eventSource = es;
    let failures = 0;

    const onUpdate = (event) => {
      if (state.selectedJobId !== id || state.eventSource !== es) return;
      let payload;
      try { payload = JSON.parse(event.data); } catch (_) { return; }
      const rawJob = payload && payload.job ? payload.job : payload;
      if (!rawJob || typeof rawJob !== 'object') return;
      const job = { ...rawJob };
      if (job.id == null) job.id = id;
      const logs = payload && Array.isArray(payload.logs)
        ? payload.logs
        : Array.isArray(rawJob.logs) ? rawJob.logs : null;
      if (logs) job.logs = logs;
      mergeJob(job);
      const merged = state.jobs.find((j) => j.id === id) || job;
      state.selectedJob = merged;
      renderDetail(merged, logs);
      updateJobCard(merged);
      if (!isActive(merged.status)) {
        closeStream();
        loadMe();
        loadJobs({ silent: true });
      }
    };

    es.addEventListener('update', onUpdate);
    es.onmessage = onUpdate;
    es.onopen = () => { failures = 0; };
    es.onerror = () => {
      if (state.selectedJobId !== id || state.eventSource !== es) {
        es.close();
        return;
      }
      if (!isActive(state.selectedJob && state.selectedJob.status)) {
        closeStream();
        return;
      }
      failures += 1;
      if (failures >= 6) {
        closeStream();
        showToast('Live updates disconnected. Pick the job again to retry.', 'error');
      }
    };
  }

  function openAccountModal(tab = 'keys') {
    $('#account-modal').hidden = false;
    document.body.classList.add('modal-open');
    $('#new-key-reveal').hidden = true;
    switchModalTab(tab);
  }

  function closeAccountModal() {
    $('#account-modal').hidden = true;
    document.body.classList.remove('modal-open');
  }

  function switchModalTab(tab) {
    const isKeys = tab === 'keys';
    $('#modal-tab-keys').setAttribute('aria-selected', isKeys ? 'true' : 'false');
    $('#modal-tab-ledger').setAttribute('aria-selected', isKeys ? 'false' : 'true');
    $('#modal-keys-pane').hidden = !isKeys;
    $('#modal-ledger-pane').hidden = isKeys;
    if (isKeys) loadKeys();
    else loadLedger();
  }

  async function loadKeys() {
    const box = $('#keys-list');
    box.replaceChildren(h('p', { class: 'preview-hint' }, 'Loading keys…'));
    try {
      const list = await api('/api/keys');
      box.replaceChildren();
      if (!Array.isArray(list) || !list.length) {
        box.append(h('p', { class: 'preview-hint' }, 'No API keys yet.'));
        return;
      }
      for (const k of list) {
        const revoked = !!k.revokedAt;
        box.append(h('div', { class: 'key-row' },
          h('div', { class: 'key-row-info' },
            h('strong', { text: k.name }),
            h('code', { text: `${k.prefix}…` }),
            h('small', { text: revoked ? `Revoked ${fmtDate(k.revokedAt)}` : k.lastUsedAt ? `Last used ${fmtDate(k.lastUsedAt)}` : `Created ${fmtDate(k.createdAt)}` })),
          revoked
            ? h('span', { class: 'pill', 'data-status': 'failed', text: 'revoked' })
            : h('button', { type: 'button', class: 'btn ghost small', on: { click: () => revokeKey(k.id) } }, 'Revoke')));
      }
    } catch (err) {
      box.replaceChildren(h('p', { class: 'form-error' }, err.message));
    }
  }

  async function createKey(event) {
    event.preventDefault();
    const name = $('#new-key-name').value.trim();
    try {
      const res = await api('/api/keys', { method: 'POST', body: JSON.stringify({ name }) });
      $('#new-key-name').value = '';
      if (res && res.key) {
        $('#new-key-value').textContent = res.key;
        $('#new-key-reveal').hidden = false;
      }
      loadKeys();
    } catch (err) {
      showToast(`Create key failed: ${err.message}`, 'error');
    }
  }

  async function revokeKey(id) {
    try {
      await api(`/api/keys/${encodeURIComponent(id)}`, { method: 'DELETE' });
      showToast('API key revoked.');
      loadKeys();
    } catch (err) {
      showToast(`Revoke failed: ${err.message}`, 'error');
    }
  }

  async function loadLedger() {
    const box = $('#ledger-list');
    box.replaceChildren(h('p', { class: 'preview-hint' }, 'Loading ledger…'));
    try {
      const list = await api('/api/ledger');
      box.replaceChildren();
      if (!Array.isArray(list) || !list.length) {
        box.append(h('p', { class: 'preview-hint' }, 'No transactions yet.'));
        return;
      }
      for (const e of list) {
        const sign = e.delta > 0 ? `+${e.delta}` : String(e.delta);
        box.append(h('div', { class: 'ledger-row' },
          h('span', { class: `ledger-delta ${e.delta > 0 ? 'pos' : 'neg'}`, text: sign }),
          h('div', { class: 'ledger-meta' },
            h('strong', { text: e.reason }),
            h('small', { text: [e.jobId, fmtDate(e.createdAt)].filter(Boolean).join(' · ') })),
          h('span', { class: 'ledger-bal', text: `${e.balanceAfter} cr` })));
      }
    } catch (err) {
      box.replaceChildren(h('p', { class: 'form-error' }, err.message));
    }
  }

  function pollActive() {
    if (document.hidden || !state.user) return;
    if (state.jobs.some((j) => isActive(j.status))) loadJobs({ silent: true });
    if (state.selectedJobId && isActive(state.selectedJob && state.selectedJob.status)) {
      loadJobDetail(state.selectedJobId, { silent: true });
    }
  }

  function setAdminView(open) {
    if (!state.user || state.user.role !== 'admin') open = false;
    state.adminOpen = open;
    syncNavActiveState();
    closeMobileDrawer();
    $('#admin-view').hidden = !open;
    if (open) {
      $('#agents-view').hidden = true;
      $('#workspace-view').hidden = true;
      $('#infra-view').hidden = true;
      $('#main').hidden = true;
      refreshAdmin();
    } else {
      setConsoleMode(state.mode);
    }
  }

  function switchAdminTab(tab) {
    state.adminTab = tab;
    $('#admin-tab-users').setAttribute('aria-selected', tab === 'users' ? 'true' : 'false');
    $('#admin-tab-jobs').setAttribute('aria-selected', tab === 'jobs' ? 'true' : 'false');
    $('#admin-tab-ledger').setAttribute('aria-selected', tab === 'ledger' ? 'true' : 'false');
    $('#admin-tab-providers').setAttribute('aria-selected', tab === 'providers' ? 'true' : 'false');
    $('#admin-users-pane').hidden = tab !== 'users';
    $('#admin-jobs-pane').hidden = tab !== 'jobs';
    $('#admin-ledger-pane').hidden = tab !== 'ledger';
    $('#admin-providers-pane').hidden = tab !== 'providers';
    if (tab === 'users') loadAdminUsers();
    else if (tab === 'jobs') loadAdminJobs(state.adminJobStatus);
    else if (tab === 'ledger') loadAdminLedger();
    else if (tab === 'providers' && window.AFWorkspace) window.AFWorkspace.loadAdminProviders();
  }

  function refreshAdmin() {
    loadAdminStats();
    switchAdminTab(state.adminTab);
  }

  async function loadAdminStats() {
    const box = $('#admin-stats');
    try {
      const s = await api('/api/admin/stats');
      const cards = [
        { k: 'Users', v: `${s.users.totalUsers} (${s.users.adminUsers} admin)` },
        { k: 'Total Credits', v: String(s.users.totalCredits) },
        { k: 'Jobs', v: `${s.jobs.total} (${s.jobs.running} running · ${s.jobs.failed} failed)` },
        { k: 'Runtime', v: `${s.dbDialect} · ${s.storageBackend}` },
      ];
      box.replaceChildren(...cards.map((c) => h('div', { class: 'stat-card' },
        h('span', { class: 'stat-k', text: c.k }),
        h('strong', { class: 'stat-v', text: c.v }))));
    } catch (err) {
      box.replaceChildren(h('p', { class: 'form-error' }, err.message));
    }
  }

  async function loadAdminUsers() {
    const box = $('#admin-users-list');
    box.replaceChildren(h('p', { class: 'preview-hint' }, 'Loading users…'));
    try {
      const users = await api('/api/admin/users');
      box.replaceChildren();
      for (const u of users) {
        const deltaInput = h('input', { type: 'number', placeholder: '+10 or -5', class: 'admin-delta' });
        const reasonInput = h('input', { type: 'text', placeholder: 'Reason (optional)', class: 'admin-reason' });
        const spaceInput = h('input', { type: 'text', value: u.atespace || 'default', class: 'admin-space' });

        const creditForm = h('form', {
          class: 'admin-inline-form',
          on: {
            submit: async (ev) => {
              ev.preventDefault();
              const delta = Number(deltaInput.value);
              if (!Number.isInteger(delta) || delta === 0) {
                showToast('Enter a non-zero integer credit delta.', 'error');
                return;
              }
              try {
                await api(`/api/admin/users/${encodeURIComponent(u.id)}/credits`, {
                  method: 'POST',
                  body: JSON.stringify({ delta, reason: reasonInput.value.trim() }),
                });
                showToast(`Adjusted ${u.email} by ${delta > 0 ? '+' : ''}${delta} credits.`, 'success');
                loadAdminUsers();
                loadAdminStats();
                if (state.user && state.user.id === u.id) loadMe();
              } catch (err) {
                showToast(err.message, 'error');
              }
            },
          },
        }, deltaInput, reasonInput, h('button', { type: 'submit', class: 'btn primary small' }, 'Apply'));

        const roleBtn = h('button', {
          type: 'button',
          class: 'btn ghost small',
          on: {
            click: async () => {
              const nextRole = u.role === 'admin' ? 'user' : 'admin';
              try {
                await api(`/api/admin/users/${encodeURIComponent(u.id)}`, {
                  method: 'PATCH',
                  body: JSON.stringify({ role: nextRole }),
                });
                showToast(`${u.email} is now ${nextRole}.`, 'success');
                loadAdminUsers();
                loadAdminStats();
              } catch (err) {
                showToast(err.message, 'error');
              }
            },
          },
        }, u.role === 'admin' ? 'Revoke admin' : 'Make admin');

        const spaceForm = h('form', {
          class: 'admin-inline-form',
          on: {
            submit: async (ev) => {
              ev.preventDefault();
              try {
                await api(`/api/admin/users/${encodeURIComponent(u.id)}`, {
                  method: 'PATCH',
                  body: JSON.stringify({ atespace: spaceInput.value.trim() }),
                });
                showToast(`Updated atespace for ${u.email}.`, 'success');
                loadAdminUsers();
              } catch (err) {
                showToast(err.message, 'error');
              }
            },
          },
        }, spaceInput, h('button', { type: 'submit', class: 'btn ghost small' }, 'Save space'));

        box.append(h('div', { class: 'admin-user-row' },
          h('div', { class: 'admin-user-meta' },
            h('div', { class: 'admin-user-top' },
              h('strong', { text: u.email }),
              h('span', { class: 'pill', 'data-status': u.role === 'admin' ? 'running' : 'completed', text: u.role }),
              h('span', { class: 'count-pill', text: `${u.credits} cr` })),
            h('small', { text: `${u.name || '—'} · ${u.jobCount} jobs · joined ${fmtDate(u.createdAt)}` })),
          h('div', { class: 'admin-controls' }, creditForm, spaceForm, roleBtn)));
      }
    } catch (err) {
      box.replaceChildren(h('p', { class: 'form-error' }, err.message));
    }
  }

  async function loadAdminJobs(status = '') {
    state.adminJobStatus = status;
    $$('#admin-job-filters button').forEach((b) => {
      b.setAttribute('aria-pressed', b.dataset.status === status ? 'true' : 'false');
    });
    const box = $('#admin-jobs-list');
    box.replaceChildren(h('p', { class: 'preview-hint' }, 'Loading jobs…'));
    try {
      const q = status ? `?status=${encodeURIComponent(status)}` : '';
      const list = await api(`/api/admin/jobs${q}`);
      if (!list.length) {
        box.replaceChildren(h('p', { class: 'preview-hint' }, 'No matching jobs.'));
        return;
      }
      box.replaceChildren(h('table', { class: 'admin-table' },
        h('thead', {}, h('tr', {},
          h('th', {}, 'Job'), h('th', {}, 'User'), h('th', {}, 'Template'),
          h('th', {}, 'Status'), h('th', {}, 'Prompt'), h('th', {}, 'Duration'))),
        h('tbody', {}, ...list.map((j) => {
          const pill = h('span', { class: 'pill' });
          paintPill(pill, j.status);
          return h('tr', {},
            h('td', {}, h('code', { text: j.id })),
            h('td', { text: j.userEmail || j.userId }),
            h('td', {}, h('code', { text: j.templateId })),
            h('td', {}, pill),
            h('td', { class: 'admin-prompt-cell', text: snippet(j.prompt, 90) }),
            h('td', { text: durationOf(j) }));
        }))));
    } catch (err) {
      box.replaceChildren(h('p', { class: 'form-error' }, err.message));
    }
  }

  async function loadAdminLedger() {
    const box = $('#admin-ledger-list');
    box.replaceChildren(h('p', { class: 'preview-hint' }, 'Loading ledger…'));
    try {
      const list = await api('/api/admin/ledger');
      box.replaceChildren();
      if (!list.length) {
        box.append(h('p', { class: 'preview-hint' }, 'No transactions yet.'));
        return;
      }
      for (const e of list) {
        const sign = e.delta > 0 ? `+${e.delta}` : String(e.delta);
        box.append(h('div', { class: 'ledger-row' },
          h('span', { class: `ledger-delta ${e.delta > 0 ? 'pos' : 'neg'}`, text: sign }),
          h('div', { class: 'ledger-meta' },
            h('strong', { text: `${e.userEmail} · ${e.reason}` }),
            h('small', { text: [e.jobId, fmtDate(e.createdAt)].filter(Boolean).join(' · ') })),
          h('span', { class: 'ledger-bal', text: `${e.balanceAfter} cr` })));
      }
    } catch (err) {
      box.replaceChildren(h('p', { class: 'form-error' }, err.message));
    }
  }

  function bindEvents() {
    $('#tab-login').addEventListener('click', () => setAuthMode('login'));
    $('#tab-register').addEventListener('click', () => setAuthMode('register'));
    $('#auth-form').addEventListener('submit', handleAuthSubmit);
    $('#brand-home').addEventListener('click', () => {
      if (!state.user) return;
      if (state.adminOpen) setAdminView(false);
      setConsoleMode('workspace');
    });
    $('#theme-toggle-btn').addEventListener('click', () => {
      applyTheme(currentTheme() === 'dark' ? 'light' : 'dark', { persist: true });
    });
    $('#account-menu-btn').addEventListener('click', (e) => {
      e.stopPropagation();
      toggleAccountDropdown();
    });
    $('#nav-drawer-btn').addEventListener('click', (e) => {
      e.stopPropagation();
      toggleMobileDrawer();
    });
    $('#logout-btn').addEventListener('click', () => {
      closeAccountDropdown();
      logout();
    });
    $('#admin-btn').addEventListener('click', () => {
      closeAccountDropdown();
      setAdminView(!state.adminOpen);
    });
    $('#admin-back-btn').addEventListener('click', () => setAdminView(false));
    $('#admin-refresh-btn').addEventListener('click', refreshAdmin);
    $('#admin-tab-users').addEventListener('click', () => switchAdminTab('users'));
    $('#admin-tab-jobs').addEventListener('click', () => switchAdminTab('jobs'));
    $('#admin-tab-ledger').addEventListener('click', () => switchAdminTab('ledger'));
    $('#admin-tab-providers').addEventListener('click', () => switchAdminTab('providers'));
    $('#mode-agents-btn').addEventListener('click', () => {
      if (state.adminOpen) setAdminView(false);
      setConsoleMode('agents');
    });
    $('#mode-workspace-btn').addEventListener('click', () => {
      if (state.adminOpen) setAdminView(false);
      setConsoleMode('workspace');
    });
    $('#mode-infra-btn').addEventListener('click', () => {
      if (state.adminOpen) setAdminView(false);
      setConsoleMode('infra');
    });
    $('#mode-jobs-btn').addEventListener('click', () => {
      if (state.adminOpen) setAdminView(false);
      setConsoleMode('jobs');
    });
    $$('#admin-job-filters button').forEach((b) => b.addEventListener('click', () => loadAdminJobs(b.dataset.status)));
    $('#keys-btn').addEventListener('click', () => {
      closeAccountDropdown();
      openAccountModal('keys');
    });
    $('#ledger-menu-btn').addEventListener('click', () => {
      closeAccountDropdown();
      openAccountModal('ledger');
    });
    $('#credit-badge').addEventListener('click', () => openAccountModal('ledger'));
    $$('[data-drawer-mode]').forEach((btn) => {
      btn.addEventListener('click', () => {
        if (state.adminOpen) setAdminView(false);
        setConsoleMode(btn.dataset.drawerMode);
      });
    });
    $('#drawer-admin-btn').addEventListener('click', () => setAdminView(!state.adminOpen));
    $('#drawer-keys-btn').addEventListener('click', () => {
      closeMobileDrawer();
      openAccountModal('keys');
    });
    $('#drawer-ledger-btn').addEventListener('click', () => {
      closeMobileDrawer();
      openAccountModal('ledger');
    });
    $('#drawer-logout-btn').addEventListener('click', () => {
      closeMobileDrawer();
      logout();
    });
    $('#modal-close').addEventListener('click', closeAccountModal);
    $('#modal-tab-keys').addEventListener('click', () => switchModalTab('keys'));
    $('#modal-tab-ledger').addEventListener('click', () => switchModalTab('ledger'));
    $('#new-key-form').addEventListener('submit', createKey);
    $('#copy-key-btn').addEventListener('click', async () => {
      const val = $('#new-key-value').textContent;
      if (!val) return;
      try {
        await navigator.clipboard.writeText(val);
        showToast('API key copied to clipboard.', 'success');
      } catch (_) {
        showToast('Copy failed — select and copy manually.', 'error');
      }
    });
    $('#account-modal').addEventListener('click', (e) => {
      if (e.target === $('#account-modal')) closeAccountModal();
    });
    document.addEventListener('click', (e) => {
      const dd = $('#account-dropdown');
      const menu = $('.account-menu');
      if (dd && !dd.hidden && menu && !menu.contains(e.target)) closeAccountDropdown();
      const drawer = $('#mobile-drawer');
      const drawerBtn = $('#nav-drawer-btn');
      if (drawer && !drawer.hidden && !drawer.contains(e.target) && (!drawerBtn || !drawerBtn.contains(e.target))) {
        closeMobileDrawer();
      }
    });
    document.addEventListener('keydown', (e) => {
      if (e.key === 'Escape') {
        closeAccountDropdown();
        closeMobileDrawer();
        if (!$('#account-modal').hidden) closeAccountModal();
      }
    });
    $$('#mobile-nav .mobile-nav-btn').forEach((btn) => {
      btn.addEventListener('click', () => setMobileTab(btn.dataset.mobileTab));
    });

    $('#job-form').addEventListener('submit', submitJob);
    $('#refresh-btn').addEventListener('click', () => {
      const btn = $('#refresh-btn');
      btn.classList.add('is-spinning');
      Promise.allSettled([loadMe(), loadJobs()]).finally(() => {
        setTimeout(() => btn.classList.remove('is-spinning'), 350);
      });
    });
  }

  function init() {
    bindEvents();
    initTheme();
    const params = new URLSearchParams(window.location.search);
    if (params.get('auth_error')) {
      $('#auth-error').textContent = `OAuth error: ${params.get('auth_error')}`;
      $('#auth-error').hidden = false;
      history.replaceState({}, '', '/');
    }
    loadProviders();
    bootstrapSession();
    setInterval(pollActive, 15000);
  }

  window.AF = { api, h, showToast, fmtDate, loadMe, previewSandboxAttr, setConsoleMode, setAdminView, state };
  init();
})();