'use strict';

(function () {
  const TOKEN_KEY = 'ainode.memory-manager.token';
  const TOKEN_FILE_HINT = '~/ainode/data/memory-manager/manager.key';
  const POLL_MS = 4000;
  const ENROLL_PEAK_MAX = 16777216;
  const MODEL_ID_MAX = 512;
  const STANDARD_ROUTERS = ['llm', 'ollama', 'prism'];
  const NON_ENROLL_ROUTERS = new Set(['comfyui', 'strata']);
  const STATE_LABELS = {
    unloaded: 'Unloaded',
    loading: 'Loading',
    unloading: 'Unloading',
    ready: 'Ready',
    busy: 'Busy',
    unknown: 'Unknown'
  };
  const POLICY_FIELDS = [
    'idle_seconds',
    'comfy_idle_seconds',
    'reserve_mib',
    'park_models',
    'park_mib',
    'ram_floor_mib'
  ];
  const POLICY_LABELS = {
    idle_seconds: 'Model idle timeout',
    comfy_idle_seconds: 'ComfyUI idle timeout',
    reserve_mib: 'VRAM reserve target',
    park_models: 'Saved RAM contexts limit',
    park_mib: 'Parked RAM limit',
    ram_floor_mib: 'Host RAM floor'
  };
  const POLICY_MAX = {
    idle_seconds: 604800,
    comfy_idle_seconds: 604800,
    reserve_mib: 16777216,
    park_models: 128,
    park_mib: 16777216,
    ram_floor_mib: 16777216
  };

  let token = '';
  let unauthorized = false;
  let authGeneration = 0;
  let lastStatus = null;
  let lastUpdated = null;
  let refreshPromise = null;
  let pollTimer = null;
  let actionBusy = false;
  let policyBusy = false;
  let policyDirty = false;
  let enrollBusy = false;
  let enrollTargetsKey = '';
  let enrollExistingNames = [];
  let pendingEnrollTarget = '';
  let serviceControlAvailable = false;
  const serviceBusy = new Set();
  let lastMessageSource = '';
  let messageTimer = null;
  const backendCards = new Map();
  const serviceNodes = new Map();

  function byId(id) {
    return document.getElementById(id);
  }

  function setDisabled(el, disabled) {
    const next = Boolean(disabled);
    if (el && el.disabled !== next) el.disabled = next;
  }

  function setText(el, text) {
    if (el && el.textContent !== text) el.textContent = text;
  }

  function num(value) {
    if (value === null || value === undefined || value === '') return null;
    const n = Number(value);
    return Number.isFinite(n) ? n : null;
  }

  function fmtMib(value) {
    const n = num(value);
    if (n === null) return '—';
    if (Math.abs(n) >= 1024) {
      const gib = n / 1024;
      const rounded = Math.abs(gib) >= 100 ? gib.toFixed(0) : gib.toFixed(1);
      return rounded.replace(/\.0$/, '') + ' GiB';
    }
    return Math.round(n) + ' MiB';
  }

  function formatTime(date) {
    try {
      return date.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', second: '2-digit' });
    } catch (err) {
      return date.toISOString().slice(11, 19);
    }
  }

  function readStoredToken() {
    try {
      return localStorage.getItem(TOKEN_KEY) || '';
    } catch (err) {
      return '';
    }
  }

  function storeToken(value) {
    try {
      localStorage.setItem(TOKEN_KEY, value);
      return true;
    } catch (err) {
      return false;
    }
  }

  function removeStoredToken() {
    try {
      localStorage.removeItem(TOKEN_KEY);
    } catch (err) {
      /* storage unavailable */
    }
  }

  function showMessage(text, kind, source) {
    const region = byId('message-region');
    byId('message-text').textContent = text;
    region.classList.toggle('message-error', kind === 'error');
    region.classList.toggle('message-ok', kind !== 'error');
    region.hidden = false;
    lastMessageSource = source || '';
    if (messageTimer) {
      clearTimeout(messageTimer);
      messageTimer = null;
    }
    if (kind !== 'error') {
      messageTimer = setTimeout(function () {
        region.hidden = true;
        messageTimer = null;
      }, 6000);
    }
  }

  function hideMessage() {
    const region = byId('message-region');
    if (messageTimer) {
      clearTimeout(messageTimer);
      messageTimer = null;
    }
    region.hidden = true;
    byId('message-text').textContent = '';
    lastMessageSource = '';
  }

  function setConnection(state, label) {
    const badge = byId('conn-badge');
    const classes = {
      online: 'badge badge-ok',
      offline: 'badge badge-danger',
      auth: 'badge badge-warn',
      idle: 'badge badge-muted'
    };
    badge.className = classes[state] || 'badge badge-muted';
    badge.textContent = label;
  }

  function showAuthPanel(stateText, focusInput) {
    byId('auth-panel').hidden = false;
    byId('token-toggle').setAttribute('aria-expanded', 'true');
    byId('auth-state').textContent = stateText || '';
    setDisabled(byId('forget-token'), !readStoredToken() && !token);
    if (focusInput) byId('token-input').focus();
  }

  function hideAuthPanel() {
    byId('auth-panel').hidden = true;
    byId('token-toggle').setAttribute('aria-expanded', 'false');
  }

  function handleUnauthorized() {
    authGeneration += 1;
    unauthorized = true;
    clearTimeout(pollTimer);
    pollTimer = null;
    actionBusy = false;
    policyBusy = false;
    policyDirty = false;
    enrollBusy = false;
    serviceBusy.clear();
    byId('policy-note').textContent = '';
    byId('dashboard').hidden = true;
    const pauseBadge = byId('pause-badge');
    pauseBadge.className = 'badge badge-muted';
    pauseBadge.textContent = 'Status unknown';
    setConnection('auth', 'Auth needed');
    showAuthPanel(
      token
        ? 'The saved token was rejected (401). Paste a valid token from ' + TOKEN_FILE_HINT + '.'
        : 'Paste the manager API token from ' + TOKEN_FILE_HINT + ' to continue.',
      true
    );
    applyControlState();
    applyPolicyButtonState();
    applyEnrollButtonState();
    applyServiceButtonStates();
  }

  async function apiRequest(path, options) {
    const opts = options || {};
    const headers = new Headers(opts.headers || {});
    headers.set('Accept', 'application/json');
    if (token) headers.set('Authorization', 'Bearer ' + token);

    let response;
    try {
      response = await fetch(path, {
        method: opts.method || 'GET',
        headers: headers,
        body: opts.body,
        credentials: 'omit',
        cache: 'no-store',
        redirect: 'error'
      });
    } catch (err) {
      const netErr = new Error('Network error');
      netErr.network = true;
      throw netErr;
    }

    let data = null;
    const text = await response.text();
    if (text) {
      try {
        data = JSON.parse(text);
      } catch (err) {
        data = null;
      }
    }

    if (!response.ok) {
      let message = 'HTTP ' + response.status;
      if (data && typeof data === 'object' && typeof data.error === 'string' && data.error.trim()) {
        message = data.error.trim();
      }
      const apiErr = new Error(message);
      apiErr.status = response.status;
      throw apiErr;
    }
    return data;
  }

  function schedulePoll(delay) {
    clearTimeout(pollTimer);
    pollTimer = null;
    if (!token || unauthorized || document.hidden) return;
    pollTimer = setTimeout(function () {
      refresh();
    }, delay === undefined ? POLL_MS : delay);
  }

  async function refresh() {
    if (!token || unauthorized) return;
    if (refreshPromise) return refreshPromise;

    const gen = authGeneration;
    refreshPromise = (async function () {
      try {
        const data = await apiRequest('/api/status', { method: 'GET' });
        if (gen !== authGeneration || unauthorized) return;
        if (!data || typeof data !== 'object' || Array.isArray(data)) {
          throw new Error('Invalid status response');
        }
        const firstLoad = !lastStatus;
        lastStatus = data;
        lastUpdated = new Date();
        renderStatus(data);
        byId('dashboard').hidden = false;
        setConnection('online', 'Online');
        byId('refresh-note').textContent = 'Updated ' + formatTime(lastUpdated);
        byId('refresh-note').removeAttribute('title');
        if (lastMessageSource === 'refresh') hideMessage();
        if (firstLoad) hideMessage();
      } catch (err) {
        if (gen !== authGeneration) return;
        if (err && err.status === 401) {
          handleUnauthorized();
          return;
        }
        const message = err && err.message ? err.message : 'Unknown error';
        setConnection('offline', 'Offline');
        byId('refresh-note').textContent = lastUpdated
          ? 'Refresh failed at ' + formatTime(lastUpdated) + ': ' + message
          : 'Could not load status: ' + message;
        byId('refresh-note').setAttribute('title', message);
        if (!lastStatus) {
          showMessage('Could not load status: ' + message, 'error', 'refresh');
        }
      }
    })();

    try {
      await refreshPromise;
    } finally {
      refreshPromise = null;
      schedulePoll(POLL_MS);
    }
  }

  async function refreshAfterMutation() {
    if (refreshPromise) {
      try {
        await refreshPromise;
      } catch (err) {
        /* errors are handled inside refresh */
      }
    }
    await refresh();
  }

  async function copyText(value) {
    if (navigator.clipboard && typeof navigator.clipboard.writeText === 'function') {
      try {
        await navigator.clipboard.writeText(value);
        return true;
      } catch (err) {
        /* fall through to legacy copy */
      }
    }
    try {
      const area = document.createElement('textarea');
      area.value = value;
      area.setAttribute('readonly', '');
      area.style.position = 'fixed';
      area.style.top = '-1000px';
      area.style.opacity = '0';
      document.body.appendChild(area);
      area.select();
      const ok = document.execCommand && document.execCommand('copy');
      area.remove();
      return Boolean(ok);
    } catch (err) {
      return false;
    }
  }

  function showCopyFeedback(btn, text) {
    if (!btn.dataset.baseLabel) btn.dataset.baseLabel = btn.textContent;
    btn.textContent = text;
    clearTimeout(btn._feedbackTimer);
    btn._feedbackTimer = setTimeout(function () {
      btn.textContent = btn.dataset.baseLabel;
    }, 1500);
  }

  function makeCopyButton(getValue, ariaLabel) {
    const btn = document.createElement('button');
    btn.type = 'button';
    btn.className = 'btn btn-small copy-btn';
    btn.textContent = 'Copy';
    btn.setAttribute('aria-label', ariaLabel || 'Copy value');
    btn.addEventListener('click', function (ev) {
      ev.preventDefault();
      const value = typeof getValue === 'function' ? getValue() : getValue;
      if (!value) return;
      copyText(value).then(function (ok) {
        showCopyFeedback(btn, ok ? 'Copied' : 'Copy failed');
      });
    });
    return btn;
  }

  function createCopyValue(getValue, ariaLabel) {
    const wrap = document.createElement('span');
    wrap.className = 'copy-wrap';
    const code = document.createElement('code');
    code.className = 'copy-value';
    const btn = makeCopyButton(getValue, ariaLabel);
    setDisabled(btn, true);
    wrap.appendChild(code);
    wrap.appendChild(btn);
    return { wrap: wrap, code: code, btn: btn };
  }

  function applyControlState() {
    const pauseBtn = byId('btn-pause');
    const releaseBtn = byId('btn-release');
    const dropAllBtn = byId('btn-drop-all');
    const paused = lastStatus ? Boolean(lastStatus.paused) : false;
    const wait = actionBusy || !lastStatus;
    setDisabled(pauseBtn, wait);
    setDisabled(releaseBtn, wait);
    setDisabled(dropAllBtn, wait);
    setText(pauseBtn, paused ? 'Resume' : 'Pause');
    pauseBtn.setAttribute('aria-label', paused ? 'Resume manager' : 'Pause manager');
    for (const card of backendCards.values()) {
      applyBackendButtonState(card);
    }
  }

  function applyPolicyButtonState() {
    const form = byId('policy-form');
    const saveBtn = form.querySelector('button[type="submit"]');
    const resetBtn = byId('policy-reset');
    setDisabled(saveBtn, policyBusy || !lastStatus);
    setDisabled(resetBtn, policyBusy || !policyDirty);
  }

  function applyEnrollButtonState() {
    const form = byId('enroll-form');
    if (!form) return;
    const submitBtn = form.querySelector('button[type="submit"]');
    if (submitBtn) setDisabled(submitBtn, enrollBusy || !lastStatus || !token || unauthorized);
  }

  function renderStatus(data) {
    const paused = Boolean(data.paused);
    const pauseBadge = byId('pause-badge');
    pauseBadge.textContent = paused ? 'Paused' : 'Active';
    pauseBadge.className = 'badge ' + (paused ? 'badge-warn' : 'badge-ok');

    const total = num(data.total_mib);
    const used = num(data.used_mib);
    const available = num(data.available_mib);
    const reserve = num(data.reserve_mib);
    const parked = num(data.parked_mib);
    const ramFree = num(data.ram_free_mib);
    const waiting = num(data.waiting);

    const totalSafe = total !== null && total > 0 ? total : 0;
    const usedSafe = used !== null ? used : 0;
    const pct = totalSafe > 0 ? Math.max(0, Math.min(100, Math.round((usedSafe / totalSafe) * 100))) : null;

    const summary = totalSafe > 0
      ? fmtMib(usedSafe) + ' / ' + fmtMib(totalSafe) + ' VRAM used' + (pct !== null ? ' (' + pct + '%)' : '')
      : fmtMib(used) + ' VRAM used';
    byId('mem-summary').textContent = summary;

    const detailParts = ['VRAM available ' + fmtMib(available)];
    if (reserve !== null) detailParts.push('VRAM reserve target ' + fmtMib(reserve));
    byId('mem-detail').textContent = detailParts.join(' · ');

    const bar = byId('mem-bar');
    bar.max = totalSafe > 0 ? totalSafe : 1;
    bar.value = totalSafe > 0 ? Math.max(0, Math.min(totalSafe, usedSafe)) : 0;
    bar.classList.toggle('mem-warn', pct !== null && pct >= 75 && pct < 90);
    bar.classList.toggle('mem-high', pct !== null && pct >= 90);
    bar.setAttribute(
      'aria-valuetext',
      (used !== null ? fmtMib(used) : 'Unknown') + ' VRAM used' +
        (total !== null ? ' of ' + fmtMib(total) : '') +
        (pct !== null ? ', ' + pct + ' percent' : '')
    );

    byId('stat-reserve').textContent = fmtMib(reserve);
    const parkedEl = byId('stat-parked');
    parkedEl.textContent = fmtMib(parked);
    parkedEl.classList.toggle('text-park', parked !== null && parked > 0);
    byId('stat-ram-free').textContent = fmtMib(ramFree);
    const waitingEl = byId('stat-waiting');
    waitingEl.textContent = waiting === null ? '—' : String(Math.round(waiting));
    waitingEl.classList.toggle('text-warn', waiting !== null && waiting > 0);

    const noticeText = typeof data.notice === 'string' ? data.notice.trim() : '';
    const noticeEl = byId('notice');
    if (noticeText) {
      noticeEl.textContent = noticeText;
      noticeEl.hidden = false;
    } else {
      noticeEl.textContent = '';
      noticeEl.hidden = true;
    }

    byId('stat-committed').textContent = fmtMib(data.committed_mib);

    const rawServices = data.services && typeof data.services === 'object' && !Array.isArray(data.services)
      ? data.services
      : {};
    const services = Object.entries(rawServices);
    serviceControlAvailable = data.service_control === true;
    const stack = byId('stack');
    stack.hidden = !services.length;
    const controlNote = byId('service-control-note');
    if (serviceControlAvailable) {
      setText(controlNote, 'Start and Stop call the manager. Reachability is a TCP check, not container health, and may lag after an action.');
      controlNote.classList.remove('text-warn');
    } else {
      setText(controlNote, 'Start the AINode service-control helper on the host to enable these buttons.');
      controlNote.classList.add('text-warn');
    }
    renderServices(services);
    applyServiceButtonStates();

    renderBackends(data.backends);
    syncEnrollTargets(data.backends);
    renderPolicy(data.policy);
    applyControlState();
    applyPolicyButtonState();
    applyEnrollButtonState();
  }

  function makeButton(label, action, name, selector) {
    const btn = document.createElement('button');
    btn.type = 'button';
    btn.className = 'btn btn-small';
    btn.textContent = label;
    btn.addEventListener('click', function () {
      runAction(action, name, selector && selector.value);
    });
    return btn;
  }

  function addBackendStat(stats, label) {
    const wrap = document.createElement('div');
    const dt = document.createElement('dt');
    dt.textContent = label;
    const dd = document.createElement('dd');
    dd.textContent = '—';
    wrap.appendChild(dt);
    wrap.appendChild(dd);
    stats.appendChild(wrap);
    return dd;
  }

  function createBackendCard(name) {
    const card = {
      el: null,
      modelCode: null,
      modelCopyBtn: null,
      stateBadge: null,
      activeDd: null,
      peakDd: null,
      parkedDd: null,
      canLoadDd: null,
      canParkDd: null,
      runtimeDd: null,
      endpointCode: null,
      endpointCopyBtn: null,
      nativeRow: null,
      nativeCode: null,
      nativeCopyBtn: null,
      modelsWrap: null,
      modelsContainer: null,
      errorP: null,
      selector: null,
      loadBtn: null,
      unloadBtn: null,
      dropBtn: null,
      activeModel: '',
      endpointValue: '',
      nativeValue: '',
      modelsKey: '',
      last: null
    };

    const el = document.createElement('li');
    el.className = 'backend-card';

    const head = document.createElement('div');
    head.className = 'backend-head';
    const titleWrap = document.createElement('div');
    titleWrap.className = 'backend-title';
    const title = document.createElement('h3');
    title.className = 'backend-name';
    title.textContent = name;
    const model = document.createElement('p');
    model.className = 'backend-model';
    const modelLabel = document.createElement('span');
    modelLabel.className = 'backend-model-label';
    modelLabel.textContent = 'Model ';
    const modelCode = document.createElement('code');
    modelCode.className = 'copy-value';
    const modelCopyBtn = makeCopyButton(function () {
      return card.activeModel;
    }, 'Copy active model ID for ' + name);
    model.appendChild(modelLabel);
    model.appendChild(modelCode);
    model.appendChild(modelCopyBtn);
    titleWrap.appendChild(title);
    titleWrap.appendChild(model);
    const stateBadge = document.createElement('span');
    stateBadge.className = 'badge badge-muted';
    head.appendChild(titleWrap);
    head.appendChild(stateBadge);

    const connections = document.createElement('dl');
    connections.className = 'backend-connections';

    const runtimeRow = document.createElement('div');
    runtimeRow.className = 'backend-connection';
    const runtimeDt = document.createElement('dt');
    runtimeDt.textContent = 'Runtime';
    const runtimeDd = document.createElement('dd');
    runtimeDd.className = 'backend-runtime';
    runtimeDd.textContent = '—';
    runtimeRow.appendChild(runtimeDt);
    runtimeRow.appendChild(runtimeDd);

    const endpointRow = document.createElement('div');
    endpointRow.className = 'backend-connection';
    const endpointDt = document.createElement('dt');
    endpointDt.textContent = 'Endpoint';
    const endpointDd = document.createElement('dd');
    const endpointField = createCopyValue(function () {
      return card.endpointValue;
    }, 'Copy endpoint URL for ' + name);
    endpointField.code.textContent = 'Not reported';
    endpointField.code.classList.add('muted-value');
    endpointDd.appendChild(endpointField.wrap);
    endpointRow.appendChild(endpointDt);
    endpointRow.appendChild(endpointDd);

    const nativeRow = document.createElement('div');
    nativeRow.className = 'backend-connection';
    nativeRow.hidden = true;
    const nativeDt = document.createElement('dt');
    nativeDt.textContent = 'Native endpoint';
    const nativeDd = document.createElement('dd');
    const nativeField = createCopyValue(function () {
      return card.nativeValue;
    }, 'Copy native endpoint URL for ' + name);
    nativeDd.appendChild(nativeField.wrap);
    nativeRow.appendChild(nativeDt);
    nativeRow.appendChild(nativeDd);

    connections.appendChild(runtimeRow);
    connections.appendChild(endpointRow);
    connections.appendChild(nativeRow);

    const stats = document.createElement('dl');
    stats.className = 'backend-stats';
    const activeDd = addBackendStat(stats, 'Active now');
    const peakDd = addBackendStat(stats, 'Peak VRAM');
    const parkedDd = addBackendStat(stats, 'Parked RAM');
    const canLoadDd = addBackendStat(stats, 'Can load');
    const canParkDd = addBackendStat(stats, 'Can park RAM');

    const modelsWrap = document.createElement('div');
    modelsWrap.className = 'backend-models-wrap';
    modelsWrap.hidden = true;
    const modelsLabel = document.createElement('span');
    modelsLabel.className = 'meta-label';
    modelsLabel.textContent = 'Model IDs';
    const modelsContainer = document.createElement('div');
    modelsContainer.className = 'model-ids';
    modelsWrap.appendChild(modelsLabel);
    modelsWrap.appendChild(modelsContainer);

    const errorP = document.createElement('p');
    errorP.className = 'backend-error';
    errorP.hidden = true;

    const actions = document.createElement('div');
    actions.className = 'button-row backend-actions';
    const selector = document.createElement('select');
    selector.setAttribute('aria-label', 'Model to load on ' + name);
    actions.appendChild(selector);
    const loadBtn = makeButton('Load', 'load', name, selector);
    const unloadBtn = makeButton('Unload', 'unload', name);
    const dropBtn = makeButton('Drop saved RAM', 'drop', name);
    loadBtn.setAttribute('aria-label', 'Load model into VRAM for ' + name);
    unloadBtn.setAttribute('aria-label', 'Unload model from VRAM for ' + name);
    dropBtn.setAttribute('aria-label', 'Drop saved RAM contexts for ' + name);
    actions.appendChild(loadBtn);
    actions.appendChild(unloadBtn);
    actions.appendChild(dropBtn);

    el.appendChild(head);
    el.appendChild(connections);
    el.appendChild(stats);
    el.appendChild(modelsWrap);
    el.appendChild(errorP);
    el.appendChild(actions);

    card.el = el;
    card.modelCode = modelCode;
    card.modelCopyBtn = modelCopyBtn;
    card.stateBadge = stateBadge;
    card.activeDd = activeDd;
    card.peakDd = peakDd;
    card.parkedDd = parkedDd;
    card.canLoadDd = canLoadDd;
    card.canParkDd = canParkDd;
    card.runtimeDd = runtimeDd;
    card.endpointCode = endpointField.code;
    card.endpointCopyBtn = endpointField.btn;
    card.nativeRow = nativeRow;
    card.nativeCode = nativeField.code;
    card.nativeCopyBtn = nativeField.btn;
    card.modelsWrap = modelsWrap;
    card.modelsContainer = modelsContainer;
    card.errorP = errorP;
    card.selector = selector;
    card.loadBtn = loadBtn;
    card.unloadBtn = unloadBtn;
    card.dropBtn = dropBtn;

    return card;
  }

  function makeModelChip(id) {
    const chip = document.createElement('span');
    chip.className = 'model-chip';
    const code = document.createElement('code');
    code.className = 'copy-value';
    code.textContent = id;
    const btn = makeCopyButton(function () {
      return id;
    }, 'Copy model ID ' + id);
    chip.appendChild(code);
    chip.appendChild(btn);
    return chip;
  }

  function applyBackendButtonState(card) {
    const b = card.last || {};
    const parked = num(b.parked_mib);
    const loaded = b.active === true ||
      b.state === 'ready' ||
      b.state === 'busy' ||
      b.state === 'loading';
    setDisabled(card.loadBtn, actionBusy || b.can_load !== true);
    setDisabled(card.unloadBtn, actionBusy || !loaded);
    setDisabled(card.dropBtn, actionBusy || parked === null || parked <= 0);
  }

  function updateBackendCard(card, b) {
    const rawState = typeof b.state === 'string' ? b.state : 'unknown';
    const state = Object.prototype.hasOwnProperty.call(STATE_LABELS, rawState) ? rawState : 'unknown';
    card.stateBadge.textContent = STATE_LABELS[state];
    card.stateBadge.className = 'badge state-badge state-' + state;

    const activeRaw = typeof b.model === 'string' && b.model.trim() ? b.model.trim() : '';
    card.activeModel = activeRaw;
    if (activeRaw) {
      setText(card.modelCode, activeRaw);
      card.modelCode.classList.remove('muted-value');
      card.modelCode.title = activeRaw;
    } else {
      setText(card.modelCode, 'No model reported');
      card.modelCode.classList.add('muted-value');
      card.modelCode.title = '';
    }
    setDisabled(card.modelCopyBtn, !activeRaw);

    const runtime = typeof b.runtime === 'string' ? b.runtime.trim() : '';
    setText(card.runtimeDd, runtime || '—');
    card.runtimeDd.title = runtime;

    const endpoint = typeof b.endpoint === 'string' ? b.endpoint.trim() : '';
    card.endpointValue = endpoint;
    if (endpoint) {
      setText(card.endpointCode, endpoint);
      card.endpointCode.classList.remove('muted-value');
      card.endpointCode.title = endpoint;
    } else {
      setText(card.endpointCode, 'Not reported');
      card.endpointCode.classList.add('muted-value');
      card.endpointCode.title = '';
    }
    setDisabled(card.endpointCopyBtn, !endpoint);

    const native = typeof b.native_endpoint === 'string' ? b.native_endpoint.trim() : '';
    card.nativeValue = native;
    card.nativeRow.hidden = !native;
    setText(card.nativeCode, native);
    card.nativeCode.classList.toggle('muted-value', !native);
    card.nativeCode.title = native;
    setDisabled(card.nativeCopyBtn, !native);

    card.activeDd.textContent = b.active === true ? 'Yes' : 'No';
    card.peakDd.textContent = fmtMib(b.peak_mib);
    card.parkedDd.textContent = fmtMib(b.parked_mib);
    card.canLoadDd.textContent = b.can_load === true ? 'Yes' : 'No';
    card.canParkDd.textContent = b.can_park === true ? 'Yes' : 'No';

    const rawModels = Array.isArray(b.models) ? b.models : [];
    const models = [];
    for (const id of rawModels) {
      if (typeof id === 'string' && id && !models.includes(id)) models.push(id);
    }
    const modelsKey = JSON.stringify(models);
    if (card.modelsKey !== modelsKey) {
      card.modelsKey = modelsKey;
      const previous = card.selector.value;
      const hadFocus = document.activeElement === card.selector;
      card.modelsContainer.replaceChildren(...models.map(makeModelChip));
      card.modelsWrap.hidden = models.length === 0;

      let selected = '';
      if (models.includes(previous)) selected = previous;
      else if (models.includes(activeRaw)) selected = activeRaw;
      else if (models.length) selected = models[0];
      card.selector.replaceChildren(...models.map(id => new Option(id, id)));
      if (selected) card.selector.value = selected;
      card.selector.hidden = models.length < 2;
      if (hadFocus && !card.selector.hidden) card.selector.focus({ preventScroll: true });
    }

    const err = typeof b.error === 'string' ? b.error.trim() : '';
    card.errorP.textContent = err;
    card.errorP.hidden = !err;

    card.last = b;
    applyBackendButtonState(card);
  }

  function renderBackends(backends) {
    const list = byId('backend-list');
    const raw = Array.isArray(backends) ? backends : [];
    const items = [];
    const seen = new Set();
    for (const b of raw) {
      if (!b || typeof b !== 'object' || typeof b.name !== 'string' || !b.name) continue;
      if (seen.has(b.name)) continue;
      seen.add(b.name);
      items.push(b);
    }

    items.forEach(function (b, index) {
      let card = backendCards.get(b.name);
      if (!card) {
        card = createBackendCard(b.name);
        backendCards.set(b.name, card);
      }
      updateBackendCard(card, b);
      const atIndex = list.children[index] || null;
      if (card.el !== atIndex) {
        list.insertBefore(card.el, atIndex);
      }
    });

    for (const entry of Array.from(backendCards.entries())) {
      const name = entry[0];
      const card = entry[1];
      if (!seen.has(name)) {
        card.el.remove();
        backendCards.delete(name);
      }
    }

    byId('backend-empty').hidden = items.length > 0;
    byId('backend-count').textContent = items.length
      ? items.length + ' backend' + (items.length === 1 ? '' : 's')
      : '';
  }

  function createServiceItem(name) {
    const el = document.createElement('li');
    el.className = 'service-item';

    const nameEl = document.createElement('span');
    nameEl.className = 'service-name';
    nameEl.textContent = name;

    const badge = document.createElement('span');
    badge.className = 'badge badge-muted';
    badge.textContent = 'unknown';

    const actions = document.createElement('span');
    actions.className = 'service-actions';

    const startBtn = document.createElement('button');
    startBtn.type = 'button';
    startBtn.className = 'btn btn-small';
    startBtn.textContent = 'Start';
    startBtn.setAttribute('aria-label', 'Start ' + name);
    startBtn.addEventListener('click', function () {
      runServiceAction(name, 'start');
    });

    const stopBtn = document.createElement('button');
    stopBtn.type = 'button';
    stopBtn.className = 'btn btn-small';
    stopBtn.textContent = 'Stop';
    stopBtn.setAttribute('aria-label', 'Stop ' + name);
    stopBtn.addEventListener('click', function () {
      runServiceAction(name, 'stop');
    });

    actions.appendChild(startBtn);
    actions.appendChild(stopBtn);
    el.appendChild(nameEl);
    el.appendChild(badge);
    el.appendChild(actions);

    return { el: el, badge: badge, startBtn: startBtn, stopBtn: stopBtn };
  }

  function applyServiceButtonStates() {
    for (const entry of serviceNodes.entries()) {
      const name = entry[0];
      const node = entry[1];
      const busy = serviceBusy.has(name);
      const disabled = !serviceControlAvailable || busy;
      setDisabled(node.startBtn, disabled);
      setDisabled(node.stopBtn, disabled);
      const reason = !serviceControlAvailable
        ? 'Service control unavailable'
        : (busy ? 'Service action in progress' : '');
      node.startBtn.title = reason || ('Start ' + name + ' via the manager');
      node.stopBtn.title = reason || ('Stop ' + name + ' via the manager');
    }
  }

  async function runServiceAction(name, action) {
    if (!token || unauthorized || serviceBusy.has(name)) return;
    if (!serviceControlAvailable) {
      showMessage('Service control unavailable: manager did not report service_control.', 'error', 'service');
      return;
    }
    const gen = authGeneration;
    serviceBusy.add(name);
    applyServiceButtonStates();

    try {
      await apiRequest('/api/service', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ name: name, action: action })
      });
      if (gen !== authGeneration) return;
      showMessage((action === 'start' ? 'Start' : 'Stop') + ' requested for ' + name + '.', 'ok', 'service');
      await refreshAfterMutation();
    } catch (err) {
      if (gen !== authGeneration) return;
      if (err && err.status === 401) {
        handleUnauthorized();
        return;
      }
      const message = err && err.message ? err.message : 'Unknown error';
      showMessage('Service action failed: ' + message, 'error', 'service');
    } finally {
      serviceBusy.delete(name);
      applyServiceButtonStates();
    }
  }

  function renderServices(entries) {
    const list = byId('services');
    const seen = new Set();
    let index = 0;
    for (const item of entries) {
      const name = item[0];
      const up = item[1];
      if (typeof name !== 'string' || !name || seen.has(name)) continue;
      seen.add(name);
      let node = serviceNodes.get(name);
      if (!node) {
        node = createServiceItem(name);
        serviceNodes.set(name, node);
      }
      const isUp = Boolean(up);
      node.badge.textContent = isUp ? 'online' : 'unreachable';
      node.badge.className = 'badge ' + (isUp ? 'badge-ok' : 'badge-warn');
      node.badge.title = isUp ? 'TCP reachable' : 'TCP unreachable';
      const atIndex = list.children[index] || null;
      if (node.el !== atIndex) {
        list.insertBefore(node.el, atIndex);
      }
      index += 1;
    }

    for (const entry of Array.from(serviceNodes.entries())) {
      const name = entry[0];
      const node = entry[1];
      if (!seen.has(name)) {
        node.el.remove();
        serviceNodes.delete(name);
      }
    }
  }

  function collectEnrollRouters(backends) {
    const names = [];
    const seen = new Set();
    function add(name) {
      if (typeof name !== 'string' || !name || seen.has(name)) return;
      seen.add(name);
      names.push(name);
    }
    for (const name of STANDARD_ROUTERS) if (backends.some(b => b.name === name)) add(name);
    const extras = [];
    if (Array.isArray(backends)) {
      for (const b of backends) {
        if (!b || typeof b !== 'object' || typeof b.name !== 'string') continue;
        const name = b.name.trim();
        if (!name || NON_ENROLL_ROUTERS.has(name) || STANDARD_ROUTERS.includes(name)) continue;
        extras.push(name);
      }
    }
    extras.sort();
    for (const name of extras) add(name);
    return names;
  }

  function updateEnrollTargetFields() {
    const target = byId('enroll-target').value;
    const isNew = target === '__new__';
    byId('enroll-modelfile-field').hidden = target !== 'llm';
    byId('enroll-modelfile').disabled = target !== 'llm';
    byId('enroll-import').disabled = target !== 'llm';
    const nameField = byId('enroll-new-name-field');
    const urlField = byId('enroll-url-field');
    const nameInput = byId('enroll-name');
    const urlInput = byId('enroll-url');
    if (nameField.hidden !== !isNew) nameField.hidden = !isNew;
    if (urlField.hidden !== !isNew) urlField.hidden = !isNew;
    if (nameInput.disabled !== !isNew) nameInput.disabled = !isNew;
    if (urlInput.disabled !== !isNew) urlInput.disabled = !isNew;
    if (nameInput.required !== isNew) nameInput.required = isNew;
    if (urlInput.required !== isNew) urlInput.required = isNew;
  }

  function syncEnrollTargets(backends) {
    const select = byId('enroll-target');
    const names = collectEnrollRouters(backends || []);
    enrollExistingNames = names;
    const key = JSON.stringify(names);
    if (key !== enrollTargetsKey) {
      enrollTargetsKey = key;
      const previous = select.value;
      const hadFocus = document.activeElement === select;
      const options = names.map(name => new Option(name, name));
      options.push(new Option('New llama.cpp router…', '__new__'));
      select.replaceChildren(...options);
      let chosen = '';
      if (pendingEnrollTarget && names.includes(pendingEnrollTarget)) chosen = pendingEnrollTarget;
      else if (previous && (names.includes(previous) || previous === '__new__')) chosen = previous;
      else if (names.includes('llm')) chosen = 'llm';
      else chosen = names[0] || '__new__';
      select.value = chosen;
      if (hadFocus) select.focus({ preventScroll: true });
    } else if (pendingEnrollTarget && names.includes(pendingEnrollTarget)) {
      select.value = pendingEnrollTarget;
    }
    pendingEnrollTarget = '';
    updateEnrollTargetFields();
  }

  async function submitEnroll() {
    if (!token || unauthorized || enrollBusy) return;
    const targetSelect = byId('enroll-target');
    const target = targetSelect.value;
    const isNew = target === '__new__';
    const nameInput = byId('enroll-name');
    const modelInput = byId('enroll-model');
    const peakInput = byId('enroll-peak_mib');
    const urlInput = byId('enroll-url');
    const name = isNew ? nameInput.value.trim() : target;
    const model = modelInput.value.trim();
    const peakRaw = peakInput.value.trim();
    const url = isNew ? urlInput.value.trim() : '';

    if (!target) {
      showMessage('Select a router for the model.', 'error', 'enroll');
      targetSelect.focus();
      return;
    }
    if (isNew) {
      if (!name || name.length > 63 || !/^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?$/.test(name)) {
        showMessage('New router name must be a lowercase slug using letters, digits and hyphens (max 63 characters).', 'error', 'enroll');
        nameInput.focus();
        return;
      }
      if (STANDARD_ROUTERS.includes(name) || enrollExistingNames.includes(name)) {
        showMessage('Router "' + name + '" already exists. Select it from the Router list to add a model.', 'error', 'enroll');
        nameInput.focus();
        return;
      }
    }
    if (!model) {
      showMessage('Enter a model ID.', 'error', 'enroll');
      modelInput.focus();
      return;
    }
    if (model.length > MODEL_ID_MAX || /[\x00-\x1f\x7f]/.test(model)) {
      showMessage('Model ID must be one line and at most ' + MODEL_ID_MAX + ' characters.', 'error', 'enroll');
      modelInput.focus();
      return;
    }
    const peak = peakRaw === '' ? NaN : Number(peakRaw);
    if (!Number.isInteger(peak) || peak < 1 || peak > ENROLL_PEAK_MAX) {
      showMessage('Peak VRAM must be an integer between 1 and ' + ENROLL_PEAK_MAX + ' MiB.', 'error', 'enroll');
      peakInput.focus();
      return;
    }
    if (isNew) {
      const match = /^http:\/\/([a-z0-9](?:[a-z0-9-]*[a-z0-9])?):([0-9]{1,5})$/.exec(url);
      const port = match ? Number(match[2]) : 0;
      if (!match || port < 1 || port > 65535) {
        showMessage('Router URL must be http://<docker-service>:port on the inference network, with no path.', 'error', 'enroll');
        urlInput.focus();
        return;
      }
    }

    const payload = { name: name, model: model, peak_mib: peak };
    if (isNew) payload.url = url;
    const editor = byId('enroll-modelfile');
    if (target === 'llm' && editor.value.trim()) payload.modelfile = editor.value;
    const body = JSON.stringify(payload);
    if (new TextEncoder().encode(body).length > 8192) {
      showMessage('Enrollment exceeds 8 KiB. Shorten the Modelfile.', 'error', 'enroll');
      return;
    }

    const gen = authGeneration;
    enrollBusy = true;
    applyEnrollButtonState();

    try {
      await apiRequest('/api/enroll', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: body
      });
      if (gen !== authGeneration) return;
      pendingEnrollTarget = name;
      modelInput.value = '';
      peakInput.value = '';
      if (target === 'llm') editor.value = '';
      if (isNew) {
        nameInput.value = '';
        urlInput.value = '';
      }
      showMessage('Enrolled ' + model + ' on ' + name + '.', 'ok', 'enroll');
      await refreshAfterMutation();
    } catch (err) {
      if (gen !== authGeneration) return;
      if (err && err.status === 401) {
        handleUnauthorized();
        return;
      }
      const message = err && err.message ? err.message : 'Unknown error';
      showMessage('Enroll failed: ' + message, 'error', 'enroll');
    } finally {
      enrollBusy = false;
      applyEnrollButtonState();
    }
  }

  function policyInput(key) {
    return byId('policy-' + key);
  }

  function fillPolicyForm(policy) {
    const p = policy && typeof policy === 'object' ? policy : {};
    for (const key of POLICY_FIELDS) {
      const input = policyInput(key);
      if (!input) continue;
      const value = num(p[key]);
      const next = value === null ? '' : String(value);
      if (input.value !== next) input.value = next;
    }
    policyDirty = false;
    setText(byId('policy-note'), '');
  }

  function renderPolicy(policy) {
    if (!policyDirty) fillPolicyForm(policy);
  }

  function actionMessage(action, name) {
    const target = name ? ' for ' + name : '';
    switch (action) {
      case 'load':
        return 'Load requested' + target + ' into VRAM.';
      case 'unload':
        return 'Unload requested' + target + '; its context may be parked in RAM.';
      case 'drop':
        return 'Drop saved RAM contexts requested' + target + '.';
      case 'drop-all':
        return 'Drop all saved RAM contexts requested.';
      case 'release':
        return 'Release requested: unloads models from VRAM and may park contexts in RAM.';
      case 'pause':
        return 'Pause requested: new admissions block after the current job.';
      case 'resume':
        return 'Resume requested.';
      default:
        return 'Action requested.';
    }
  }

  async function runAction(action, name, model) {
    if (!token || unauthorized || actionBusy) return;
    const gen = authGeneration;
    actionBusy = true;
    applyControlState();

    const payload = { action: action };
    if (name) payload.name = name;
    if (model) payload.model = model;

    try {
      await apiRequest('/api/action', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(payload)
      });
      if (gen !== authGeneration) return;
      showMessage(actionMessage(action, name), 'ok', 'action');
      await refreshAfterMutation();
    } catch (err) {
      if (gen !== authGeneration) return;
      if (err && err.status === 401) {
        handleUnauthorized();
        return;
      }
      const message = err && err.message ? err.message : 'Unknown error';
      showMessage('Action failed: ' + message, 'error', 'action');
    } finally {
      actionBusy = false;
      applyControlState();
    }
  }

  async function submitPolicy() {
    if (!token || unauthorized || policyBusy) return;
    const values = {};
    for (const key of POLICY_FIELDS) {
      const input = policyInput(key);
      if (!input) return;
      const raw = input.value.trim();
      const value = raw === '' ? NaN : Number(raw);
      const max = POLICY_MAX[key];
      if (!Number.isInteger(value) || value < 0 || value > max) {
        showMessage(POLICY_LABELS[key] + ' must be an integer between 0 and ' + max + '.', 'error', 'policy');
        input.focus();
        return;
      }
      values[key] = value;
    }

    const gen = authGeneration;
    policyBusy = true;
    applyPolicyButtonState();

    try {
      await apiRequest('/api/policy', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(values)
      });
      if (gen !== authGeneration) return;
      policyDirty = false;
      byId('policy-note').textContent = '';
      showMessage('Resource limits saved.', 'ok', 'policy');
      await refreshAfterMutation();
    } catch (err) {
      if (gen !== authGeneration) return;
      if (err && err.status === 401) {
        handleUnauthorized();
        return;
      }
      const message = err && err.message ? err.message : 'Unknown error';
      showMessage('Limits save failed: ' + message, 'error', 'policy');
    } finally {
      policyBusy = false;
      applyPolicyButtonState();
    }
  }

  function markPolicyDirty() {
    if (!policyDirty) {
      policyDirty = true;
      byId('policy-note').textContent = 'Unsaved changes';
    }
    applyPolicyButtonState();
  }

  function clearServices() {
    for (const entry of serviceNodes.values()) entry.el.remove();
    serviceNodes.clear();
    serviceBusy.clear();
    serviceControlAvailable = false;
    byId('services').replaceChildren();
    byId('service-control-note').textContent = '';
    byId('stack').hidden = true;
  }

  function wireEvents() {
    byId('token-toggle').addEventListener('click', function () {
      const panel = byId('auth-panel');
      if (panel.hidden) {
        byId('token-input').value = '';
        showAuthPanel(token ? 'Token is stored in this browser.' : 'Token file: ' + TOKEN_FILE_HINT + '.', true);
      } else {
        hideAuthPanel();
      }
    });

    byId('auth-form').addEventListener('submit', function (ev) {
      ev.preventDefault();
      const input = byId('token-input');
      const value = input.value.trim();
      if (!value) {
        byId('auth-state').textContent = 'Enter a token first.';
        input.focus();
        return;
      }
      if (!storeToken(value)) {
        byId('auth-state').textContent = 'Could not save the token in this browser.';
        return;
      }
      authGeneration += 1;
      token = value;
      unauthorized = false;
      input.value = '';
      byId('auth-state').textContent = 'Token stored in this browser.';
      hideAuthPanel();
      setConnection('idle', 'Connecting');
      refreshAfterMutation();
    });

    byId('forget-token').addEventListener('click', function () {
      authGeneration += 1;
      removeStoredToken();
      token = '';
      unauthorized = true;
      clearTimeout(pollTimer);
      pollTimer = null;
      actionBusy = false;
      policyBusy = false;
      policyDirty = false;
      enrollBusy = false;
      pendingEnrollTarget = '';
      lastStatus = null;
      lastUpdated = null;
      backendCards.clear();
      byId('backend-list').replaceChildren();
      clearServices();
      byId('policy-note').textContent = '';
      byId('dashboard').hidden = true;
      const pauseBadge = byId('pause-badge');
      pauseBadge.className = 'badge badge-muted';
      pauseBadge.textContent = 'Status unknown';
      setConnection('idle', 'Not connected');
      hideMessage();
      showAuthPanel('Token removed from this browser. Token file: ' + TOKEN_FILE_HINT + '.', false);
      applyControlState();
      applyPolicyButtonState();
      applyEnrollButtonState();
      applyServiceButtonStates();
    });

    byId('btn-pause').addEventListener('click', function () {
      const paused = lastStatus ? Boolean(lastStatus.paused) : false;
      runAction(paused ? 'resume' : 'pause');
    });

    byId('btn-release').addEventListener('click', function () {
      runAction('release');
    });

    byId('btn-drop-all').addEventListener('click', function () {
      runAction('drop-all');
    });

    byId('policy-form').addEventListener('input', function () {
      markPolicyDirty();
    });

    byId('policy-form').addEventListener('submit', function (ev) {
      ev.preventDefault();
      submitPolicy();
    });

    byId('policy-reset').addEventListener('click', function () {
      if (policyBusy || !lastStatus) return;
      fillPolicyForm(lastStatus.policy);
      applyPolicyButtonState();
    });

    byId('enroll-target').addEventListener('change', function () {
      updateEnrollTargetFields();
    });

    byId('enroll-import').addEventListener('change', async function () {
      const file = this.files[0];
      if (!file) return;
      this.value = '';
      if (file.size > 8192) {
        showMessage('Choose a Modelfile text file under 8 KiB, not the GGUF.', 'error', 'enroll');
        return;
      }
      try {
        byId('enroll-modelfile').value = await file.text();
      } catch (err) {
        showMessage('Could not read the local Modelfile.', 'error', 'enroll');
      }
    });

    byId('enroll-form').addEventListener('submit', function (ev) {
      ev.preventDefault();
      submitEnroll();
    });

    document.addEventListener('visibilitychange', function () {
      if (document.hidden) {
        clearTimeout(pollTimer);
        pollTimer = null;
      } else if (token && !unauthorized) {
        refresh();
      }
    });
  }

  function init() {
    token = readStoredToken();
    updateEnrollTargetFields();
    wireEvents();
    applyControlState();
    applyPolicyButtonState();
    applyEnrollButtonState();

    if (token) {
      hideAuthPanel();
      byId('auth-state').textContent = 'Token is stored in this browser.';
      setConnection('idle', 'Connecting');
      refresh();
    } else {
      unauthorized = true;
      setConnection('idle', 'No token');
      showAuthPanel('Paste the manager API token from ' + TOKEN_FILE_HINT + ' to view status.', false);
    }
  }

  init();
})();
