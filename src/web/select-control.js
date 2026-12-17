'use strict';

function enhanceSelects(root) {
  root.querySelectorAll('select:not([multiple])').forEach(select => {
    if (selectControls.has(select)) { syncSelect(select); return; }
    const labels = [...new Set([...select.labels, select.closest('label')].filter(Boolean))];
    const labelContent = labels[0]?.cloneNode(true);
    labelContent?.querySelectorAll('select, input, button, small').forEach(node => node.remove());
    const label = select.getAttribute('aria-label') || labelContent?.textContent.trim() || '选择选项';
    const id = `select-list-${++selectId}`;
    const wrapper = document.createElement('span');
    wrapper.className = `select-control${select.classList.contains('round') ? ' control-comfortable' : ''}`;
    const trigger = h(`<button type="button" class="select-trigger control-trigger" id="${id}-trigger" aria-label="${esc(label)}" aria-expanded="false"><span class="select-value"></span></button>`);
    const panel = h(`<div class="select-list" id="${id}" hidden><div class="select-search" hidden>${icon('search', 14)}<input type="search" maxlength="200" autocomplete="off" role="combobox" aria-label="搜索${esc(label)}" aria-autocomplete="list" aria-controls="${id}-options" aria-expanded="false" placeholder="搜索"></div><div class="select-options" id="${id}-options" role="listbox" aria-label="${esc(label)}"></div><p class="select-empty" role="status" hidden>暂无匹配项</p></div>`);
    if (typeof panel.showPopover === 'function') panel.setAttribute('popover', 'manual');
    const value = trigger.querySelector('.select-value');
    const searchWrap = panel.querySelector('.select-search'), search = searchWrap.querySelector('input');
    const list = panel.querySelector('.select-options'), empty = panel.querySelector('.select-empty');
    labels.forEach(node => { node.htmlFor = trigger.id; });
    select.before(wrapper);
    wrapper.append(select, trigger, panel);
    select.classList.add('select-native');
    select.tabIndex = -1;
    select.setAttribute('aria-hidden', 'true');
    let active = select.selectedIndex, searchable = false, query = '', typeahead = '', typedAt = 0;
    const items = new Map();
    const disabled = option => option.disabled || option.parentElement.matches('optgroup:disabled');
    const visible = () => [...select.options].map((option, index) => ({ option, index })).filter(({ option }) => option.textContent.toLocaleLowerCase().includes(query));
    const enabled = () => visible().filter(({ option }) => !disabled(option)).map(({ index }) => index);
    const scrollActive = () => {
      const item = items.get(active);
      if (!item) return;
      if (item.offsetTop < list.scrollTop) list.scrollTop = item.offsetTop;
      else if (item.offsetTop + item.offsetHeight > list.scrollTop + list.clientHeight) list.scrollTop = item.offsetTop + item.offsetHeight - list.clientHeight;
    };
    const paint = () => {
      const options = visible(), indices = enabled();
      if (!indices.includes(active)) active = indices[0] ?? -1;
      list.replaceChildren(); items.clear();
      let group = null;
      for (const { option, index } of options) {
        const parent = option.parentElement;
        if (parent.tagName === 'OPTGROUP' && parent !== group) {
          const heading = document.createElement('div');
          heading.className = 'select-group'; heading.setAttribute('role', 'presentation'); heading.textContent = parent.label;
          list.append(heading);
        }
        group = parent;
        const item = document.createElement('div');
        item.className = 'select-option'; item.id = `${id}-option-${index}`; item.dataset.optionIndex = index;
        item.setAttribute('role', 'option'); item.setAttribute('aria-selected', String(index === select.selectedIndex));
        if (disabled(option)) item.setAttribute('aria-disabled', 'true');
        item.classList.toggle('is-active', index === active);
        const text = document.createElement('span');
        text.className = 'text-clip'; text.textContent = option.textContent; text.title = option.textContent;
        item.append(text);
        if (index === select.selectedIndex) item.insertAdjacentHTML('beforeend', '<span class="select-check" aria-hidden="true">✓</span>');
        items.set(index, item); list.append(item);
      }
      empty.hidden = options.length > 0;
      trigger.removeAttribute('aria-activedescendant'); search.removeAttribute('aria-activedescendant');
      if (active >= 0) (searchable ? search : trigger).setAttribute('aria-activedescendant', `${id}-option-${active}`);
      scrollActive();
    };
    const close = () => {
      if (panel.hasAttribute('popover') && panel.matches(':popover-open')) panel.hidePopover();
      panel.hidden = true;
      if (panel.parentElement !== wrapper) wrapper.append(panel);
      trigger.setAttribute('aria-expanded', 'false'); search.setAttribute('aria-expanded', 'false');
      trigger.removeAttribute('aria-activedescendant'); search.removeAttribute('aria-activedescendant');
      search.value = query = typeahead = '';
      if (openSelection?.trigger === trigger) openSelection = null;
    };
    const sync = () => {
      searchable = select.options.length >= 12;
      panel.classList.toggle('is-searchable', searchable); searchWrap.hidden = !searchable;
      trigger.setAttribute('role', searchable ? 'button' : 'combobox');
      trigger.setAttribute('aria-haspopup', searchable ? 'dialog' : 'listbox');
      trigger.setAttribute('aria-controls', searchable ? id : list.id);
      if (searchable) { panel.setAttribute('role', 'dialog'); panel.setAttribute('aria-label', label); }
      else { panel.removeAttribute('role'); panel.removeAttribute('aria-label'); }
      trigger.disabled = select.matches(':disabled'); value.textContent = select.selectedOptions[0]?.textContent || '请选择';
      value.title = value.textContent;
      for (const name of ['aria-labelledby', 'aria-describedby', 'aria-invalid']) {
        if (select.hasAttribute(name)) trigger.setAttribute(name, select.getAttribute(name));
        else trigger.removeAttribute(name);
      }
      if (searchable) trigger.removeAttribute('aria-required');
      else trigger.setAttribute('aria-required', String(select.required));
      if (select.validity.valid && trigger.dataset.validationHint) { delete trigger.dataset.validationHint; delete trigger.dataset.tooltip; }
      if (trigger.disabled) close();
      else if (!panel.hidden) { active = select.selectedIndex; paint(); }
    };
    const open = () => {
      if (select.matches(':disabled')) return;
      query = ''; search.value = '';
      if (!enabled().length) return;
      openSelection?.close(); closeHint();
      active = select.selectedIndex;
      panel.hidden = false;
      if (panel.hasAttribute('popover')) panel.showPopover();
      else {
        const styles = getComputedStyle(wrapper);
        for (const name of ['--control-height', '--control-font-size', '--control-padding']) panel.style.setProperty(name, styles.getPropertyValue(name));
        document.body.append(panel);
      }
      trigger.setAttribute('aria-expanded', 'true'); search.setAttribute('aria-expanded', 'true');
      openSelection = { trigger, wrapper, list: panel, close };
      paint(); positionFloatingPanel(panel, trigger, !searchable, { minWidth: searchable ? 240 : 0 }); scrollActive();
      if (searchable) search.focus({ preventScroll: true });
    };
    const choose = index => {
      if (!enabled().includes(index) || select.matches(':disabled')) return;
      const changed = select.selectedIndex !== index;
      select.selectedIndex = index; sync(); close(); trigger.focus({ preventScroll: true });
      if (changed) { select.dispatchEvent(new Event('input', { bubbles: true })); select.dispatchEvent(new Event('change', { bubbles: true })); }
    };
    const filter = () => {
      query = search.value.trim().toLocaleLowerCase(); active = -1; paint(); list.scrollTop = 0;
    };
    search.addEventListener('input', event => { if (!event.isComposing) filter(); });
    search.addEventListener('compositionend', filter);
    list.addEventListener('pointerdown', event => { if (event.target.closest('[data-option-index]')) event.preventDefault(); });
    list.addEventListener('click', event => {
      const item = event.target.closest('[data-option-index]');
      if (item) { event.preventDefault(); choose(Number(item.dataset.optionIndex)); }
    });
    const onKey = event => {
      if (event.isComposing) return;
      const editing = event.target === search;
      if (event.key === 'Escape' && !panel.hidden) {
        event.preventDefault(); event.stopPropagation();
        if (editing && search.value) { search.value = ''; filter(); }
        else { close(); trigger.focus({ preventScroll: true }); }
        return;
      }
      if (event.key === 'Tab' && !panel.hidden) { close(); if (editing) trigger.focus({ preventScroll: true }); return; }
      if (['ArrowDown', 'ArrowUp'].includes(event.key) || (!editing && ['Home', 'End'].includes(event.key))) {
        event.preventDefault();
        if (panel.hidden) { open(); return; }
        const indices = enabled(), current = indices.indexOf(active);
        active = event.key === 'Home' ? indices[0] : event.key === 'End' ? indices[indices.length - 1] : indices[Math.max(0, Math.min(indices.length - 1, current + (event.key === 'ArrowDown' ? 1 : -1)))];
        paint(); return;
      }
      if ((event.key === 'Enter' || (!editing && event.key === ' ')) && !panel.hidden) { event.preventDefault(); choose(active); return; }
      if (!editing && event.key.length === 1 && event.key !== ' ' && !event.ctrlKey && !event.metaKey && !event.altKey) {
        event.preventDefault(); if (panel.hidden) open();
        if (searchable) { search.value = event.key; filter(); return; }
        typeahead = performance.now() - typedAt > 700 ? event.key : typeahead + event.key; typedAt = performance.now();
        const match = enabled().find(index => select.options[index].textContent.trim().toLocaleLowerCase().startsWith(typeahead.toLocaleLowerCase()));
        if (match !== undefined) { active = match; paint(); }
      }
    };
    trigger.addEventListener('click', () => panel.hidden ? open() : close());
    trigger.addEventListener('keydown', onKey); panel.addEventListener('keydown', onKey);
    select.addEventListener('change', sync);
    select.addEventListener('invalid', event => {
      event.preventDefault(); trigger.setAttribute('aria-invalid', 'true');
      trigger.dataset.validationHint = 'true'; trigger.dataset.tooltip = select.validationMessage;
      trigger.focus({ preventScroll: true }); showHint(trigger);
    });
    selectControls.set(select, { sync }); sync();
  });
}
