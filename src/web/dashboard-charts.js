'use strict';

const tokenCacheCharts = new WeakMap();
const tokenCacheMotion = matchMedia('(prefers-reduced-motion: reduce)');
const tokenCacheSeriesColors = { model: new Map(), key: new Map() };
let tokenCacheChartID = 0;
window.addEventListener('resize', () => {
  document.querySelectorAll('.combo-chart-card').forEach(root => tokenCacheCharts.get(root)?.draw());
});

// Ignore the moving request timestamp, but refresh when the displayed buckets,
// their contents or a series label change.
function tokenCacheChartMatches(root, stats) {
  const chart = tokenCacheCharts.get(root);
  if (!chart || !stats) return false;
  const { rows, offset } = UI.usageTimeline(stats);
  const sameRows = (previous, next, fields) => previous.length === next.length &&
    previous.every((row, i) => fields.every(field => row[field] === next[i][field]));
  return offset === chart.offset &&
    sameRows(chart.rows, rows, ['bucket', 'partial', 'reqs', 'input', 'output', 'cached', 'tokens']) &&
    sameRows(chart.breakdown, stats.breakdown || [], ['bucket', 'model', 'key_id', 'key_name', 'tokens']);
}

function tokenCacheCurve(points) {
  let previous = null;
  return points.map(point => {
    if (!point) { previous = null; return ''; }
    const middle = previous ? (previous.x + point.x) / 2 : 0;
    const command = previous ? `C${middle},${previous.y} ${middle},${point.y} ${point.x},${point.y}` : `M${point.x},${point.y}`;
    previous = point;
    return command;
  }).join(' ');
}

