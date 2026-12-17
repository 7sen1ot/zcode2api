'use strict';

const Z2ARegistration = (() => {
  let current = null;
  const endpoint = '/api/accounts/registration';
  const active = state => state && ['preparing', 'running', 'stopping'].includes(state.status);

  function open(groups) {
    if (current) return;
    const form = h(`<form class="dialog-form registration-form">
      <fieldset class="registration-fields" disabled>
        <div class="dialog-grid">
          <label class="dialog-field">目标账号数<input name="count" type="number" min="1" max="1000" step="1" value="5" required></label>
          <label class="dialog-field">并发数量<input name="workers" type="number" min="1" max="20" step="1" value="3" required></label>
          <label class="dialog-field">邮箱服务<select name="mail"><option value="auto">自动选择</option><option value="cf">Cloudflare 邮箱</option><option value="buzz">Buzz 邮箱</option><option value="mailtm">mail.tm</option></select></label>
          <label class="dialog-field">目标分组<select name="group_id"><option value="">自动分配</option>${groups.filter(group => !group.family_filter || group.family_filter === 'zai').map(group => `<option value="${esc(group.id)}">${esc(group.name)}</option>`).join('')}</select></label>
          <label class="dialog-field registration-wide">注册网络<select name="network"><option value="direct">服务端直连</option><option value="pool">本项目代理池</option><option value="url">指定代理</option><option value="provider">代理服务商</option></select></label>
          <label class="dialog-field registration-wide" data-proxy-url hidden>代理地址<input name="proxy_url" type="text" autocomplete="off" spellcheck="false" placeholder="http://主机:端口" disabled></label>
          <label class="dialog-field registration-wide" data-proxy-provider hidden>代理服务商<select name="proxy_provider" disabled><option value="nov">Nov</option><option value="kdl">快代理</option></select></label>
        </div>
        <details class="registration-advanced">
          <summary class="disclosure-link">高级设置</summary>
          <div class="dialog-grid">
            <label class="dialog-field registration-wide">Python 路径<input name="python_path" type="text" autocomplete="off" spellcheck="false" placeholder="留空自动查找"></label>
            <div class="dialog-field registration-wide">
              <div class="field-label"><label for="registration-env-path">注册配置文件</label></div>
              <input id="registration-env-path" name="env_path" type="text" autocomplete="off" spellcheck="false" placeholder="默认读取数据目录下 registration/.env">
            </div>
            <label class="dialog-field">最多尝试次数<input name="max_attempts" type="number" min="1" max="3000" step="1" placeholder="自动计算"></label>
            <label class="dialog-field">启动间隔（秒）<input name="stagger_sec" type="number" min="0" max="60" step="1" value="3" required></label>
            <label class="dialog-field">单次超时（秒）<input name="timeout_sec" type="number" min="30" max="900" step="1" value="300" required></label>
            <label class="dialog-field">任务总时限（秒）<input name="deadline_sec" type="number" min="30" max="86400" step="1" value="900" required></label>
          </div>
        </details>
      </fieldset>
      <section class="registration-progress" aria-label="注册任务进度">
        <div class="registration-status"><strong data-status role="status" aria-live="polite">正在读取任务状态…</strong><button type="button" class="btn" data-refresh>${icon('refresh', 14)}刷新状态</button></div>
        <div data-progress hidden>
          <progress value="0" max="1" aria-label="账号注册目标完成进度"></progress>
          <p class="dialog-intro" data-counts></p>
          <p class="dialog-intro" data-reason hidden></p>
          <details class="registration-results" hidden><summary class="disclosure-link">查看每次注册结果</summary><ol></ol></details>
        </div>
      </section>
      <p class="dialog-error error" role="alert" data-error></p>
      <div class="modal-actions"><button type="button" class="btn" data-close>关闭</button><button type="button" class="btn danger" data-stop hidden>停止注册</button><button type="submit" class="btn primary" disabled>开始注册</button></div>
    </form>`);
    const fields = $('fieldset', form), start = $('button[type=submit]', form);
    const stop = $('[data-stop]', form), refresh = $('[data-refresh]', form);
    const error = $('[data-error]', form), progress = $('progress', form);
    let state = null, known = false, pending = false, closed = false, polling = false;
    let timer = null, readController = null, readVersion = 0, errorSource = '';
    let imported = 0, taskId = '', accountsDirty = false;
    const details = $('.registration-results', form), list = $('ol', details);
    const lifetime = new AbortController();

    function refreshAccounts() {
      if (!accountsDirty || !TOKEN || currentPage !== 'accounts' || $('#app-view').classList.contains('hidden')) return;
      accountsDirty = false;
      void render({ swap: true });
    }
    function cleanup() {
      closed = true;
      clearTimeout(timer);
      readController?.abort();
      lifetime.abort();
      current = null;
      refreshAccounts();
    }
    const dialog = modal('注册 Z.ai 账号', form, cleanup);
    current = { close: () => { delete form.dataset.submitting; dialog.close(); } };
    form.addEventListener('invalid', event => {
      const details = event.target.closest('details');
      if (details) details.open = true;
    }, true);
    function showError(message, source) {
      error.textContent = message;
      errorSource = source;
    }
    function syncControls() {
      const running = active(state);
      fields.disabled = pending || !known || running;
      start.disabled = pending || !known || running;
      start.textContent = pending ? '正在提交…' : running ? '注册进行中' : state?.status && state.status !== 'idle' ? '再次注册' : '开始注册';
      stop.hidden = !running;
      stop.disabled = pending || !known || state?.status === 'stopping';
      stop.textContent = state?.status === 'stopping' ? '正在停止…' : '停止注册';
      refresh.disabled = pending || polling;
      form.querySelectorAll('select').forEach(syncSelect);
    }
    function paint(next) {
      state = next;
      known = true;
      if (taskId !== state.id) {
        taskId = state.id;
        imported = 0;
        list.replaceChildren();
      }
      if (Number(state.imported) > imported) { imported = Number(state.imported); accountsDirty = true; }
      const labels = { idle: '尚无注册任务', preparing: '正在准备注册环境', running: '正在后台注册', stopping: '正在停止，等待当前任务退出', done: '注册已完成', cancelled: '注册已停止', failed: '注册已结束，目标未全部完成' };
      $('[data-status]', form).textContent = labels[state.status] || '任务状态待确认';
      const hasTask = Boolean(state.id);
      $('[data-progress]', form).hidden = !hasTask;
      if (hasTask) {
        const saved = (Number(state.imported) || 0) + (Number(state.skipped) || 0);
        progress.max = Math.max(1, Number(state.target) || 1);
        progress.value = Math.min(progress.max, saved);
        $('[data-counts]', form).textContent = `目标 ${saved}/${state.target} · 新增 ${state.imported || 0} · 重复 ${state.skipped || 0} · 失败 ${state.failed || 0} · 已完成尝试 ${state.completed || 0}/${state.attempted || 0}`;
        const reason = $('[data-reason]', form);
        reason.textContent = state.reason || '';
        reason.hidden = !state.reason || state.status === 'done';
        // Older servers return the entire append-only list. Skip its rendered prefix.
        const results = (state.results || []).slice(list.childElementCount - (state.results_offset || 0));
        for (const result of results.sort((a, b) => a.index - b.index)) {
          const row = h(`<li data-index="${esc(result.index)}">
            <div class="registration-result-heading"><strong>${clippedText(result.email || `第 ${result.index} 次尝试`)}</strong><span class="${result.exit_code === 0 ? 'ok-text' : 'error'}">${result.exit_code === 0 ? result.imported ? '已入库' : '重复账号，已跳过' : '未完成'}</span></div>
            ${result.error ? `<p class="dialog-intro">${esc(result.error)}</p>` : ''}
            ${result.log_file ? `<button type="button" class="btn registration-log" data-log="${esc(result.log_file)}">${icon('copy', 12)}复制日志路径</button>` : ''}
          </li>`);
          let before = null;
          for (let item = list.lastElementChild; item && Number(item.dataset.index) > result.index; item = item.previousElementSibling) before = item;
          list.insertBefore(row, before);
        }
        details.hidden = !list.childElementCount;
      }
      syncControls();
      if (!active(state)) refreshAccounts();
    }
    function schedule(delay = 2000) {
      clearTimeout(timer);
      if (!closed && TOKEN && (!known || active(state))) timer = setTimeout(loadStatus, delay);
    }
    async function loadStatus() {
      if (closed || pending || polling) return;
      polling = true;
      const version = ++readVersion;
      readController = new AbortController();
      syncControls();
      try {
        const url = taskId ? endpoint + '?' + new URLSearchParams({ task: taskId, after: list.childElementCount }) : endpoint;
        const next = await api(url, { cache: 'no-store', timeout: 15000, signal: readController.signal });
        if (closed || version !== readVersion) return;
        if (errorSource === 'status') showError('', '');
        paint(next);
      } catch (failure) {
        if (closed || version !== readVersion) return;
        known = false;
        showError(`无法确认注册任务状态：${failure.message}。正在自动重试。`, 'status');
      } finally {
        if (!closed && version === readVersion) {
          polling = false;
          syncControls();
          schedule(known ? 2000 : 5000);
        }
      }
    }
    function beginMutation() {
      pending = true;
      clearTimeout(timer);
      readVersion++;
      readController?.abort();
      polling = false;
      form.dataset.submitting = 'true';
      showError('', '');
      syncControls();
    }
    function finishMutation() {
      pending = false;
      delete form.dataset.submitting;
      if (!closed) { syncControls(); schedule(0); }
    }
    form.addEventListener('submit', async event => {
      event.preventDefault();
      if (pending || !known || active(state) || !form.reportValidity()) return;
      const inputs = form.elements;
      const body = { count: Number(inputs.count.value), workers: Number(inputs.workers.value), mail: inputs.mail.value, network: inputs.network.value, group_id: inputs.group_id.value || null };
      for (const key of ['max_attempts', 'stagger_sec', 'timeout_sec', 'deadline_sec']) {
        if (inputs[key].value !== '') body[key] = Number(inputs[key].value);
      }
      for (const key of ['python_path', 'env_path']) {
        if (inputs[key].value.trim()) body[key] = inputs[key].value.trim();
      }
      if (body.network === 'url') body.proxy_url = inputs.proxy_url.value.trim();
      if (body.network === 'provider') body.proxy_provider = inputs.proxy_provider.value;
      if (body.max_attempts && body.max_attempts < body.count) {
        showError('最多尝试次数不能小于目标账号数。', 'mutation');
        return;
      }
      beginMutation();
      try {
        const next = await api(endpoint, { method: 'POST', body, timeout: 30000, signal: lifetime.signal });
        if (!closed) paint(next);
      } catch (failure) {
        if (!closed) { known = false; showError(failure.message, 'mutation'); }
      } finally { finishMutation(); }
    });
    stop.addEventListener('click', async () => {
      if (pending || !known || !active(state) || state.status === 'stopping') return;
      beginMutation();
      try {
        await api(`${endpoint}/cancel`, { method: 'POST', timeout: 15000, signal: lifetime.signal });
        if (!closed) paint({ ...state, status: 'stopping' });
      } catch (failure) {
        if (!closed) { known = false; showError(failure.message, 'mutation'); }
      } finally { finishMutation(); }
    });
    function syncNetwork() {
      const network = form.elements.network.value;
      $('[data-proxy-url]', form).hidden = network !== 'url';
      form.elements.proxy_url.disabled = network !== 'url';
      form.elements.proxy_url.required = network === 'url';
      $('[data-proxy-provider]', form).hidden = network !== 'provider';
      form.elements.proxy_provider.disabled = network !== 'provider';
      syncSelect(form.elements.proxy_provider);
    }
    form.elements.network.addEventListener('change', syncNetwork);
    refresh.addEventListener('click', () => { clearTimeout(timer); void loadStatus(); });
    $('[data-close]', form).addEventListener('click', () => dialog.close());
    form.addEventListener('click', event => {
      const button = event.target.closest('[data-log]');
      if (button) void copyText(button.dataset.log, '日志路径已复制', '请手动复制日志路径', button);
    });
    syncNetwork();
    void loadStatus();
  }

  return { open, close: () => current?.close() };
})();
