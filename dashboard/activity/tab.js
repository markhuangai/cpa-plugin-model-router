const activityPanel = document.getElementById('activity-panel');
const activityList = document.getElementById('activity-list');
const activityStatus = document.getElementById('activity-status');
const activityDetailTitle = document.getElementById('activity-detail-title');
const activityDetailStatus = document.getElementById('activity-detail-status');
const activityTimeline = document.getElementById('activity-timeline');
const activityOutcome = document.getElementById('activity-outcome');
const activityUsage = document.getElementById('activity-usage');
const activityUsageRecords = document.getElementById('activity-usage-records');
const activityPrevious = document.getElementById('activity-previous');
const activityNext = document.getElementById('activity-next');
const activityPage = document.getElementById('activity-page');
const activityState = { view: 'live', offset: 0, limit: 25, id: '', timer: 0, controller: null };
const activityOutcomes = {
  live: 'In progress', success: 'Succeeded', failed: 'Failed', cancelled: 'Cancelled',
  cooldown: 'All targets cooling', unknown: 'Completion unknown'
};
const activityEvents = {
  select_group: 'Entered group', dispatch: 'Dispatched', first_payload: 'First stream payload', result: 'Attempt result', skip: 'Skipped'
};
const activityReasons = {
  already_dispatched: 'Already dispatched', group_already_visited: 'Group already visited',
  family_empty: 'No matching family connections', catalog_unavailable: 'CPA catalog unavailable',
  cooldown: 'Cooling down', retryable_failure: 'Eligible for fallback', payload_started: 'Stream already started',
  terminal_failure: 'Fallback stopped', success: 'Succeeded', cancelled: 'Cancelled',
  priority: 'Priority', 'round-robin': 'Weighted round-robin'
};

function activityText(tag, text, className = '') {
  const element = document.createElement(tag);
  element.textContent = text;
  if (className) element.className = className;
  return element;
}

function activityStepTone(event) {
  if (event.event === 'first_payload') return 'ok';
  if (event.event === 'result') {
    if (event.reason === 'success' || (event.status >= 200 && event.status < 300)) return 'ok';
    if (event.reason === 'retryable_failure') return 'warn';
    return 'error';
  }
  if (event.event === 'skip') return event.reason === 'cooldown' ? 'warn' : 'muted';
  if (event.event === 'dispatch') return 'info';
  return 'muted';
}

function showActivityList(page) {
  activityStatus.textContent = page.total ? '' : activityState.view === 'live' ? 'No routed requests in progress.' : 'No routing history yet.';
  activityPage.textContent = page.total ? `${activityState.offset + 1}–${activityState.offset + page.items.length} of ${page.total}` : '';
  activityPrevious.disabled = activityState.offset === 0;
  activityNext.disabled = activityState.offset + activityState.limit >= page.total;
  const focusedId = activityList.contains(document.activeElement) ? document.activeElement.dataset.id : '';
  activityList.replaceChildren(...page.items.map(item => {
    const row = document.createElement('li');
    const button = activityText('button', '', 'activity-row');
    button.type = 'button';
    button.dataset.id = item.id;
    const selected = item.id === activityState.id;
    button.setAttribute('aria-current', String(selected));
    const top = activityText('span', '', 'activity-row-top');
    const outcome = activityText('span', activityOutcomes[item.outcome] || item.outcome, 'activity-outcome');
    outcome.dataset.outcome = item.outcome;
    top.append(activityText('strong', item.route, 'activity-route-name'), outcome);
    const meta = activityText('span', formatRequestTime(item.started_at), 'activity-meta');
    button.append(top, meta);
    row.append(button);
    return row;
  }));
  if (focusedId) {
    const focused = Array.from(activityList.querySelectorAll('button')).find(button => button.dataset.id === focusedId);
    focused?.focus({ preventScroll: true });
  }
}

