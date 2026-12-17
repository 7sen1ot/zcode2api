'use strict';

const SETTINGS_GROUPS = [
  ['服务', [['gateway', '网关与模型'], ['template', '请求模板'], ['poll', '额度轮询']]],
  ['连接', [['proxy', '出站代理'], ['captcha', '上游安全验证']]],
  ['维护', [['log-retention', '日志保留'], ['update', '版本更新']]],
];
const SETTINGS_SECTIONS = SETTINGS_GROUPS.flatMap(([, sections]) => sections);
const DEFAULT_SETTINGS_SECTION = SETTINGS_SECTIONS[0][0];
const SETTINGS_JSON_COMMENTS = {
  retry: {
    backoff_factor: '重试等待时间的增长倍数',
    base_delay_ms: '首次退避等待时间（毫秒）',
    busy_wait_sec: '等待可用账号的时限（秒）',
    jitter: '随机调整等待时间，分散重试',
    max_attempts: '常规失败的尝试次数上限',
    max_delay_ms: '加入抖动前的退避上限（毫秒）',
    min_request_window_sec: '账号卡最短剩余有效期（秒）',
    rate_limit_retry_interval_ms: '上游未指定时的限流重试间隔（毫秒）',
    total_budget_ms: '排队与故障重试的总预算（毫秒）',
  },
  http: {
    first_token_timeout_ms: '等待首次模型输出的时限',
    idle_timeout_ms: '上游无有效响应的最长等待时间',
    total_timeout_ms: '单次推理的总时限，0 表示不限',
  },
};
const compactSettings = matchMedia('(max-width: 759px)');
let settingsSection = '';
let showSettingsSection = null;
let flushSettingsDraft = null;
window.addEventListener('pagehide', () => flushSettingsDraft?.());
compactSettings.addEventListener('change', () => showSettingsSection?.());

function formatSettingsJSON(value, comments) {
  const json = JSON.stringify(value, null, 2) ?? '';
  return json.replace(/^  "([\w.-]+)":[^\n]*/gm, (line, key) =>
    Object.prototype.hasOwnProperty.call(comments, key) ? `${line}  ## ${comments[key]}` : line);
}

function parseSettingsJSON(text) {
  // Match quoted strings first to preserve ## inside JSON keys and values.
  const json = text.replace(/"(?:[^"\\\r\n]|\\[^\r\n])*"|##[^\r\n]*/g, token =>
    token.startsWith('##') ? '' : token);
  return JSON.parse(json);
}

function readSettingsSection(section) {
  return SETTINGS_SECTIONS.some(([id]) => id === section) ? section : '';
}

function settingsNavMarkup() {
  return `<nav class="settings-nav" aria-label="设置分类">${SETTINGS_GROUPS.map(([name, sections]) => `
    <div class="settings-nav-group">
      <h2>${name}</h2>
      <div class="settings-nav-list">${sections.map(([id, label]) => `
        <a class="settings-link" data-settings-link="${id}" href="${UI.routeHash('settings', { section: id })}">
          <span class="settings-link-label">${label}${id === 'update' ? '<span class="settings-link-status" id="update-summary" hidden></span>' : ''}</span>
          ${icon('chevron-right', 13)}
        </a>`).join('')}</div>
    </div>`).join('')}</nav>`;
}

function settingsPanel(id, content) {
  const [, label] = SETTINGS_SECTIONS.find(([section]) => section === id);
  return `<section class="settings-panel" id="${id}-panel" data-settings-panel="${id}" aria-labelledby="${id}-heading" hidden>
    <h2 id="${id}-heading" tabindex="-1">${label}</h2>
    <div class="settings-panel-body">${content}</div>
  </section>`;
}

function selectSettingsSection(section, { focus = true, replace = false } = {}) {
  if (settingsSection === section) return;
  settingsSection = section;
  syncRoute(replace);
  showSettingsSection?.({ focus });
}

function bindSettingsSections(main, onSectionChange) {
  const layout = $('.settings-layout', main);
  const form = $('#settings-form', layout);
  const panels = $$('[data-settings-panel]', form);
  const links = $$('[data-settings-link]', layout);
  let previous = null;

  showSettingsSection = ({ focus = false } = {}) => {
    if (!layout.isConnected) return false;
    const selected = settingsSection || DEFAULT_SETTINGS_SECTION;
    const panel = panels.find(node => node.dataset.settingsPanel === selected);
    const changed = previous !== settingsSection;
    if (changed) {
      if (openSelection && form.contains(openSelection.wrapper)) openSelection.close();
      if (activeHint && form.contains(activeHint)) closeHint();
    }
    main.classList.toggle('settings-detail', !!settingsSection);
    for (const node of panels) node.hidden = node !== panel;
    for (const link of links) {
      if (link.dataset.settingsLink === selected && (settingsSection || !compactSettings.matches)) link.setAttribute('aria-current', 'location');
      else link.removeAttribute('aria-current');
    }
    if (changed && previous !== null) onSectionChange(selected);
    if (changed && focus) {
      window.scrollTo({ top: 0, behavior: 'instant' });
      if (compactSettings.matches) {
        const target = settingsSection ? $('h2', panel) : links.find(link => link.dataset.settingsLink === previous) || links[0];
        target.focus({ preventScroll: true });
      }
    }
    previous = settingsSection;
    return true;
  };

  main.querySelector('.settings-nav').addEventListener('click', e => {
    const link = e.target.closest('[data-settings-link]');
    if (!link || !isPlainLinkClick(e)) return;
    e.preventDefault();
    selectSettingsSection(link.dataset.settingsLink);
  });
  main.querySelector('.settings-back').addEventListener('click', e => {
    if (!isPlainLinkClick(e)) return;
    e.preventDefault();
    selectSettingsSection('');
  });
  showSettingsSection();
}

