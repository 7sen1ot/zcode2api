'use strict';

globalThis.Z2AEffects = (() => {
  const reducedMotion = matchMedia('(prefers-reduced-motion: reduce)');
  const copies = new WeakMap();
  const docks = new WeakSet();
  const toastConfig = { width: 288, gap: 8, maxVisible: 3, duration: 220, exitDuration: 160, lifetime: 4000, errorLifetime: 6500 };
  const exitingNotices = new Set();
  let region, stack, announcements, toastEasing, noticeObserver, notices = [], announcementFrame = 0;
  let hovered = false, paused = false, touchExpanded = false;

  function layoutNotices() {
    if (!region) return;
    const visible = notices.filter(notice => notice.slot);
    const tucked = visible.length > 1 && !paused && visible.every(notice => notice.type !== 'err');
    region.classList.toggle('is-stacked', tucked);
    visible.forEach((notice, index) => {
      const peek = tucked && index < visible.length - 1;
      notice.slot.classList.toggle('is-peek', peek);
      notice.slot.style.setProperty('--toast-depth', visible.length - index - 1);
      notice.slot.style.zIndex = index + 1;
      notice.element.inert = peek;
      if (peek) notice.slot.setAttribute('aria-hidden', 'true');
      else notice.slot.removeAttribute('aria-hidden');
    });
  }

  function updateNoticePause() {
    const nextPaused = hovered || touchExpanded || stack.contains(document.activeElement);
    if (nextPaused === paused) return;
    paused = nextPaused;
    layoutNotices();
    const now = performance.now();
    notices.forEach(notice => {
      if (!notice.slot) return;
      if (paused) {
        clearTimeout(notice.timer);
        notice.remaining = Math.max(0, notice.remaining - (now - notice.started));
      } else armNotice(notice);
    });
  }

  function armNotice(notice) {
    clearTimeout(notice.timer);
    notice.started = performance.now();
    notice.timer = setTimeout(() => dismissNotice(notice), notice.remaining);
  }

  function animateNotice(notice, frames, finish) {
    notice.animation?.cancel();
    if (reducedMotion.matches || !notice.element.animate) {
      notice.animation = null;
      finish();
      return;
    }
    const duration = notice.element.classList.contains('out') ? toastConfig.exitDuration : toastConfig.duration;
    const animation = notice.element.animate(frames, { duration, easing: toastEasing, fill: 'both' });
    notice.animation = animation;
    animation.finished.then(() => {
      if (notice.animation === animation) finish();
    }, () => {});
  }

  function removeNoticeSlot(notice) {
    const slot = notice.slot;
    slot.classList.remove('is-settled');
    slot.classList.add('is-collapsed');
    layoutNotices();
    const remove = () => {
      clearTimeout(notice.cleanupTimer);
      slot.removeEventListener('transitionend', onEnd);
      slot.remove();
      noticeObserver?.unobserve(notice.element);
      notice.animation?.cancel();
      if (!stack.childElementCount) {
        region.hidden = true;
        hovered = touchExpanded = false;
        updateNoticePause();
      }
      layoutNotices();
    };
    const onEnd = event => {
      if (event.target === slot && ['height', 'grid-template-rows'].includes(event.propertyName)) remove();
    };
    if (reducedMotion.matches) remove();
    else {
      slot.addEventListener('transitionend', onEnd);
      // 后台标签页或过渡被取消时也要释放节点。
      notice.cleanupTimer = setTimeout(remove, toastConfig.duration * 2);
    }
  }

  function showNotices() {
    // 淡出的卡片仍占用显示名额；目标列表始终只保留最新三条。
    let visible = notices.filter(notice => notice.slot).length + exitingNotices.size;
    for (const notice of notices) {
      if (notice.slot || visible >= toastConfig.maxVisible) continue;
      visible++;
      const slot = h('<div class="toast-slot is-collapsed"><div class="toast-clip"></div></div>');
      notice.slot = slot;
      slot.firstElementChild.append(notice.element);
      stack.append(slot);
      region.hidden = false;
      slot.style.setProperty('--toast-height', `${notice.element.offsetHeight}px`);
      noticeObserver?.observe(notice.element);
      // 建立零高度起点，让浏览器按内容实际高度展开，不固定卡片高度。
      slot.getBoundingClientRect();
      slot.classList.remove('is-collapsed');
      animateNotice(notice, [
        { opacity: 0, transform: `translateY(${toastConfig.gap}px)` },
        { opacity: 1, transform: 'translateY(0)' },
      ], () => {
        slot.classList.add('is-settled');
        notice.animation?.cancel();
        notice.animation = null;
      });
      if (!paused) armNotice(notice);
      cancelAnimationFrame(announcementFrame);
      announcements.textContent = '';
      announcementFrame = requestAnimationFrame(() => {
        if (notices.includes(notice)) announcements.textContent = notice.message;
      });
    }
    layoutNotices();
  }

  function dismissNotice(notice) {
    if (!notices.includes(notice)) return;
    const focused = notice.element.contains(document.activeElement);
    clearTimeout(notice.timer);
    notices = notices.filter(item => item !== notice);
    if (!notice.slot) return;
    exitingNotices.add(notice);
    if (focused) {
      const next = notices.find(item => item.slot);
      if (next) next.element.querySelector('button').focus({ preventScroll: true });
      else document.activeElement.blur();
    }
    notice.element.setAttribute('aria-hidden', 'true');
    notice.element.inert = true;
    notice.element.classList.add('out');
    const { opacity, transform } = getComputedStyle(notice.element);
    animateNotice(notice, [{ opacity, transform }, { opacity: 0, transform }], () => {
      exitingNotices.delete(notice);
      removeNoticeSlot(notice);
      showNotices();
    });
  }

  function toast(message, type) {
    if (!region) {
      region = h('<aside class="toast-region" aria-label="通知" hidden><div class="toast-stack"></div><div class="visually-hidden" role="status" aria-live="polite" aria-atomic="true"></div></aside>');
      for (const [name, value] of Object.entries({ width: `${toastConfig.width}px`, gap: `${toastConfig.gap}px`, duration: `${toastConfig.duration}ms` })) {
        region.style.setProperty(`--toast-${name}`, value);
      }
      stack = region.querySelector('.toast-stack');
      announcements = region.querySelector('[role="status"]');
      region.addEventListener('pointerenter', event => { if (event.pointerType !== 'touch') { hovered = true; updateNoticePause(); } });
      region.addEventListener('pointerleave', event => { if (event.pointerType !== 'touch') { hovered = false; updateNoticePause(); } });
      region.addEventListener('pointerdown', event => {
        if (event.pointerType === 'touch' && region.classList.contains('is-stacked')) { touchExpanded = true; updateNoticePause(); }
      });
      document.addEventListener('pointerdown', event => {
        if (touchExpanded && !region.contains(event.target)) { touchExpanded = false; updateNoticePause(); }
      });
      region.addEventListener('focusin', updateNoticePause);
      region.addEventListener('focusout', () => requestAnimationFrame(updateNoticePause));
      document.body.append(region);
      if (typeof ResizeObserver === 'function') noticeObserver = new ResizeObserver(entries => {
        entries.forEach(({ target }) => target.closest('.toast-slot')?.style.setProperty('--toast-height', `${target.offsetHeight}px`));
      });
      toastEasing = getComputedStyle(region).getPropertyValue('--ease-out').trim();
    }
    const duplicate = notices.find(item => item.message === message && item.type === type);
    if (duplicate) {
      clearTimeout(duplicate.timer);
      duplicate.remaining = type === 'err' ? toastConfig.errorLifetime : toastConfig.lifetime;
      if (duplicate.slot && !paused) armNotice(duplicate);
      return;
    }
    if (notices.length >= toastConfig.maxVisible) dismissNotice(notices[0]);
    const element = h(`<div class="toast" data-tone="${type === 'err' ? 'error' : type === 'ok' ? 'success' : 'info'}"><span class="toast-symbol">${icon(type === 'ok' ? 'check' : type === 'err' ? 'zap' : 'info', 16)}</span><span class="toast-message">${esc(message)}</span><button type="button" class="toast-close" aria-label="关闭通知">×</button></div>`);
    const notice = { element, message, type, remaining: type === 'err' ? toastConfig.errorLifetime : toastConfig.lifetime, timer: 0, slot: null, animation: null };
    element.querySelector('button').addEventListener('click', () => dismissNotice(notice));
    notices.push(notice);
    showNotices();
  }

  function copyFeedback(button, message) {
    if (!button?.isConnected) return false;
    let state = copies.get(button);
    if (!state) {
      const content = document.createElement('span');
      content.className = 'copy-original';
      content.append(...button.childNodes);
      const result = h(`<span class="copy-result" role="status">${icon('check', 15)}<span>${esc(message)}</span></span>`);
      result.querySelector('span').classList.toggle('visually-hidden', button.offsetWidth < 100);
      state = { content, label: button.getAttribute('aria-label'), hint: button.dataset.tooltip || button.getAttribute('title') };
      button.append(content, result);
      copies.set(button, state);
    }
    clearTimeout(state.timer);
    button.setAttribute('aria-label', message);
    setActionHint(button, message);
    button.classList.add('is-copied');
    state.timer = setTimeout(() => {
      button.classList.remove('is-copied');
      button.replaceChildren(...state.content.childNodes);
      if (state.label === null) button.removeAttribute('aria-label');
      else button.setAttribute('aria-label', state.label);
      setActionHint(button, state.hint);
      copies.delete(button);
    }, 2000);
    return true;
  }

  function dockGlass(dock) {
    if (!dock || typeof ResizeObserver !== 'function' || !CSS.supports('backdrop-filter', 'url("#glass")') || matchMedia('(forced-colors: active)').matches) return;
    const ns = 'http://www.w3.org/2000/svg';
    const svg = document.createElementNS(ns, 'svg'), filter = document.createElementNS(ns, 'filter');
    const map = document.createElementNS(ns, 'feImage'), displace = document.createElementNS(ns, 'feDisplacementMap');
    svg.classList.add('dock-optics'); svg.setAttribute('aria-hidden', 'true'); svg.setAttribute('focusable', 'false');
    filter.id = 'z2a-dock-lens';
    for (const [name, value] of Object.entries({ x: '-20%', y: '-20%', width: '140%', height: '140%', 'color-interpolation-filters': 'sRGB' })) filter.setAttribute(name, value);
    for (const [name, value] of Object.entries({ x: '0', y: '0', result: 'lens', preserveAspectRatio: 'none' })) map.setAttribute(name, value);
    for (const [name, value] of Object.entries({ in: 'SourceGraphic', in2: 'lens', scale: '28', xChannelSelector: 'R', yChannelSelector: 'G' })) displace.setAttribute(name, value);
    filter.append(map, displace); svg.append(filter); document.body.append(svg);
    let previousSize = '';
    const resize = new ResizeObserver(() => {
      const width = dock.offsetWidth, height = dock.offsetHeight;
      if (!width || !height) return;
      const radius = Math.min(parseFloat(getComputedStyle(dock).borderTopLeftRadius) || 14, width / 2, height / 2);
      const size = `${width}:${height}:${radius}`;
      if (size === previousSize) return;
      const ratio = Math.min(1, 320 / Math.max(width, height)), canvas = document.createElement('canvas');
      canvas.width = Math.max(2, Math.ceil(width * ratio)); canvas.height = Math.max(2, Math.ceil(height * ratio));
      const context = canvas.getContext('2d');
      if (!context) return;
      const image = context.createImageData(canvas.width, canvas.height), edge = Math.min(22, height / 3);
      // Rounded lens normals bend the background at the rim and keep the centre flat.
      for (let y = 0; y < canvas.height; y++) for (let x = 0; x < canvas.width; x++) {
        const px = (x + .5) / ratio - width / 2, py = (y + .5) / ratio - height / 2;
        const qx = Math.abs(px) - (width / 2 - radius), qy = Math.abs(py) - (height / 2 - radius);
        const ox = Math.max(qx, 0), oy = Math.max(qy, 0), length = Math.hypot(ox, oy);
        const depth = radius - length - Math.min(Math.max(qx, qy), 0);
        const bend = depth >= 0 && depth < edge ? (1 - depth / edge) ** 2 : 0;
        const nx = length ? Math.sign(px) * ox / length : qx > qy ? Math.sign(px) : 0;
        const ny = length ? Math.sign(py) * oy / length : qy >= qx ? Math.sign(py) : 0;
        const index = (y * canvas.width + x) * 4;
        image.data[index] = 128 + nx * bend * 126; image.data[index + 1] = 128 + ny * bend * 126;
        image.data[index + 2] = 128; image.data[index + 3] = 255;
      }
      context.putImageData(image, 0, 0);
      map.setAttribute('width', width); map.setAttribute('height', height); map.setAttribute('href', canvas.toDataURL());
      dock.classList.add('has-refraction'); previousSize = size;
    });
    resize.observe(dock);
  }

  // One bubble follows the navigation instead of remounting a hint for each icon.
  function dockHints(nav, positionPanel) {
    if (docks.has(nav)) return;
    docks.add(nav);
    dockGlass(nav.querySelector('.dock'));
    const buttons = [...nav.querySelectorAll('.dock-item')];
    const tip = h('<span class="tooltip tooltip-compact dock-tooltip" aria-hidden="true" hidden></span>');
    const popover = typeof tip.showPopover === 'function';
    if (popover) tip.setAttribute('popover', 'manual');
    document.body.append(tip);
    let hovered = null;
    const hide = () => {
      if (popover && tip.matches(':popover-open')) tip.hidePopover();
      tip.hidden = true;
    };
    const show = button => {
      if (!button || button.disabled) return;
      tip.textContent = button.getAttribute('aria-label');
      tip.style.animationDelay = button.matches(':focus-visible') ? '0s' : '';
      tip.hidden = false;
      if (popover && !tip.matches(':popover-open')) tip.showPopover();
      positionPanel(tip, button, false, { side: 'top', align: 'center' });
    };
    nav.addEventListener('pointerover', event => {
      if (event.pointerType === 'touch') return;
      const button = event.target.closest('.dock-item');
      if (!button || button === hovered) return;
      hovered = button;
      show(button);
    });
    nav.addEventListener('pointerleave', () => {
      hovered = null;
      const focused = nav.querySelector('.dock-item:focus-visible');
      if (focused) show(focused);
      else hide();
    });
    nav.addEventListener('focusin', event => show(event.target.closest('.dock-item')));
    nav.addEventListener('focusout', event => {
      if (nav.contains(event.relatedTarget)) return;
      if (hovered) show(hovered);
      else hide();
    });
    nav.addEventListener('keydown', event => {
      if (event.key === 'Escape') { hide(); return; }
      const index = buttons.indexOf(event.target.closest('.dock-item'));
      if (index < 0 || !['ArrowLeft', 'ArrowRight', 'Home', 'End'].includes(event.key)) return;
      event.preventDefault();
      const next = event.key === 'Home' ? 0 : event.key === 'End' ? buttons.length - 1 : (index + (event.key === 'ArrowRight' ? 1 : -1) + buttons.length) % buttons.length;
      buttons[next].focus({ preventScroll: true });
    });
    document.addEventListener('pointerdown', event => { if (!nav.contains(event.target)) hide(); });
    window.addEventListener('resize', hide);
    window.addEventListener('scroll', hide, true);
  }

  function tabs(nav) {
    if (!nav) return;
    const active = nav.querySelector('.tab.is-selected, button[aria-pressed="true"]');
    if (!active) return;
    let indicator = nav.querySelector('.tab-indicator');
    const fresh = !indicator;
    if (fresh) {
      indicator = document.createElement('span');
      indicator.className = 'tab-indicator';
      indicator.setAttribute('aria-hidden', 'true');
      nav.prepend(indicator);
    }
    if (fresh) indicator.style.transition = 'none';
    indicator.style.top = `${active.offsetTop - nav.clientTop}px`;
    indicator.style.height = `${active.offsetHeight}px`;
    indicator.style.bottom = 'auto';
    indicator.style.width = `${active.offsetWidth}px`;
    indicator.style.transform = `translateX(${active.offsetLeft - nav.clientLeft}px)`;
    nav.classList.add('has-tab-indicator');
    if (fresh) requestAnimationFrame(() => { indicator.style.transition = ''; });
    if (active.offsetLeft < nav.scrollLeft || active.offsetLeft + active.offsetWidth > nav.scrollLeft + nav.clientWidth) {
      nav.scrollTo({ left: Math.max(0, active.offsetLeft - 4), behavior: reducedMotion.matches ? 'instant' : 'smooth' });
    }
  }
  window.addEventListener('resize', () => {
    document.querySelectorAll('.has-tab-indicator').forEach(tabs);
  });

  function skeleton(page) {
    const line = (width = '100%', extra = '') => `<span class="skeleton-line ${extra}" style="width:${width}"></span>`;
    const card = `<div class="statcard skeleton-surface">${line('46%')}${line('64%', 'skeleton-value')}${line('72%')}</div>`;
    const chart = `<div class="combo-chart-card skeleton-chart"><header class="combo-chart-heading"><div class="combo-heading-main"><div class="combo-chart-title">${line('96px')}</div><div class="combo-chart-context">${line('140px')}</div><div class="combo-chart-amount">${line('96px', 'skeleton-value')}</div></div><div class="combo-chart-range">${line('118px', 'skeleton-range')}${line('118px', 'skeleton-range')}</div></header><div class="skeleton-plot">${[32, 49, 40, 68, 53, 76, 60, 90, 70, 82, 62, 74].map(height => `<span class="skeleton-line" style="height:${height}%"></span>`).join('')}</div></div>`;
    const table = `<div class="skeleton-surface skeleton-table">${Array.from({ length: 6 }, () => `<div>${line('42%')}${line('65%')}${line('48%')}${line('56%')}</div>`).join('')}</div>`;
    if (page === 'dashboard') return `<div class="page-skeleton" aria-hidden="true"><div class="dashboard-overview"><div class="quota-hero skeleton-surface">${line('28%')}${line('56%', 'skeleton-hero')}<div class="skeleton-pair">${line('70%')}${line('70%')}</div></div><div class="pool-health skeleton-surface">${line('46%')}${line('70%', 'skeleton-hero')}${line('32%')}</div></div><div class="dashboard-secondary">${card.repeat(3)}</div>${chart}</div>`;
    if (page === 'usage') return `<div class="page-skeleton" aria-hidden="true"><div class="cards multicol usage-summary">${card.repeat(4)}</div>${chart}<section class="skeleton-usage-detail"><h2>${line('96px')}</h2><div><div class="section-tabs usage-tabs skeleton-usage-tabs">${line('300px')}</div><div class="usage-panel"><div class="skeleton-table">${Array.from({ length: 2 }, () => `<div>${line('42%')}${line('65%')}${line('48%')}</div>`).join('')}</div></div></section></div>`;
    if (page === 'settings') return `<div class="page-skeleton skeleton-settings" aria-hidden="true"><div class="skeleton-surface">${Array.from({ length: 7 }, () => line('80%')).join('')}</div><div class="skeleton-surface">${Array.from({ length: 5 }, () => `<div class="skeleton-pair">${line('60%')}${line('100%', 'skeleton-control')}</div>`).join('')}</div></div>`;
    return `<div class="page-skeleton" aria-hidden="true"><div class="skeleton-pair skeleton-toolbar">${line('40%', 'skeleton-control')}${line('60%', 'skeleton-control')}</div>${table}</div>`;
  }

  function reveal(root) {
    if (reducedMotion.matches || !root.animate) return;
    const elements = root.id === 'main' ? [...root.children].filter(element => !element.matches('.pagehead')).slice(0, 5) : [root];
    elements.forEach((element, index) => element.animate(
      [{ opacity: .25, transform: 'translateY(5px)' }, { opacity: 1, transform: 'translateY(0)' }],
      { duration: 220, delay: index * 24, easing: 'cubic-bezier(.22, 1, .36, 1)' },
    ));
  }
  return { toast, copyFeedback, dockHints, tabs, skeleton, reveal };
})();