function renderTokenCacheChart(root, stats = {}, { rangeId = '' } = {}) {
  stats ||= {};
  const { rows, offset } = UI.usageTimeline(stats);
  let mode = localStorage.getItem('z2a_usage_chart_mode') === 'key' ? 'key' : 'model';
  const groups = { model: new Map(), key: new Map() };
  const breakdown = { model: new Map(), key: new Map() };
  const palette = [8, 5, 4, 1, 3, 2, 7, 6];
  for (const row of stats.breakdown || []) {
    const tokens = Math.max(0, Number(row.tokens) || 0);
    if (!tokens) continue;
    for (const [kind, key, label] of [
      ['model', row.model || '', row.model || '未知模型'],
      ['key', row.key_id || '', row.key_name || row.key_id || '匿名'],
    ]) {
      const colors = tokenCacheSeriesColors[kind];
      if (!colors.has(key)) {
        const index = colors.size;
        colors.set(key, index < palette.length ? `var(--color-chart-${palette[index]})` : `hsl(${(index * 137.508) % 360} var(--combo-series-saturation) var(--combo-series-lightness))`);
      }
      if (!groups[kind].has(key)) groups[kind].set(key, { key, label, color: colors.get(key), tokens: 0 });
      groups[kind].get(key).tokens += tokens;
      if (!breakdown[kind].has(row.bucket)) breakdown[kind].set(row.bucket, new Map());
      const bucket = breakdown[kind].get(row.bucket);
      bucket.set(key, (bucket.get(key) || 0) + tokens);
    }
  }
  const series = Object.fromEntries(Object.entries(groups).map(([kind, items]) => [kind, [...items.values()].sort((a, b) => b.tokens - a.tokens || a.key.localeCompare(b.key))]));
  const partsFor = row => {
    const bucket = breakdown[mode].get(row.bucket);
    return series[mode].filter(item => bucket?.get(item.key) > 0).map(item => ({ ...item, tokens: bucket.get(item.key) }));
  };
  const swatch = item => `<i class="combo-series-key" style="--combo-series-color:${item.color}" aria-hidden="true"></i>`;
  const total = { input: 0, cached: 0, tokens: 0 };
  let lastUsed = -1;
  rows.forEach((row, index) => {
    total.input += row.input;
    total.cached += row.cached;
    total.tokens += row.tokens;
    if (row.reqs > 0 || row.tokens > 0) lastUsed = index;
  });
  total.rate = total.input > 0 ? total.cached / total.input * 100 : null;
  const hours = Number(stats.hours) || 24, daily = stats.time_unit === 'day';
  const range = hours === 168 ? '近 7 天' : hours === 720 ? '近 30 天' : '近 24 小时';
  const zone = `UTC${offset >= 0 ? '+' : '−'}${String(Math.floor(Math.abs(offset) / 60)).padStart(2, '0')}:${String(Math.abs(offset) % 60).padStart(2, '0')}`;
  const rateText = value => value === null ? '—' : `${value.toFixed(1)}%`;
  const caption = row => row.bucket.slice(5).replace('T', ' ').replace(':00:00', ':00') + (row.partial ? '（部分时段）' : '');
  const id = `token-cache-${++tokenCacheChartID}`;
  root.setAttribute('aria-labelledby', `${id}-title`);
  root.innerHTML = `<header class="combo-chart-heading">
    <div class="combo-heading-main"><div class="combo-chart-title"><h2 id="${id}-title">Token 与缓存</h2></div>
      <div class="combo-chart-context"><span><i class="combo-line-key" aria-hidden="true"></i> 缓存命中率 <b data-combo-rate>${rateText(total.rate)}</b></span><span data-combo-caption hidden></span></div>
      <div class="combo-chart-amount"><strong data-combo-tokens title="${fmtInt(total.tokens)} Token">${fmtQuota(total.tokens)}</strong><span><i class="combo-bar-key" aria-hidden="true"></i> Token</span></div>
    </div>
    <div class="combo-chart-range"><select class="round" data-combo-mode aria-label="用量分类"><option value="model">模型</option><option value="key">Key</option></select>${rangeId ? `<select id="${esc(rangeId)}" class="round" aria-label="统计时间范围"><option value="24">近 24 小时</option><option value="168">近 7 天</option><option value="720">近 30 天</option></select>` : `<span class="combo-range-label">${range}</span>`}</div>
  </header>
  <div class="combo-chart-legend" role="group" aria-label="用量分类图例"></div>
  <div class="combo-chart-plot"></div>
  <div class="tooltip combo-chart-tooltip" id="${id}-tooltip" role="tooltip" hidden></div>`;
  const modeSelect = root.querySelector('[data-combo-mode]');
  modeSelect.value = mode;
  if (rangeId) root.querySelector(`#${CSS.escape(rangeId)}`).value = String(hours);
  const legend = root.querySelector('.combo-chart-legend');
  let selectedSeries = null;
  const renderLegend = () => {
    legend.hidden = !series[mode].length;
    legend.setAttribute('aria-hidden', String(!series[mode].length));
    legend.innerHTML = series[mode].map(item => `<button type="button" class="combo-legend-item" data-series-key="${esc(item.key)}" aria-pressed="${item.key === selectedSeries}" data-tooltip="${esc(item.label)} · ${fmtInt(item.tokens)} Token">${swatch(item)}<span>${esc(item.label)}</span></button>`).join('');
  };
  renderLegend();
  const plot = root.querySelector('.combo-chart-plot'), tooltip = root.querySelector('.combo-chart-tooltip');
  const headingCaption = root.querySelector('[data-combo-caption]');
  const headingRate = root.querySelector('[data-combo-rate]');
  const headingTokens = root.querySelector('[data-combo-tokens]');
  let active = -1, hits = [], columns = [], pulse = null, width = 0, painted = false;
  const highlightSeries = key => {
    root.classList.toggle('has-active-series', key !== null);
    plot.querySelectorAll('.combo-segment').forEach(segment => segment.classList.toggle('is-active-series', segment.dataset.seriesKey === key));
  };
  legend.addEventListener('pointerover', event => {
    const item = event.target.closest('[data-series-key]');
    if (item) highlightSeries(item.dataset.seriesKey);
  });
  legend.addEventListener('pointerleave', () => highlightSeries(legend.querySelector(':focus-visible')?.dataset.seriesKey ?? selectedSeries));
  legend.addEventListener('focusin', event => highlightSeries(event.target.closest('[data-series-key]')?.dataset.seriesKey ?? selectedSeries));
  legend.addEventListener('focusout', event => { if (!legend.contains(event.relatedTarget)) highlightSeries(selectedSeries); });
  legend.addEventListener('click', event => {
    const item = event.target.closest('[data-series-key]');
    if (!item) return;
    selectedSeries = selectedSeries === item.dataset.seriesKey ? null : item.dataset.seriesKey;
    legend.querySelectorAll('[data-series-key]').forEach(button => button.setAttribute('aria-pressed', String(button.dataset.seriesKey === selectedSeries)));
    highlightSeries(selectedSeries);
  });
  legend.addEventListener('keydown', event => {
    if (event.key === 'Escape') {
      selectedSeries = null; highlightSeries(null);
      legend.querySelectorAll('[aria-pressed]').forEach(button => button.setAttribute('aria-pressed', 'false'));
    }
  });
  const current = index => {
    const row = rows[index] || total;
    headingCaption.hidden = index < 0;
    headingCaption.textContent = index < 0 ? '' : caption(row);
    headingRate.textContent = rateText(row.rate);
    headingTokens.textContent = fmtQuota(row.tokens);
    headingTokens.title = `${fmtInt(row.tokens)} Token`;
  };
  const clear = () => {
    active = -1;
    pulse?.cancel(); pulse = null;
    root.classList.remove('has-active-point');
    tooltip.hidden = true;
    hits.forEach(hit => { hit.classList.remove('is-active'); hit.removeAttribute('aria-describedby'); });
    columns.forEach(column => column.classList.remove('is-active'));
    current(-1);
  };
  const show = (index, event) => {
    const row = rows[index], hit = hits[index];
    if (!row || !hit) return;
    if (index !== active) {
      active = index;
      pulse?.cancel(); pulse = null;
      root.classList.add('has-active-point');
      columns.forEach((column, i) => column.classList.toggle('is-active', i === index));
      hits.forEach((item, i) => {
        item.classList.toggle('is-active', i === index);
        item.tabIndex = i === index ? 0 : -1;
        if (i === index) item.setAttribute('aria-describedby', tooltip.id);
        else item.removeAttribute('aria-describedby');
      });
      current(index);
      const parts = partsFor(row).sort((a, b) => Number(b.key === selectedSeries) - Number(a.key === selectedSeries) || b.tokens - a.tokens);
      const details = parts.slice(0, 5).map(item => `<div><span>${swatch(item)}${esc(item.label)}</span><b>${fmtInt(item.tokens)}</b></div>`).join('');
      const rest = parts.slice(5);
      tooltip.innerHTML = `<strong>${esc(caption(row))}</strong><div><span><i class="combo-bar-key"></i>Token 消耗</span><b>${fmtInt(row.tokens)}</b></div>${details}${rest.length ? `<div><span>其余 ${rest.length} 项</span><b>${fmtInt(rest.reduce((sum, item) => sum + item.tokens, 0))}</b></div>` : ''}<div class="combo-tooltip-divider"><span><i class="combo-line-key"></i>缓存命中率</span><b>${rateText(row.rate)}</b></div><div><span>缓存读取</span><b>${fmtInt(row.cached)}</b></div><div><span>输入 Token</span><b>${fmtInt(row.input)}</b></div><div><span>输出 Token</span><b>${fmtInt(row.output)}</b></div><div><span>请求数</span><b>${fmtInt(row.reqs)}</b></div>`;
      const ring = hit.querySelector('.combo-point-pulse');
      if (ring?.animate && !tokenCacheMotion.matches) pulse = ring.animate([{ transform: 'scale(.55)', opacity: .6 }, { transform: 'scale(1.5)', opacity: 0 }], { duration: 1000, iterations: 2 });
    }
    tooltip.hidden = false;
    const rect = root.getBoundingClientRect(), target = hit.getBoundingClientRect();
    const x = event?.clientX == null ? target.left + target.width / 2 - rect.left : event.clientX - rect.left;
    const y = event?.clientY == null ? plot.getBoundingClientRect().top - rect.top + 40 : event.clientY - rect.top;
    tooltip.style.left = `${Math.max(8, Math.min(x + 14, rect.width - tooltip.offsetWidth - 8))}px`;
    tooltip.style.top = `${Math.max(8, Math.min(y - tooltip.offsetHeight - 12, rect.height - tooltip.offsetHeight - 8))}px`;
  };
  function draw(force = false) {
    const nextWidth = Math.max(280, Math.round(plot.clientWidth));
    if (!force && painted && nextWidth === width) return;
    const focused = plot.contains(document.activeElement), selected = active;
    pulse?.cancel(); pulse = null;
    width = nextWidth;
    const layout = { left: 54, right: width - 48, top: 28, bottom: 208, height: 244 };
    const { left, right, top, bottom, height } = layout;
    const step = (right - left) / Math.max(1, rows.length), barWidth = Math.min(30, Math.max(3, step * .58));
    const maximum = Math.max(4, ...rows.map(row => row.tokens));
    const power = 10 ** Math.floor(Math.log10(maximum));
    const ceiling = [1, 1.2, 1.5, 2, 2.5, 3, 4, 5, 6, 8, 10].find(value => value * power >= maximum) * power;
    const x = index => left + step * (index + .5);
    const y = rate => bottom - Math.max(0, Math.min(100, rate)) / 100 * (bottom - top);
    const points = rows.map((row, index) => row.rate === null ? null : { x: x(index), y: y(row.rate) });
    const tab = selected >= 0 ? selected : Math.max(0, lastUsed < 0 ? rows.length - 1 : lastUsed);
    const labelEvery = Math.max(1, Math.ceil(rows.length / Math.max(2, Math.floor((right - left) / (daily ? 60 : 54)))));
    const grid = Array.from({ length: 5 }, (_, index) => {
      const fraction = 1 - index / 4, yy = top + (bottom - top) * index / 4;
      return `<line class="combo-grid${index === 4 ? ' baseline' : ''}" x1="${left}" x2="${right}" y1="${yy}" y2="${yy}"/><text class="combo-axis" x="${left - 10}" y="${yy + 4}" text-anchor="end">${fmtQuota(ceiling * fraction)}</text><text class="combo-axis" x="${right + 10}" y="${yy + 4}">${(fraction * 100).toFixed(0)}%</text>`;
    }).join('');
    plot.innerHTML = `<svg class="combo-chart-svg" viewBox="0 0 ${width} ${height}" role="group" aria-label="${range} Token 消耗和缓存命中率，${zone}"><g aria-hidden="true"><text class="combo-axis-label" x="${left}" y="14">Token</text><text class="combo-axis-label" x="${right}" y="14" text-anchor="end">命中率</text>${grid}
      ${rows.map((row, index) => {
        const barHeight = row.tokens / ceiling * (bottom - top);
        const showLabel = index === rows.length - 1 || (index % labelEvery === 0 && (index === 0 || rows.length - 1 - index > labelEvery / 2));
        const parts = partsFor(row);
        let stacked = 0;
        const segments = parts.map(item => {
          const segmentHeight = item.tokens / ceiling * (bottom - top);
          stacked += segmentHeight;
          return `<rect class="combo-segment" data-series-key="${esc(item.key)}" style="--combo-series-color:${item.color}" x="${x(index) - barWidth / 2}" y="${bottom - stacked}" width="${barWidth}" height="${segmentHeight}"/>`;
        }).join('');
        const clip = `${id}-bar-${index}`;
        return `<g class="combo-column" data-combo-column="${index}">${row.tokens ? `<defs><clipPath id="${clip}"><rect x="${x(index) - barWidth / 2}" y="${bottom - barHeight}" width="${barWidth}" height="${barHeight}" rx="${Math.min(4, barHeight / 2)}"/></clipPath></defs><g class="combo-bar" clip-path="url(#${clip})">${segments || `<rect x="${x(index) - barWidth / 2}" y="${bottom - barHeight}" width="${barWidth}" height="${barHeight}"/>`}</g>` : ''}</g>${showLabel ? `<text class="combo-axis" x="${x(index)}" y="${bottom + 24}" text-anchor="middle">${daily ? row.bucket.slice(5).replace('-', '/') : row.bucket.slice(11, 16)}</text>` : ''}`;
      }).join('')}<path class="combo-line" d="${tokenCacheCurve(points)}"/>${points.filter(Boolean).map(point => `<circle class="combo-line-dot" cx="${point.x}" cy="${point.y}" r="2"/>`).join('')}</g>
      ${rows.map((row, index) => `<g class="combo-hit" data-combo-index="${index}" role="button" tabindex="${index === tab ? '0' : '-1'}" aria-label="${esc(caption(row))}，${fmtInt(row.tokens)} Token，缓存命中率${row.rate === null ? '无输入数据' : rateText(row.rate)}"><rect class="combo-hit-area" x="${left + step * index}" y="${top}" width="${step}" height="${bottom - top}"/><line class="combo-cursor" x1="${x(index)}" x2="${x(index)}" y1="${top}" y2="${bottom}"/>${row.rate !== null ? `<circle class="combo-point-pulse" cx="${x(index)}" cy="${y(row.rate)}" r="7"/><circle class="combo-active-dot" cx="${x(index)}" cy="${y(row.rate)}" r="4"/>` : ''}</g>`).join('')}</svg>${lastUsed >= 0 ? '' : '<div class="combo-chart-empty">暂无调用数据</div>'}`;
    hits = [...plot.querySelectorAll('.combo-hit')];
    columns = [...plot.querySelectorAll('.combo-column')];
    highlightSeries(selectedSeries);
    if (!painted && !tokenCacheMotion.matches && !root.closest('.no-anim')) {
      plot.querySelectorAll('.combo-bar').forEach((bar, index) => bar.animate?.([{ transform: 'scaleY(.03)', opacity: .3 }, { transform: 'scaleY(1)', opacity: 1 }], { duration: 360, delay: Math.min(index * 8, 120), fill: 'backwards', easing: 'cubic-bezier(.22, 1, .36, 1)' }));
    }
    painted = true;
    active = -1;
    if (selected >= 0) show(selected);
    if (focused) hits[tab]?.focus({ preventScroll: true });
  }
  plot.addEventListener('pointermove', event => {
    const hit = event.target.closest('[data-combo-index]');
    if (hit) show(Number(hit.dataset.comboIndex), event);
    else if (!plot.contains(document.activeElement)) clear();
  });
  plot.addEventListener('pointerleave', () => {
    const focused = plot.querySelector('.combo-hit:focus');
    if (focused) show(Number(focused.dataset.comboIndex));
    else clear();
  });
  plot.addEventListener('focusin', event => {
    const hit = event.target.closest('[data-combo-index]');
    if (hit) show(Number(hit.dataset.comboIndex));
  });
  plot.addEventListener('focusout', event => { if (!plot.contains(event.relatedTarget)) clear(); });
  plot.addEventListener('click', event => {
    const hit = event.target.closest('[data-combo-index]');
    if (hit) { hit.focus({ preventScroll: true }); show(Number(hit.dataset.comboIndex), event); }
  });
  plot.addEventListener('keydown', event => {
    const hit = event.target.closest('[data-combo-index]');
    if (!hit) return;
    if (event.key === 'Escape') { clear(); return; }
    if (event.key === 'Enter' || event.key === ' ') { event.preventDefault(); show(Number(hit.dataset.comboIndex)); return; }
    if (!['ArrowLeft', 'ArrowRight', 'Home', 'End'].includes(event.key)) return;
    event.preventDefault();
    const index = Number(hit.dataset.comboIndex);
    const next = event.key === 'Home' ? 0 : event.key === 'End' ? rows.length - 1 : Math.max(0, Math.min(rows.length - 1, index + (event.key === 'ArrowRight' ? 1 : -1)));
    hits[next]?.focus({ preventScroll: true });
  });
  plot.addEventListener('scroll', () => {
    const hit = plot.querySelector('.combo-hit:focus');
    if (hit) show(Number(hit.dataset.comboIndex));
    else clear();
  });
  modeSelect.addEventListener('change', () => {
    mode = modeSelect.value === 'key' ? 'key' : 'model';
    localStorage.setItem('z2a_usage_chart_mode', mode);
    selectedSeries = null;
    clear();
    renderLegend();
    draw(true);
  });
  tokenCacheCharts.set(root, { draw, rows, offset, breakdown: stats.breakdown || [] });
  draw();
}