async function pageSettings(main, read) {
  const s = await read('/api/settings');
  flushSettingsDraft?.();
  const { captcha: browserSettings, ...httpParams } = s.http;
  const captcha = {
    playwright_path: '', browser_path: '', node_path: 'node', timeout_ms: 30000,
    ...browserSettings,
  };
  const proxy = { enabled: false, source: 'manual', urls: [], subscription_url: '', preferred_node: '', mihomo_path: 'mihomo', refresh_interval_sec: 3600, ...s.outbound_proxy };
  const proxyText = Array.isArray(proxy.urls) ? proxy.urls.join('\n') : typeof proxy.urls === 'string' ? proxy.urls : '';
  const subagentFields = {
    zcode_subagent_insert_enabled: 's-subagent-insert',
    zcode_subagent_harness_enabled: 's-subagent-harness',
    zcode_subagent_files_enabled: 's-subagent-files',
    zcode_subagent_comments_enabled: 's-subagent-comments',
    zcode_subagent_finishing_work_enabled: 's-subagent-finishing-work',
    zcode_subagent_memory_notes_enabled: 's-subagent-memory-notes',
  };
  main.innerHTML = `<header class="pagehead settings-header">
      <h1 class="tt" id="settings-title">设置</h1>
      <a class="settings-back" href="${UI.routeHash('settings')}">${icon('chevron-left', 16)}所有设置</a>
      <div class="settings-actions">
        <span class="settings-dirty" id="settings-dirty" aria-hidden="true" hidden>未保存</span>
        <button type="submit" form="settings-form" class="btn primary settings-save" id="s-save" aria-describedby="settings-state" disabled>保存设置</button>
      </div>
    </header>
    <p id="settings-state" class="visually-hidden" role="status" aria-live="polite"></p>
    <p id="settings-error" class="inline-notice error hidden" role="alert"></p>
    <div class="settings-layout">
      ${settingsNavMarkup()}
      <form id="settings-form" class="settings-form control-comfortable" novalidate>
      ${settingsPanel('update', settingsUpdateMarkup(s.github_update_mirror))}
      ${settingsPanel('log-retention', `<div class="settings-fields">
        <label class="f" for="s-log-retention">调用记录保留天数<input id="s-log-retention" type="number" min="1" step="1" required value="${esc(s.usage_log_retention_days)}"></label>
      </div>`)}
      ${settingsPanel('template', `
        <div class="settings-fields"><label class="f" for="s-template-mode"><span>模板类型</span><select id="s-template-mode" required><option value="main">main（默认）</option><option value="subagent">subagent</option></select></label></div>
        <div class="settings-stack template-custom-fields" id="s-subagent-options" hidden>
          <div class="template-identity"><code aria-label="固定身份标识">You are ZCode, an interactive agent</code></div>
          <div class="settings-fields" role="group" aria-label="subagent 可选正文">
            <label class="settings-check"><input id="s-subagent-insert" type="checkbox"><span>Web 插入内容</span></label>
            <label class="settings-check"><input id="s-subagent-harness" type="checkbox"><span>Harness</span></label>
            <label class="settings-check"><input id="s-subagent-files" type="checkbox"><span>Files &amp; URLs</span></label>
            <label class="settings-check"><input id="s-subagent-comments" type="checkbox"><span>Inline Code Comments</span></label>
            <label class="settings-check"><input id="s-subagent-finishing-work" type="checkbox"><span>Finishing work</span></label>
            <label class="settings-check"><input id="s-subagent-memory-notes" type="checkbox"><span>Memory, notes and feedback</span></label>
          </div>
          <div class="code-field template-custom-fields" id="s-template-custom-fields" hidden><label class="f" for="s-subagent-template"><span>插入内容</span></label><textarea id="s-subagent-template" class="code-input" rows="10" spellcheck="false" maxlength="262144" placeholder="留空使用 internal/server/system-prompt.md">${esc(s.zcode_subagent_template || '')}</textarea></div>
        </div>
      `)}
      ${settingsPanel('poll', `<div class="settings-fields">
        <label class="f">轮询间隔（秒）<input id="s-poll" type="number" min="1" step="any" required value="${s.poll_interval_sec}"></label>
        <label class="f" for="s-jitter"><span>随机抖动（秒）</span><input id="s-jitter" type="number" min="0" step="any" required value="${s.poll_jitter_sec}"></label>
        <label class="f" for="s-conc"><span>并发账号数</span><input id="s-conc" type="number" min="1" max="${RUNTIME?.account_operation_concurrency ?? 3}" step="1" required value="${s.poll_concurrency}"></label>
      </div>`)}
      ${settingsPanel('captcha', `
        <div class="settings-subsection"><h3>领卡与注册</h3><div class="settings-fields">
          <div class="field-group f"><span>服务端浏览器</span><strong>Playwright 无头模式</strong><small id="s-claim-browser-status" class="runtime-status" role="status" aria-live="polite">正在检测浏览器依赖…</small></div>
          <label class="f" for="s-captcha-node"><span>Node.js 可执行文件</span><input id="s-captcha-node" value="${esc(captcha.node_path)}" placeholder="node"><small id="s-node-status" class="runtime-status" role="status" aria-live="polite">检测中…</small></label>
          <label class="f" for="s-playwright-path"><span>Playwright 驱动目录</span><input id="s-playwright-path" value="${esc(captcha.playwright_path)}" placeholder="留空自动检测"><small id="s-playwright-status" class="runtime-status" role="status" aria-live="polite">检测中…</small></label>
          <div class="mihomo-field" id="claim-browser-fields"><div class="mihomo-field-heading"><label for="s-browser-path">浏览器路径</label><span> <button type="button" class="btn proxy-small-button" id="s-browser-install" disabled>检测中…</button></span></div><input id="s-browser-path" value="${esc(captcha.browser_path)}" placeholder="留空自动检测"><small id="s-browser-status" class="runtime-status" role="status" aria-live="polite">检测中…</small></div>
        </div></div>
        <div class="settings-subsection"><h3>领卡验证</h3><div class="settings-fields">
          <label class="f">验证超时（毫秒）<input id="s-captcha-timeout" type="number" min="5000" max="120000" step="1" required value="${captcha.timeout_ms}"></label>
        </div></div>
      `)}
      ${settingsPanel('proxy', `
        <div class="settings-fields"><label class="settings-check" for="s-proxy-enabled"><input id="s-proxy-enabled" type="checkbox" role="switch" ${proxy.enabled ? 'checked' : ''}><span>启用全局代理</span></label>
          <label class="f">代理来源<select id="s-proxy-source"><option value="manual">HTTP / HTTPS 地址列表</option><option value="subscription">节点订阅（需要 Mihomo）</option></select></label></div>
        <div id="proxy-manual-fields" class="settings-fields"><label class="f settings-wide" for="s-proxy-urls"><span>代理地址（每行一个）</span><textarea id="s-proxy-urls" class="code-input" rows="3" spellcheck="false" placeholder="http://127.0.0.1:7890&#10;http://user:password@proxy.example:8080">${esc(proxyText)}</textarea></label></div>
        <div id="proxy-subscription-fields" class="settings-subsection">
          <h3>节点订阅</h3><div class="settings-fields">
          <label class="f settings-wide" for="s-proxy-subscription"><span>HTTPS 订阅地址</span><input id="s-proxy-subscription" type="text" autocomplete="off" spellcheck="false" value="${esc(proxy.subscription_url)}" placeholder="https://provider.example/subscribe?token=…"></label>
          <div class="mihomo-field"><div class="mihomo-field-heading"><label for="s-proxy-mihomo">Mihomo 可执行文件</label><span class="mihomo-field-actions"><a class="text-action" href="https://github.com/MetaCubeX/mihomo/releases/tag/v1.19.33" target="_blank" rel="noopener noreferrer">手动下载</a><button type="button" class="btn proxy-small-button" id="s-mihomo-install" disabled title="安装 Mihomo">安装 Mihomo</button></span></div><input id="s-proxy-mihomo" value="${esc(proxy.mihomo_path)}" placeholder="mihomo"><small id="s-mihomo-status" role="status" aria-live="polite"></small></div>
          <label class="f">订阅刷新间隔（秒）<input id="s-proxy-refresh" type="number" min="60" max="86400" step="1" value="${proxy.refresh_interval_sec}"></label></div>
        </div>
        <input id="s-proxy-node" type="hidden" value="${esc(proxy.preferred_node)}">
        <section class="proxy-node-box" id="proxy-node-box" aria-labelledby="s-proxy-nodes-heading"><div class="proxy-node-heading"><h3 id="s-proxy-nodes-heading">代理节点</h3><span id="s-proxy-node-count">未加载</span></div><div class="proxy-node-content">
          <div class="proxy-test-actions"><small id="s-proxy-node-status" role="status" aria-live="polite"></small><button type="button" class="btn proxy-small-button" id="s-proxy-load">加载节点</button></div>
          <div id="s-proxy-nodes" class="proxy-node-list" role="radiogroup" aria-label="使用的代理节点"></div>
        </div></section>
        <div class="proxy-test-actions"><button type="button" class="btn" id="s-proxy-test">检测当前代理配置</button></div>
        <div id="s-proxy-result" class="proxy-test-results hidden" role="status" aria-live="polite"></div>
      `)}
      ${settingsPanel('gateway', `
        <div class="settings-fields"><label class="f" for="s-level"><span>默认思考强度</span><select id="s-level" required><option value="low">低（low）</option><option value="high">高（high）</option><option value="max">最高（max）</option></select></label></div>
        <div class="settings-fields"><label class="f" for="s-app-version"><span>ZCode 上游版本</span><input id="s-app-version" value="${esc(s.zcode_app_version)}" required maxlength="32" pattern="[0-9]+[.][0-9]+[.][0-9]+" placeholder="4.2.0" title="请输入三段数字，例如 4.2.0" spellcheck="false"></label></div>
        <div class="settings-subsection"><h3>高级参数</h3>
          <div class="settings-fields">
            <div class="code-field">
              <label class="f" for="s-aliases">模型别名（JSON 对象）</label>
              <textarea id="s-aliases" class="code-input" spellcheck="false" rows="6" aria-describedby="s-aliases-hint">${esc(JSON.stringify(s.aliases, null, 2))}</textarea>
              <p id="s-aliases-hint" class="json-hint" data-for="s-aliases" aria-live="polite"></p>
            </div>
            <div class="code-field">
              <label class="f" for="s-retry">重试参数（JSON 对象）</label>
              <textarea id="s-retry" class="code-input" spellcheck="false" rows="6" aria-describedby="s-retry-hint">${esc(formatSettingsJSON(s.retry, SETTINGS_JSON_COMMENTS.retry))}</textarea>
              <p id="s-retry-hint" class="json-hint" data-for="s-retry" aria-live="polite"></p>
            </div>
            <div class="code-field">
              <label class="f" for="s-http">HTTP 超时（JSON 对象，毫秒）</label>
              <textarea id="s-http" class="code-input" spellcheck="false" rows="5" aria-describedby="s-http-hint">${esc(formatSettingsJSON(httpParams, SETTINGS_JSON_COMMENTS.http))}</textarea>
              <p id="s-http-hint" class="json-hint" data-for="s-http" aria-live="polite"></p>
            </div>
          </div>
        </div>`)}
      </form>
    </div>`;
  const form = $('#settings-form'), save = $('#s-save'), status = $('#settings-state'), dirtyIndicator = $('#settings-dirty');
  const updateMirrorMode = $('#s-update-mirror', form), updateMirrorCustom = $('#s-update-mirror-custom', form);
  const updateMirrorValue = () => selectedUpdateMirror(updateMirrorMode.value, updateMirrorCustom.value);
  void mountSettingsUpdate(main, () => updateMirrorValue() !== selectedUpdateMirror(String(s.github_update_mirror ?? ''), ''));
  $('#s-level').value = s.default_reasoning_level || 'low';
  $('#s-template-mode').value = s.zcode_template_mode || 'main';
  for (const [key, id] of Object.entries(subagentFields)) $('#' + id).checked = !!s[key];
  const syncTemplateFields = () => {
    const subagent = $('#s-template-mode').value === 'subagent', insert = subagent && $('#s-subagent-insert').checked, editor = $('#s-subagent-template');
    $('#s-subagent-options').hidden = !subagent;
    for (const id of Object.values(subagentFields)) $('#' + id).disabled = !subagent;
    $('#s-template-custom-fields').hidden = !insert;
    editor.disabled = !insert;
    editor.setCustomValidity(insert && new TextEncoder().encode(editor.value).length > 262144 ? '自定义插入内容不能超过 256 KiB' : '');
  };
  $('#s-proxy-source').value = proxy.source;
  $('#s-proxy-enabled').indeterminate = typeof proxy.enabled !== 'boolean';
  const browserPathFields = { node_path: 's-captcha-node', playwright_path: 's-playwright-path', browser_path: 's-browser-path' };
  const captchaFields = { ...browserPathFields, timeout_ms: 's-captcha-timeout' };
  const scalarFields = {
    poll_interval_sec: 's-poll', poll_jitter_sec: 's-jitter', poll_concurrency: 's-conc',
    usage_log_retention_days: 's-log-retention', default_reasoning_level: 's-level', zcode_app_version: 's-app-version',
    zcode_template_mode: 's-template-mode', zcode_subagent_template: 's-subagent-template', ...subagentFields,
  };
  const proxyFields = {
    enabled: 's-proxy-enabled', source: 's-proxy-source', urls: 's-proxy-urls', subscription_url: 's-proxy-subscription',
    preferred_node: 's-proxy-node', mihomo_path: 's-proxy-mihomo', refresh_interval_sec: 's-proxy-refresh',
  };
  const addressIDs = [proxyFields.urls, proxyFields.subscription_url];
  // Restoring a switch or node without its original address could apply it to a different route.
  const noDraft = new Set([...addressIDs, proxyFields.enabled, proxyFields.source, proxyFields.preferred_node]);
  const fixedOptions = { 's-retry': s.retry, 's-http': httpParams };
  const jsonIDs = ['s-aliases', 's-retry', 's-http'];
  const ids = [...Object.values(scalarFields), ...jsonIDs, ...Object.values(captchaFields), ...Object.values(proxyFields), 's-update-mirror', 's-update-mirror-custom'];
  const fields = Object.fromEntries(ids.map(id => [id, $('#' + id, form)]));
  const valueOf = input => input.indeterminate ? null : input.type === 'checkbox' ? input.checked : input.value;
  let baseline = Object.fromEntries(ids.map(id => [id, valueOf(fields[id])]));
  const values = { ...baseline };
  const dirty = new Set();
  const draftKey = 'z2a_settings_draft';
  let savedAt = '', draftTimer;
  const updateDirty = () => {
    settingsDirty = dirty.size > 0;
    dirtyIndicator.hidden = !settingsDirty || settingsSaving;
    save.disabled = !settingsDirty || settingsSaving;
    save.textContent = settingsSaving ? '正在保存…' : savedAt && !settingsDirty ? '已保存' : '保存设置';
    save.setAttribute('aria-busy', String(settingsSaving));
    status.textContent = settingsSaving ? '正在保存…' : settingsDirty ? '有未保存修改' : savedAt || '所有设置已保存';
    setActionHint(save, status.textContent);
  };
  const writeDraft = () => {
    clearTimeout(draftTimer);
    flushSettingsDraft = null;
    const changes = {};
    for (const id of dirty) {
      if (!noDraft.has(id)) changes[id] = { base: baseline[id], value: values[id] };
    }
    try {
      if (Object.keys(changes).length) sessionStorage.setItem(draftKey, JSON.stringify({ changes }));
      else sessionStorage.removeItem(draftKey);
    } catch {
      status.textContent = '浏览器暂时无法更新草稿，请及时保存';
      setActionHint(save, status.textContent);
    }
  };
  const recordField = input => {
    const id = input.id, value = valueOf(input);
    if (values[id] === value) return false;
    values[id] = value;
    if (value === baseline[id]) dirty.delete(id);
    else dirty.add(id);
    clearTimeout(draftTimer);
    flushSettingsDraft = writeDraft;
    draftTimer = setTimeout(writeDraft, 250);
    return true;
  };
  // Old full-form drafts have no base values. Restoring one could revert
  // server changes made since the draft was captured.
  try {
    const draft = JSON.parse(sessionStorage.getItem(draftKey) || 'null');
    if (draft) {
      let skipped = !draft.changes;
      for (const id of ids) {
        const edit = draft.changes?.[id];
        if (!edit || edit.value === baseline[id]) continue;
        if (noDraft.has(id) || edit.base !== baseline[id] || typeof edit.value !== typeof baseline[id]) { skipped = true; continue; }
        const input = fields[id];
        if (input.type === 'checkbox') input.checked = edit.value;
        else input.value = edit.value;
        recordField(input);
      }
      if (skipped) toast('已跳过旧版草稿或服务器上已变更的设置');
      writeDraft();
    }
  } catch { }
  const syncMirrorFields = () => {
    const custom = updateMirrorMode.value === 'custom';
    $('#update-mirror-custom', form).hidden = !custom;
    updateMirrorCustom.disabled = !custom;
  };
  const validateJSON = id => {
    const box = fields[id], hint = $('#' + id + '-hint', form);
    try {
      const parsed = parseSettingsJSON(box.value);
      if (!parsed || Array.isArray(parsed) || typeof parsed !== 'object') throw new Error('请输入 JSON 对象，而非数组或其他值');
      if (fixedOptions[id]) {
        // The editor shows the whole section, but the API only merges changed keys.
        const expected = Object.keys(fixedOptions[id]), keys = Object.keys(parsed);
        if (id === 's-http' && keys.includes('client_version')) throw new Error('请在“ZCode 上游版本”中设置版本，并从此处移除 client_version');
        if (id === 's-http' && keys.includes('captcha')) throw new Error('请在“上游安全验证”中配置领卡与注册使用的浏览器，并从此处移除 captcha');
        const unknown = keys.find(key => !expected.includes(key));
        if (unknown !== undefined) throw new Error(`无法识别参数“${unknown}”，请检查拼写`);
        const missing = expected.find(key => !keys.includes(key));
        if (missing !== undefined) throw new Error(`缺少参数“${missing}”，请保留该项并修改其值`);
      }
      box.classList.remove('invalid'); box.setAttribute('aria-invalid', 'false'); hint.textContent = ''; hint.classList.remove('error');
      return parsed;
    } catch (error) {
      box.classList.add('invalid'); box.setAttribute('aria-invalid', 'true'); hint.textContent = '配置格式错误：' + error.message; hint.classList.add('error');
      return null;
    }
  };
  const captchaRuntimeOptions = (data = values) => Object.fromEntries(Object.entries(browserPathFields).map(([key, id]) =>
    [key, data[id].trim() || (key === 'node_path' ? 'node' : '')]));
  const manualURLs = text => [...new Set(text.split(/\r?\n/).map(line => line.trim()).filter(Boolean))];
  const outboundValues = (data = values) => ({
    enabled: data['s-proxy-enabled'], source: data['s-proxy-source'],
    urls: manualURLs(data[proxyFields.urls]),
    subscription_url: data['s-proxy-subscription'].trim(),
    subscription_filter: data[proxyFields.subscription_url].trim() === baseline[proxyFields.subscription_url].trim() ? proxy.subscription_filter || '' : '',
    preferred_node: data['s-proxy-node'], mihomo_path: data['s-proxy-mihomo'].trim() || 'mihomo',
    refresh_interval_sec: Number(data['s-proxy-refresh']) || 3600,
  });
  const runtimeFields = { node: $('#s-node-status'), playwright: $('#s-playwright-status'), browser: $('#s-browser-status') };
  const browserInstall = $('#s-browser-install');
  const claimBrowserStatus = $('#s-claim-browser-status');
  const captchaRuntimeIDs = Object.values(browserPathFields);
  let captchaRuntimeRequest, captchaRuntimeTimer, browserInstalling = false, lastRuntime = null;
  const runtimePending = () => {
    browserInstall.disabled = true; lastRuntime = null;
    if (!browserInstalling) browserInstall.textContent = '检测中…';
    claimBrowserStatus.textContent = '正在检测浏览器依赖…'; claimBrowserStatus.classList.remove('warn-text');
    Object.values(runtimeFields).forEach(note => { note.textContent = '检测中…'; note.classList.remove('ok-text', 'warn-text'); note.title = ''; });
  };
  const checkCaptchaRuntime = async () => {
    clearTimeout(captchaRuntimeTimer);
    if (!form.isConnected || settingsSection !== 'captcha' || browserInstalling || captchaRuntimeRequest) return;
    const request = captchaRuntimeRequest = new AbortController();
    runtimePending();
    try {
      const info = await api('/api/settings/captcha/runtime?' + new URLSearchParams(captchaRuntimeOptions()), { signal: request.signal });
      if (!form.isConnected || request !== captchaRuntimeRequest) return;
      if (info.ok === false) throw new Error(info.error || '检测失败');
      for (const [key, note] of Object.entries(runtimeFields)) {
        const state = info[key] || {};
        note.textContent = state.available ? `${key === 'browser' ? '已找到 · ' + state.path.split(/[/\\]/).pop() : '可用'}${state.version ? ' · ' + (key === 'node' ? 'v' : '') + state.version : ''}` : state.message || '不可用';
        note.title = state.path || ''; note.classList.toggle('ok-text', !!state.available); note.classList.toggle('warn-text', !state.available);
      }
      lastRuntime = info;
      claimBrowserStatus.classList.toggle('warn-text', !info.ready);
      browserInstall.disabled = !!info.ready || !info.install_available;
      if (info.ready) {
        claimBrowserStatus.textContent = '已找到浏览器和驱动';
        browserInstall.textContent = '依赖已找到';
      } else if (!info.node?.available) {
        claimBrowserStatus.textContent = '请先配置 Node.js 18 或更高版本';
        browserInstall.textContent = '需配置 Node.js';
      } else {
        const missing = [];
        if (!info.playwright?.available) missing.push('Playwright 驱动');
        if (!info.browser?.installed) missing.push('无头浏览器');
        claimBrowserStatus.textContent = '未找到' + missing.join('和');
        browserInstall.textContent = !info.install_available ? '无法自动安装' : missing.length > 1 ? '安装浏览器与驱动' : '安装' + missing[0];
      }
    } catch (error) {
      if (form.isConnected && request === captchaRuntimeRequest) {
        Object.values(runtimeFields).forEach(note => { note.textContent = '检测失败'; note.title = error.message; note.classList.add('warn-text'); });
        browserInstall.textContent = '检测失败';
        claimBrowserStatus.textContent = '依赖检测失败，请重新打开此面板'; claimBrowserStatus.classList.add('warn-text');
      }
    } finally {
      if (request === captchaRuntimeRequest) captchaRuntimeRequest = null;
    }
  };
  browserInstall.addEventListener('click', async () => {
    if (browserInstall.disabled || !lastRuntime || browserInstalling) return;
    const paths = captchaRuntimeOptions(), runtime = lastRuntime;
    const installBrowser = !lastRuntime.browser?.installed, installDriver = !lastRuntime.playwright?.available;
    const message = installBrowser
      ? '服务端将下载 Chromium Headless Shell，按需安装 Playwright 驱动。下载文件会保留，系统依赖需自行安装。是否继续？'
      : '已找到浏览器，服务端只需安装 Playwright 驱动。是否继续？';
    if (!await confirmAction('安装浏览器运行时', message, '安装', false) || !form.isConnected || runtime !== lastRuntime) return;
    browserInstalling = true; clearTimeout(captchaRuntimeTimer);
    browserInstall.disabled = true; btnLoading(browserInstall, true); browserInstall.textContent = '安装中…';
    if (installBrowser) runtimeFields.browser.textContent = '正在安装 Chromium Headless Shell…';
    if (installDriver) runtimeFields.playwright.textContent = '正在安装 Playwright 驱动…';
    try {
      const response = await api('/api/settings/captcha/browser/install', { method: 'POST', body: { ...paths, install_browser: installBrowser }, timeout: 660000 });
      if (response.ok === false) throw new Error(response.error || '安装失败');
      if (form.isConnected) toast(response.browser_ready ? '安装完成' : '驱动已装，请配置浏览器', 'ok');
    } catch (error) { if (form.isConnected) toast(error.message, 'err'); }
    finally { browserInstalling = false; btnLoading(browserInstall, false); if (form.isConnected) void checkCaptchaRuntime(); }
  });
  const mihomoField = $('#s-proxy-mihomo'), mihomoButton = $('#s-mihomo-install'), mihomoNote = $('#s-mihomo-status');
  const mihomoPath = () => mihomoField.value.trim() || 'mihomo';
  let mihomoRequest, mihomoTimer, mihomoInstalling = false, lastMihomo = {};
  const showMihomoStatus = (info, note = '') => {
    lastMihomo = info;
    const [os, arch] = (info.platform || '').split('/');
    const platform = ({ windows: 'Windows', linux: 'Linux', darwin: 'macOS' })[os] || os;
    if (info.platform) mihomoButton.title = `安装到服务端 ${platform} / ${({ amd64: 'x64', arm64: 'ARM64' })[arch] || arch}`;
    mihomoButton.disabled = mihomoInstalling || !!info.installed || info.supported === false;
    mihomoButton.textContent = info.installed ? '已检测到' : '安装 Mihomo';
    mihomoNote.textContent = note || (info.unavailable ? '暂时无法检测 Mihomo' : info.installed ? info.path || '' : info.supported === false ? '当前平台需手动安装' : '未找到 Mihomo');
    mihomoNote.title = !note && info.installed ? info.path || '' : '';
  };
  const showMihomoChecking = () => {
    mihomoButton.disabled = true;
    mihomoButton.textContent = '安装 Mihomo';
    mihomoNote.textContent = '检测中…';
    mihomoNote.title = '';
  };
  const checkMihomo = async () => {
    clearTimeout(mihomoTimer);
    if (!form.isConnected || settingsSection !== 'proxy' || values['s-proxy-source'] !== 'subscription' || mihomoInstalling || mihomoRequest) return;
    const path = mihomoPath(), request = mihomoRequest = new AbortController();
    showMihomoChecking();
    try {
      const info = await api('/api/settings/proxy/mihomo?path=' + encodeURIComponent(path), { signal: request.signal });
      if (!form.isConnected || request !== mihomoRequest || path !== mihomoPath()) return;
      if (info.ok === false) throw new Error(info.error || '检测失败');
      showMihomoStatus(info);
    } catch (error) {
      if (form.isConnected && request === mihomoRequest) showMihomoStatus({ unavailable: true }, '检测失败：' + error.message);
    } finally {
      if (request === mihomoRequest) mihomoRequest = null;
    }
  };
  let proxyNodes = [], nodeRequest = 0;
  const nodeSource = (data = values) => data[proxyFields.source] === 'subscription'
    ? data[proxyFields.subscription_url].trim() : manualURLs(data[proxyFields.urls]).join('\n');
  const renderProxyNodes = () => {
    const selected = $('#s-proxy-node').value;
    $('#s-proxy-nodes').innerHTML = `<label class="proxy-node-option"><input type="radio" name="proxy-node" value="" ${!selected ? 'checked' : ''}><span><strong>自动选择</strong></span></label>` + proxyNodes.map(node => `<label class="proxy-node-option ${node.unavailable || node.blocked ? 'unavailable' : ''}">
      <input type="radio" name="proxy-node" value="${esc(node.id)}" ${selected === node.id ? 'checked' : ''} ${node.unavailable || node.blocked ? 'disabled' : ''}>
      <span><strong>${clippedText(node.name)}</strong><small>${clippedText(node.protocol || 'HTTP / HTTPS')}</small></span>
      ${node.current ? '<span class="proxy-node-badge current">使用中</span>' : node.unavailable ? '<span class="proxy-node-badge">连接故障</span>' : node.blocked ? '<span class="proxy-node-badge">上游拦截</span>' : ''}
    </label>`).join('');
    $('#s-proxy-node-count').textContent = proxyNodes.length ? `${proxyNodes.length} 个节点` : '暂无节点';
  };
  const loadProxyNodes = async () => {
    const button = $('#s-proxy-load'), status = $('#s-proxy-node-status'), options = outboundValues(), source = nodeSource(), request = ++nodeRequest;
    button.disabled = true; btnLoading(button, true); status.textContent = '正在加载节点…';
    try {
      const response = await api('/api/settings/proxy/nodes', { method: 'POST', body: { outbound_proxy: options } });
      if (!form.isConnected || request !== nodeRequest) return;
      if (response.ok === false) throw new Error(response.error || '加载失败');
      if (options.source !== values['s-proxy-source'] || source !== nodeSource()) { status.textContent = '配置已修改，请重新加载节点。'; return; }
      proxyNodes = response.nodes || []; renderProxyNodes(); button.textContent = '刷新节点';
      status.textContent = $('#s-proxy-node').value && !proxyNodes.some(node => node.id === $('#s-proxy-node').value) ? '指定节点已不在列表中，将使用其他可用节点。' : proxyNodes.length ? '' : '请先填写代理地址或有效的订阅地址。';
    } catch (error) { if (request === nodeRequest && form.isConnected) status.textContent = '加载失败：' + error.message; }
    finally { if (request === nodeRequest) { button.disabled = false; btnLoading(button, false); } }
  };
  renderProxyNodes();
  $('#s-proxy-load').addEventListener('click', loadProxyNodes);
  $('#s-proxy-nodes').addEventListener('change', e => {
    if (e.target.name !== 'proxy-node') return;
    fields['s-proxy-node'].value = e.target.value;
    recordField(fields['s-proxy-node']); updateDirty();
    $('#s-proxy-node-status').textContent = '';
    $('#s-proxy-result').classList.add('hidden');
  });
  const syncNetworkFields = () => {
    const subscription = $('#s-proxy-source').value === 'subscription', enabled = $('#s-proxy-enabled').checked;
    $('#proxy-manual-fields').hidden = subscription;
    $('#proxy-subscription-fields').hidden = !subscription;
    $('#s-proxy-urls').required = enabled && !subscription;
    $('#s-proxy-urls').disabled = subscription;
    for (const id of ['s-proxy-subscription', 's-proxy-mihomo', 's-proxy-refresh']) $('#' + id).disabled = !subscription;
    $('#s-proxy-subscription').required = enabled && subscription;
    $('#s-proxy-refresh').required = subscription;
  };
  const resetProxyNodeSelection = () => {
    const restored = values[proxyFields.source] === baseline[proxyFields.source] && nodeSource() === nodeSource(baseline);
    fields['s-proxy-node'].value = restored ? baseline[proxyFields.preferred_node] : '';
    recordField(fields['s-proxy-node']);
    proxyNodes = []; renderProxyNodes();
    $('#s-proxy-node-status').textContent = restored ? '已恢复原节点设置，可重新加载节点。' : '配置已修改，请加载节点后选择。';
  };
  const onEdit = ({ target }) => {
    const id = target.id;
    // Native and custom selects both emit input followed by change.
    if (fields[id] !== target) return;
    const previousAddress = addressIDs.includes(id) ? nodeSource() : null;
    if (!recordField(target)) return;
    if (jsonIDs.includes(id)) validateJSON(id);
    if (['s-template-mode', 's-subagent-insert', 's-subagent-template'].includes(id)) syncTemplateFields();
    if (id === 's-update-mirror') syncMirrorFields();
    if (id === 's-proxy-enabled' || id === 's-proxy-source') syncNetworkFields();
    if (id === proxyFields.source || (previousAddress !== null && previousAddress !== nodeSource())) resetProxyNodeSelection();
    if (id.startsWith('s-proxy-')) $('#s-proxy-result').classList.add('hidden');
    if (id === 's-proxy-source') void checkMihomo();
    if (id === 's-proxy-mihomo') {
      clearTimeout(mihomoTimer);
      mihomoRequest?.abort(); mihomoRequest = null;
      if (!mihomoInstalling) { showMihomoChecking(); mihomoTimer = setTimeout(checkMihomo, 250); }
    }
    if (captchaRuntimeIDs.includes(id)) {
      clearTimeout(captchaRuntimeTimer);
      captchaRuntimeRequest?.abort(); captchaRuntimeRequest = null;
      runtimePending(); captchaRuntimeTimer = setTimeout(checkCaptchaRuntime, 250);
    }
    updateDirty();
  };
  form.addEventListener('input', onEdit);
  form.addEventListener('change', onEdit);
  mihomoButton.addEventListener('click', async () => {
    clearTimeout(mihomoTimer); mihomoInstalling = true;
    const originalPath = mihomoField.value;
    mihomoButton.disabled = true; btnLoading(mihomoButton, true); mihomoNote.textContent = '正在下载并校验 Mihomo…';
    let installed = false, note = '';
    try {
      const response = await api('/api/settings/proxy/mihomo/install', { method: 'POST', body: {}, timeout: 240000 });
      if (response.ok === false || !response.path) throw new Error(response.error || '安装失败');
      installed = true;
      if (!form.isConnected) return;
      if (mihomoField.value !== originalPath) return;
      mihomoField.value = response.path;
      recordField(mihomoField);
      $('#s-proxy-result').classList.add('hidden');
      updateDirty();
      lastMihomo = { ...lastMihomo, ...response, installed: true };
      note = `已安装 ${response.version}，请保存设置。`;
    } catch (error) { note = '安装失败：' + error.message; }
    finally {
      mihomoInstalling = false; btnLoading(mihomoButton, false);
      const changedPath = installed ? mihomoField.value !== lastMihomo.path : mihomoField.value !== originalPath;
      if (changedPath) void checkMihomo();
      else showMihomoStatus(lastMihomo, note);
    }
  });
  $('#s-proxy-test').addEventListener('click', async () => {
    const button = $('#s-proxy-test'), result = $('#s-proxy-result'), options = outboundValues();
    button.disabled = true; btnLoading(button, true); result.classList.remove('hidden'); result.textContent = '正在连接并检测出口，请稍候…';
    try {
      const response = await api('/api/settings/proxy/test', { method: 'POST', body: { outbound_proxy: options } });
      // Every proxy edit hides the pending result, including node selection.
      if (!form.isConnected || result.classList.contains('hidden')) return;
      const rows = response.results || [], reachable = rows.filter(row => row.reachable).length;
      result.innerHTML = `<details class="proxy-test-details"><summary class="disclosure-heading"><strong>检测结果</strong><span>${rows.length} 个节点 · 可达 ${reachable} · 失败 ${rows.length - reachable}</span></summary><div class="proxy-test-body"><ul>${rows.map(row => `<li><strong>${clippedText(row.name)}</strong><span class="${row.reachable ? 'ok-text' : 'warn-text'}">${esc(row.reachable ? '出口可达' : row.message)}${row.status ? ` · HTTP ${Number(row.status)}` : ''} · ${Number(row.elapsed_ms)} ms</span></li>`).join('')}</ul></div></details>`;
    } catch (error) { result.textContent = '检测失败：' + error.message; }
    finally { button.disabled = false; btnLoading(button, false); }
  });
  jsonIDs.filter(id => dirty.has(id)).forEach(validateJSON);
  syncTemplateFields(); syncNetworkFields(); syncMirrorFields(); updateDirty();
  const openSection = section => {
    if (section === 'captcha') void checkCaptchaRuntime();
    if (section === 'proxy') {
      void checkMihomo();
      if (!nodeRequest && values['s-proxy-enabled'] && nodeSource()) void loadProxyNodes();
    }
  };
  bindSettingsSections(main, openSection);
  openSection(settingsSection);
  form.addEventListener('submit', async e => {
    e.preventDefault();
    if (settingsSaving || !settingsDirty) return;
    const error = $('#settings-error'); error.classList.add('hidden');
    const revealField = field => {
      const panel = field?.closest('[data-settings-panel]');
      if (panel) selectSettingsSection(panel.dataset.settingsPanel, { focus: false, replace: true });
    };
    const parsed = Object.fromEntries(jsonIDs.filter(id => dirty.has(id)).map(id => [id, validateJSON(id)]));
    const invalid = $('.invalid', form);
    if (invalid) {
      revealField(invalid);
      invalid.focus(); return;
    }
    const proxyDirty = Object.values(proxyFields).some(id => dirty.has(id));
    const invalidField = $$(':invalid', form).find(field => proxyDirty || !field.closest('#proxy-panel'));
    if (invalidField) {
      revealField(invalidField);
      invalidField.reportValidity();
      return;
    }
    const submitted = { ...values };
    const changed = (mapping, readValue) => Object.fromEntries(Object.entries(mapping)
      .filter(([, id]) => dirty.has(id))
      .map(([key, id]) => [key, readValue(id, key)]));
    const body = changed(scalarFields, id => fields[id].type === 'number' ? Number(submitted[id]) : submitted[id]);
    if (dirty.has('s-update-mirror') || dirty.has('s-update-mirror-custom')) body.github_update_mirror = updateMirrorValue();
    // Aliases replace a mapping, while retry and HTTP options merge by key.
    if (dirty.has('s-aliases')) body.aliases = parsed['s-aliases'];
    for (const key of ['retry', 'http']) {
      const id = 's-' + key;
      if (!dirty.has(id)) continue;
      const before = fixedOptions[id];
      const entries = Object.entries(parsed[id]).filter(([name, value]) => before[name] !== value);
      if (entries.length) body[key] = Object.fromEntries(entries);
    }
    if (Object.values(captchaFields).some(id => dirty.has(id))) {
      const paths = captchaRuntimeOptions(submitted);
      const options = changed(captchaFields, (id, key) => key === 'timeout_ms' ? Number(submitted[id]) : paths[key]);
      body.http = { ...body.http, captcha: options };
    }
    if (proxyDirty) {
      const options = outboundValues(submitted);
      body.outbound_proxy = changed(proxyFields, (id, key) => options[key]);
      if (!Array.isArray(proxy.urls)) body.outbound_proxy.urls = options.urls;
      if (proxy.subscription_filter && !options.subscription_filter) body.outbound_proxy.subscription_filter = '';
    }
    flushSettingsDraft?.();
    settingsSaving = true; btnLoading(save, true); updateDirty();
    try {
      if (Object.keys(body).length) {
        const response = await api('/api/settings', { method: 'PUT', body });
        if (response.ok === false) throw new Error(response.error || '保存失败');
      }
      if (body.github_update_mirror !== undefined) s.github_update_mirror = body.github_update_mirror;
      if (body.outbound_proxy) Object.assign(proxy, body.outbound_proxy);
      for (const id of Object.keys(fixedOptions)) if (parsed[id]) fixedOptions[id] = parsed[id];
      // Keep any input received while the save was in flight.
      baseline = submitted;
      dirty.clear();
      for (const id of ids) if (values[id] !== baseline[id]) dirty.add(id);
      writeDraft();
      savedAt = '已保存并生效 · ' + new Date().toLocaleTimeString('zh-CN', { hour12: false });
      toast(dirty.size ? '已保存提交的设置，仍有新修改未保存' : '设置已保存', 'ok');
    } catch (err) { error.textContent = '保存失败，修改已保留：' + err.message; error.classList.remove('hidden'); }
    finally { settingsSaving = false; btnLoading(save, false); updateDirty(); }
  });
}

