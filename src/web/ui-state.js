'use strict';

const PAGE_REFRESH_INTERVAL_MS = 30000;
const PAGES = [
  ['dashboard', '仪表盘', 'dashboard'], '|',
  ['accounts', '账号', 'users'], ['claims', '领卡', 'gift'], ['keys', '密钥', 'key'], '|',
  ['usage', '用量', 'trending'], ['logs', '日志', 'scroll'], ['groups', '分组', 'folder'], ['settings', '设置', 'settings'],
];

globalThis.Z2AUI = (() => {
  const pages = PAGES.filter(Array.isArray).map(([page]) => page);
  function readRoute(hash) {
    const [path, search = ''] = String(hash || '').replace(/^#\/?/, '').split('?');
    return { page: pages.includes(path) ? path : 'dashboard', query: Object.fromEntries(new URLSearchParams(search)) };
  }
  function routeHash(page, values = {}) {
    const query = new URLSearchParams();
    for (const [key, value] of Object.entries(values)) {
      if (value !== undefined && value !== null && value !== '') query.set(key, String(value));
    }
    const search = query.toString();
    return `#/${pages.includes(page) ? page : 'dashboard'}${search ? '?' + search : ''}`;
  }
  const usageStatuses = Object.freeze({ success: '成功', busy: '忙碌', incomplete: '未完成', failed: '失败', canceled: '已取消' });
  // Like the server's failed filter, group legacy errors and unclassified rows.
  function usageStatusLabel(status) {
    return Object.prototype.hasOwnProperty.call(usageStatuses, status) ? usageStatuses[status] : usageStatuses.failed;
  }
  function usageTokens(total, input, output) {
    if (total != null) return Number(total);
    if (input == null && output == null) return null;
    return Number(input ?? 0) + Number(output ?? 0);
  }
  function usageTimeline(stats, fallbackNow = Date.now()) {
    const end = Number(stats.range_end) || fallbackNow;
    const start = Number(stats.range_start) || end - (Number(stats.hours) || 24) * 3600000;
    const offset = Number.isFinite(stats.utc_offset_minutes) ? stats.utc_offset_minutes : -new Date(end).getTimezoneOffset();
    const step = stats.time_unit === 'day' ? 86400000 : 3600000;
    const shifted = end + offset * 60000;
    const last = Math.floor(shifted / step) * step;
    const first = Math.floor((start + offset * 60000) / step) * step;
    const known = new Map((stats.byHour || []).map(row => [row.bucket, row]));
    const number = value => Math.max(0, Number(value) || 0);
    const rows = [];
    for (let ts = first; ts <= last; ts += step) {
      const iso = new Date(ts).toISOString();
      const bucket = step === 86400000 ? iso.slice(0, 10) : iso.slice(0, 13) + ':00:00';
      const row = known.get(bucket);
      const input = number(row?.tin), output = number(row?.tout), cached = number(row?.cached_tokens);
      rows.push({ bucket, reqs: Number(row?.reqs) || 0, input, output, cached,
        tokens: usageTokens(row?.tokens, input, output), rate: input > 0 ? cached / input * 100 : null,
        partial: ts < start + offset * 60000 || ts + step > shifted });
    }
    return { rows, offset };
  }
  function paginate(items, page = 1, pageSize = 25) {
    const size = Math.max(1, Math.min(100, Math.floor(Number(pageSize)) || 25));
    const pages = Math.max(1, Math.ceil(items.length / size));
    const current = Math.max(1, Math.min(pages, Math.floor(Number(page)) || 1));
    const start = (current - 1) * size;
    return { items: items.slice(start, start + size), page: current, pageSize: size, pages, total: items.length, start: items.length ? start + 1 : 0, end: Math.min(start + size, items.length) };
  }
  function sortRows(rows, column = 1, direction = 'desc') {
    const collator = new Intl.Collator('zh-CN', { numeric: true, sensitivity: 'base' });
    const order = direction === 'asc' ? 1 : -1;
    return [...rows].sort((a, b) => order * (typeof a[column] === 'number' && typeof b[column] === 'number' ? a[column] - b[column] : collator.compare(String(a[column] ?? ''), String(b[column] ?? ''))));
  }
  function pageNumberButtons(current, pages, attribute) {
    const candidates = new Set([1, pages]);
    for (let n = Math.max(1, current - 2); n <= Math.min(pages, current + 2); n++) candidates.add(n);
    let previous = 0;
    return [...candidates].sort((a, b) => a - b).map(page => {
      const gap = page - previous > 1 ? '<span aria-hidden="true">…</span>' : '';
      previous = page;
      const active = page === current ? ' class="is-selected" aria-current="page"' : '';
      return `${gap}<button type="button" ${attribute}="${page}" aria-label="第 ${page} 页"${active}>${page}</button>`;
    }).join('');
  }
  return Object.freeze({ readRoute, routeHash, usageStatuses, usageStatusLabel, usageTokens, usageTimeline, paginate, sortRows, pageNumberButtons });
})();