function showActivityDetail(detail) {
  activityDetailTitle.textContent = detail.route;
  activityOutcome.textContent = activityOutcomes[detail.outcome] || detail.outcome;
  activityOutcome.className = 'activity-outcome';
  activityOutcome.dataset.outcome = detail.outcome;
  const timing = detail.finished_at
    ? ' · ' + (new Date(detail.finished_at) - new Date(detail.started_at)) + ' ms'
    : '';
  activityDetailStatus.textContent = formatRequestTime(detail.started_at) + (detail.stream ? ' · Stream' : '') + timing + (detail.storage_error ? ' · ' + detail.storage_error : '');
  activityTimeline.replaceChildren(...detail.events.map(event => {
    const row = activityText('li', '', 'activity-step');
    row.dataset.event = event.event;
    row.dataset.tone = activityStepTone(event);
    const head = activityText('div', '', 'activity-step-head');
    head.append(activityText('strong', (activityEvents[event.event] || event.event) + (event.attempt ? ' · attempt ' + event.attempt : ''), 'activity-step-title'));
    const badges = activityText('span', '', 'activity-step-badges');
    if (event.status) {
      const pill = activityText('span', 'HTTP ' + event.status, 'status-pill ' + (event.status >= 200 && event.status < 300 ? 'success' : 'failure'));
      badges.append(pill);
    }
    if (event.elapsed_ms) badges.append(activityText('span', event.elapsed_ms + ' ms', 'activity-step-timing'));
    if (badges.childElementCount) head.append(badges);
    row.append(head);
    const pathText = [event.path?.join(' → '), event.target].filter(Boolean).join(' · ');
    if (pathText) row.append(activityText('span', pathText, 'activity-step-path'));
    const detailFields = [];
    if (event.provider) detailFields.push('CPA provider ' + event.provider, event.model);
    if (activityReasons[event.reason]) detailFields.push(activityReasons[event.reason]);
    if (event.retry_ms) detailFields.push('retry in ' + event.retry_ms + ' ms');
    if (detailFields.length) row.append(activityText('span', detailFields.filter(Boolean).join(' · '), 'activity-step-detail'));
    return row;
  }));
  activityUsage.hidden = false;
  activityUsageRecords.replaceChildren(...detail.usage.map(record => {
    const row = activityText('li', '', 'activity-usage-card');
    row.append(activityText('strong', 'Attempt ' + record.attempt + ' · ' + formatNumber(record.total_tokens) + ' tokens'),
      activityText('span', [record.provider, record.executor_type, record.physical_model,
        record.estimated_usd == null ? 'Cost unavailable' : 'Estimated ' + formatUSD(record.estimated_usd)].filter(Boolean).join(' · '), 'activity-meta'));
    return row;
  }));
  if (!detail.usage.length) {
    activityUsageRecords.append(activityText('li', 'No linked usage records.', 'activity-note'));
  }
}

function stopActivityPolling() {
  window.clearTimeout(activityState.timer);
  activityState.controller?.abort();
  activityState.controller = null;
}

async function refreshActivity() {
  stopActivityPolling();
  if (document.hidden || activityPanel.hidden || !hasManagementAccess()) return;
  const controller = new AbortController();
  activityState.controller = controller;
  const options = { signal: controller.signal };
  const params = new URLSearchParams({ view: activityState.view, offset: activityState.offset, limit: activityState.limit });
  const request = requestManagementJSON(ACTIVITY_API + '?' + params, options);
  const selected = activityState.id;
  const detail = selected ? requestManagementJSON(ACTIVITY_API + '/detail?id=' + encodeURIComponent(selected), options) : null;
  const [page, selection] = await Promise.allSettled([request, detail]);
  if (activityState.controller !== controller) return;
  if (page.status === 'fulfilled') {
    const result = page.value;
    if (activityState.offset > 0 && activityState.offset >= result.total) {
      activityState.offset = Math.max(0, Math.ceil(result.total / activityState.limit) - 1) * activityState.limit;
      refreshActivity();
      return;
    }
    showActivityList(result);
  } else {
    activityStatus.textContent = page.reason.message;
  }
  if (selected && selection.status === 'fulfilled') showActivityDetail(selection.value);
  if (selected && selection.status === 'rejected') {
    activityDetailStatus.textContent = selection.reason.message;
    if (selection.reason.status === 404) {
      activityDetailTitle.textContent = 'Request details';
      activityOutcome.textContent = '';
      activityTimeline.replaceChildren();
      activityUsage.hidden = true;
    }
  }
  if (hasManagementAccess()) activityState.timer = window.setTimeout(refreshActivity, 2000);
}

function initializeActivityEvents() {
  activityPanel.querySelectorAll('[data-activity-view]').forEach(button => {
    button.addEventListener('click', () => {
      activityState.view = button.dataset.activityView;
      activityState.offset = 0;
      activityPanel.querySelectorAll('[data-activity-view]').forEach(option => option.setAttribute('aria-pressed', String(option === button)));
      refreshActivity();
    });
  });
  activityList.addEventListener('click', event => {
    const row = event.target.closest('button[data-id]');
    if (!row) return;
    activityState.id = row.dataset.id;
    activityDetailTitle.textContent = 'Request details';
    activityOutcome.textContent = '';
    activityDetailStatus.textContent = 'Loading request…';
    activityTimeline.replaceChildren();
    activityUsage.hidden = true;
    refreshActivity();
  });
  activityPrevious.addEventListener('click', () => {
    activityState.offset = Math.max(0, activityState.offset - activityState.limit);
    refreshActivity();
  });
  activityNext.addEventListener('click', () => {
    activityState.offset += activityState.limit;
    refreshActivity();
  });
}
