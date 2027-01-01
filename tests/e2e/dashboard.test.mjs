import assert from 'node:assert/strict';
import { existsSync } from 'node:fs';
import { createServer } from 'node:http';
import { once } from 'node:events';
import { isDeepStrictEqual } from 'node:util';
import { test } from 'node:test';
import { chromium } from 'playwright-core';

const defaultChrome = '/usr/bin/google-chrome';
const configPath = '/v8/management/config/plugins/configs/model-router';
const validatePath = '/v0/management/plugins/model-router/validate';
const isManagement = url => /^\/v[08]\/management\//.test(new URL(url).pathname);

function configurationEvents(page) {
  const events = [];
  page.on('console', message => {
    const prefix = 'model_router.config ';
    if (message.text().startsWith(prefix)) {
      events.push({ level: message.type(), ...JSON.parse(message.text().slice(prefix.length)) });
    }
  });
  return events;
}

function dashboardEnvironment() {
  const dashboardUrl = process.env.DASHBOARD_URL;
  const managementKey = process.env.DASHBOARD_MANAGEMENT_KEY;
  const executablePath = process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE || defaultChrome;
  assert.ok(dashboardUrl, 'DASHBOARD_URL must point to a disposable local CPA instance');
  assert.ok(managementKey, 'DASHBOARD_MANAGEMENT_KEY must be set for that instance');
  assert.equal(process.env.DASHBOARD_E2E_ALLOW_MUTATIONS, '1', 'set DASHBOARD_E2E_ALLOW_MUTATIONS=1 only for an isolated test instance');
  assert.ok(existsSync(executablePath), `Chromium executable does not exist: ${executablePath}`);
  const cpa = new URL(dashboardUrl);
  assert.ok(['http:', 'https:'].includes(cpa.protocol) && ['127.0.0.1', 'localhost', '[::1]'].includes(cpa.hostname)
    && !cpa.username && !cpa.password, 'DASHBOARD_URL must be a loopback HTTP(S) URL without embedded credentials');
  return { dashboardUrl, cpaOrigin: cpa.origin, dashboardPath: cpa.pathname, managementKey, executablePath };
}

// Fixture format: CPAMC v1.27.0 src/utils/encryption.ts and src/services/storage/secureStorage.ts.
function cpamcStorage(value, version, host, userAgent) {
  const key = Buffer.from(`cli-proxy-api-webui::secure-storage|${host}${version === 1 ? `|${userAgent}` : ''}`);
  const bytes = Buffer.from(JSON.stringify(value));
  return `enc::v${version}::${Buffer.from(bytes.map((byte, index) => byte ^ key[index % key.length])).toString('base64')}`;
}

function localDateTime(date) {
  const local = new Date(date.getTime() - date.getTimezoneOffset() * 60_000);
  return local.toISOString().slice(0, 16);
}

async function waitForLayout(page) {
  await page.evaluate(() => new Promise((resolve) => {
    requestAnimationFrame(() => requestAnimationFrame(() => setTimeout(resolve, 100)));
  }));
}

async function routeAliases(page) {
  return page.locator('.route-card input[data-field="alias"]').evaluateAll((inputs) => inputs.map((input) => input.value));
}

async function waitForUsageReady(page) {
  await page.waitForFunction(() => {
    const panel = document.querySelector('#usage-panel');
    const status = document.querySelector('#usage-status')?.textContent || '';
    return panel?.getAttribute('aria-busy') !== 'true' && !/^(Loading|Refreshing|Open Usage)/.test(status);
  }, { timeout: 20_000 });
  const status = await page.locator('#usage-status').textContent();
  assert.doesNotMatch(status || '', /Refresh failed|could not be loaded|could not be saved/i, status || '');
}

async function recordDashboardUsage(page, baseUrl, managementKey, routerModel, providerModels) {
  const managementHeaders = { Authorization: 'Bearer ' + managementKey };
  const keys = await page.request.get(baseUrl + '/v8/management/config/access/api-keys', { headers: managementHeaders });
  assert.ok(keys.ok(), 'the disposable CPA should expose a client key');
  const [key] = await keys.json();
  assert.ok(key, 'the disposable CPA needs a client key');
  const headers = { Authorization: 'Bearer ' + key };
  let registered = false;
  for (let poll = 0; poll < 100 && !registered; poll++) {
    const models = await page.request.get(baseUrl + '/v1/models', { headers, timeout: 2000 });
    if (models.ok()) registered = (await models.json()).data.some((item) => item.id === routerModel);
    if (!registered) await new Promise((resolve) => setTimeout(resolve, 100));
  }
  assert.ok(registered, 'the saved router alias should be registered in CPA');

  for (let index = 0; index < 4; index++) {
    const reply = await page.request.post(baseUrl + '/v1/chat/completions', {
      headers,
      data: { model: routerModel, messages: [{ role: 'user', content: index === 1 ? 'dashboard fixture fail east' : 'dashboard usage fixture' }] },
    });
    assert.equal(reply.status(), 200, 'the disposable CPA should execute each real routed request');
    assert.equal((await reply.json()).model, routerModel);
  }
  const params = new URLSearchParams({ router_model: routerModel, dimension: 'router_model' });
  for (let poll = 0; poll < 100; poll++) {
    const groups = await page.request.get(baseUrl + '/v0/management/plugins/model-router/usage/groups?' + params, { headers: managementHeaders });
    assert.ok(groups.ok());
    const [group] = (await groups.json()).items;
    if (group?.requests === 5) {
      assert.deepEqual(group.provider_subtotals.map((item) => item.provider_model).sort(), [...providerModels].sort());
      return;
    }
    await new Promise((resolve) => setTimeout(resolve, 100));
  }
  assert.fail('the four completions and failed east attempt should appear in router usage');
}

test('dashboard reuses CPAMC credentials and preserves manual recovery', { timeout: 120_000 }, async (t) => {
  const { dashboardUrl, managementKey, executablePath } = dashboardEnvironment();
  const { host, origin } = new URL(dashboardUrl);
  const fixtureUserAgent = 'CPAMC-session-fixture/1';
  const auth = (key) => ({ state: { apiBase: origin, managementKey: key, rememberPassword: Boolean(key) }, version: 0 });
  const stored = (value, version = 2) => cpamcStorage(value, version, host, fixtureUserAgent);
  const currentAuth = stored(auth(managementKey));
  const scenarios = [
    { name: 'v2 saved session', local: { 'cli-proxy-auth': currentAuth } },
    { name: 'v2 survives a changed user agent', local: { 'cli-proxy-auth': currentAuth }, userAgent: 'CPAMC-session-fixture/2' },
    { name: 'v1 saved session', local: { 'cli-proxy-auth': stored(auth(managementKey), 1) } },
    { name: 'v1 standalone key', session: { managementKey: stored(managementKey, 1) } },
    { name: 'legacy plaintext key', local: { managementKey } },
    { name: 'v2 overrides legacy entries', local: { 'cli-proxy-auth': currentAuth, managementKey: 'stale-fixture-key' }, session: { managementKey: 'stale-fixture-key', 'cli-proxy-auth': stored(auth('stale-fixture-key'), 1) } },
    { name: 'v2 session storage', session: { 'cli-proxy-auth': currentAuth } },
    { name: 'missing storage', fallback: true },
    { name: 'remembering disabled does not revive legacy keys', local: { 'cli-proxy-auth': stored(auth(undefined)), managementKey }, session: { managementKey }, fallback: true },
    { name: 'corrupt v2 does not revive legacy keys', local: { 'cli-proxy-auth': 'enc::v2::not-base64!', managementKey }, fallback: true },
    { name: 'corrupt v1 standalone key', session: { managementKey: 'enc::v1::not-base64!' }, fallback: true },
    { name: 'encoded non-JSON key', session: { managementKey: stored(managementKey).slice(0, -4) }, fallback: true },
    { name: 'unsupported saved session', local: { 'cli-proxy-auth': 'enc::v3::unsupported' }, fallback: true },
    { name: 'unsupported standalone key', session: { managementKey: 'enc::v3::unsupported' }, fallback: true },
    { name: 'rejected key is not retried after reload', local: { 'cli-proxy-auth': stored(auth('rejected-fixture-key')) }, fallback: true, rejected: true },
  ];
  const browser = await chromium.launch({ executablePath, headless: true, args: ['--no-sandbox', '--disable-setuid-sandbox'] });
  try {
    for (const scenario of scenarios) await t.test(scenario.name, async () => {
      const context = await browser.newContext({ userAgent: scenario.userAgent || fixtureUserAgent });
      try {
        const local = scenario.local || {};
        const session = scenario.session || {};
        await context.addInitScript(({ origin, local, session }) => {
          if (location.origin !== origin) return;
          for (const [key, value] of Object.entries(local)) localStorage.setItem(key, value);
          for (const [key, value] of Object.entries(session)) sessionStorage.setItem(key, value);
        }, { origin, local, session });
        const page = await context.newPage();
        const pageErrors = [];
        const managementRequests = [];
        const events = configurationEvents(page);
        page.on('pageerror', (error) => pageErrors.push(error.message));
        page.on('request', (request) => {
          if (isManagement(request.url())) managementRequests.push(request);
        });
        await page.goto(dashboardUrl, { waitUntil: 'domcontentloaded' });
        if (scenario.fallback) {
          await page.locator('#auth-dock').waitFor({ state: 'visible' });
          await page.waitForFunction(() => !document.getElementById('connect').disabled);
          assert.equal(await page.locator('#workspace').isVisible(), false);
          if (scenario.rejected) {
            assert.ok(managementRequests.length > 0);
            const requestCount = managementRequests.length;
            await page.reload({ waitUntil: 'domcontentloaded' });
            await page.locator('#auth-dock').waitFor({ state: 'visible' });
            assert.equal(managementRequests.length, requestCount, 'a rejected saved key must not be retried');
          } else assert.equal(managementRequests.length, 0, 'unavailable credentials must not reach the Management API');
          await page.locator('#management-key').fill(managementKey);
          await page.locator('#connect').click();
        }
        await page.locator('#workspace').waitFor({ state: 'visible' });
        await page.locator('#model-status[data-tone="ready"]').waitFor();
        assert.equal(await page.locator('#auth-dock').isVisible(), false);
        await page.getByRole('tab', { name: 'Usage tracking' }).click();
        await waitForUsageReady(page);
        if (!scenario.rejected) {
          assert.ok(managementRequests.length > 0);
          assert.ok(managementRequests.every((request) => request.headers().authorization === `Bearer ${managementKey}`));
        }
        assert.ok(managementRequests.every(request => !new URL(request.url()).pathname.endsWith('/api-keys')));
        const loads = events.filter(event => event.phase === 'load' && event.outcome !== 'start');
        assert.ok(managementRequests.filter(request => new URL(request.url()).pathname === configPath).every(request => request.method() === 'GET'));
        assert.ok(managementRequests.some(request => new URL(request.url()).pathname === configPath));
        assert.ok(managementRequests.some(request => new URL(request.url()).pathname === '/v0/management/plugins/model-router/catalog'));
        assert.deepEqual(loads.map(event => [event.level, event.status]), scenario.rejected
          ? [['warning', 401], ['info', 200]] : [['info', 200]]);
        assert.ok(!JSON.stringify(events).includes(managementKey));
        const hostStorage = await page.evaluate(() => [localStorage, sessionStorage].map((storage) =>
          Object.fromEntries(['cli-proxy-auth', 'managementKey'].map((key) => [key, storage.getItem(key)]))));
        assert.deepEqual(hostStorage, [local, session].map((storage) =>
          Object.fromEntries(['cli-proxy-auth', 'managementKey'].map((key) => [key, storage[key] ?? null]))));
        assert.deepEqual(pageErrors, []);
      } finally {
        await context.close();
      }
    });
  } finally {
    await browser.close();
  }
});

test('dashboard tabs retain their browser interactions after source assembly', { timeout: 120_000 }, async () => {
  const { dashboardUrl, managementKey, executablePath } = dashboardEnvironment();

  const browser = await chromium.launch({
    executablePath,
    headless: true,
    args: ['--no-sandbox', '--disable-setuid-sandbox'],
  });
  const page = await browser.newPage({ viewport: { width: 390, height: 844 } });
  const pageErrors = [];
  const failedApiResponses = [];
  page.on('pageerror', (error) => pageErrors.push(error.message));
  page.on('response', (response) => {
    if (isManagement(response.url()) && response.status() >= 400) {
      failedApiResponses.push(`${response.status()} ${new URL(response.url()).pathname}`);
    }
  });

  try {
    await page.goto(dashboardUrl, { waitUntil: 'domcontentloaded' });
    await page.locator('#management-key').fill(managementKey);
    await page.locator('#connect').click();
    await page.locator('#workspace').waitFor({ state: 'visible' });
    await page.locator('#model-status[data-tone="ready"]').waitFor();

    assert.equal(await page.locator('[role="tab"]').count(), 3);
    assert.equal(await page.locator('#configuration-tab').getAttribute('aria-selected'), 'true');
    assert.deepEqual(await routeAliases(page), [], 'the disposable E2E instance should start without routes');

    const modelA = 'east/dashboard-e2e-model-a';
    const modelB = 'west/dashboard-e2e-model-b';
    const targetA = JSON.stringify({ model: modelA, provider: 'openai-compatible-east' });
    const targetB = JSON.stringify({ model: modelB, provider: 'openai-compatible-west' });
    for (let index = 0; index < 5; index++) {
      await page.locator('#add-route').click();
      let card = page.locator('.route-card').nth(index);
      assert.equal(await card.locator('details[open]').count(), 1, 'a new draft opens immediately');
      await card.locator('input[data-field="alias"]').fill(`dashboard-e2e-${index}`);
      if (index === 0) {
        await card.locator('select[data-field="strategy"]').selectOption('round-robin');
        card = page.locator('.route-card').nth(index);
      }
      await card.locator('select[data-target-field="model"]').selectOption(targetA);
      if (index === 0) await card.locator('input[data-target-field="weight"]').fill('3');
    }
    const firstSelect = page.locator('.route-card').first().locator('select[data-target-field="model"]');
    const optgroupLabels = await firstSelect.locator('optgroup').evaluateAll((groups) => groups.map((group) => group.label));
    assert.ok(optgroupLabels.includes('Router groups'));
    assert.ok(optgroupLabels.includes('openai-compatible/east'));
    assert.ok(optgroupLabels.includes('openai-compatible/west'));
    assert.equal(optgroupLabels.includes('CPA-managed'), false, 'CPA-managed category should not duplicate models');
    assert.equal(optgroupLabels.includes('Provider families'), false, 'Provider families category should not duplicate models');
    const modelOptions = await firstSelect.locator('option').evaluateAll((options) => options.map((option) => option.value).filter(Boolean));
    assert.equal(new Set(modelOptions).size, modelOptions.length, 'each target option should appear once');
    assert.ok(modelOptions.includes(targetA));
    assert.ok(modelOptions.includes(targetB));

    let firstRoute = page.locator('.route-card').first();
    await firstRoute.locator('button[data-action="add-target"]').click();
    firstRoute = page.locator('.route-card').first();
    await firstRoute.locator('.target-row').nth(1).locator('select[data-target-field="model"]').selectOption(targetB);
    await firstRoute.locator('.target-row').nth(1).locator('input[data-target-field="weight"]').fill('1');
    await firstRoute.locator('.target-row').nth(1).locator('button[data-action="target-up"]').click();
    firstRoute = page.locator('.route-card').first();
    assert.deepEqual(await firstRoute.locator('select[data-target-field="model"]').evaluateAll((selects) => selects.map((select) => select.value)), [
      targetB,
      targetA,
    ]);
    await firstRoute.locator('.target-row').first().locator('button[data-action="target-down"]').click();

    const beforeAliases = Array.from({ length: 5 }, (_, index) => `dashboard-e2e-${index}`);
    assert.equal(await page.locator('.route-card [data-action="up"]:enabled, .route-card [data-action="down"]:enabled').count(), 0,
      'new routes must be saved before participating in display reordering');

    await page.locator('#add-route').click();
    await page.locator('.route-card').last().locator('button[data-action="remove"]').click();
    assert.deepEqual(await routeAliases(page), beforeAliases);
    await page.locator('#save').click();
    await page.waitForFunction(() => document.querySelector('#save-state')?.textContent === 'Saved in CPA', { timeout: 20_000 });

    await page.reload({ waitUntil: 'domcontentloaded' });
    await page.locator('#workspace').waitFor({ state: 'visible' });
    await page.locator('#model-status[data-tone="ready"]').waitFor();
    const cards = page.locator('.route-card');
    assert.deepEqual(await routeAliases(page), beforeAliases);
    assert.equal(await cards.locator('details[open]').count(), 0);
    const firstSummary = cards.first().locator('summary');
    assert.match(await firstSummary.innerText(), /dashboard-e2e-0\s+2 targets/);
    await firstSummary.focus();
    await page.keyboard.press('Enter');
    const secondSummary = cards.nth(1).locator('summary');
    await secondSummary.focus();
    await page.keyboard.press('Space');
    assert.equal(await cards.locator('details[open]').count(), 2);
    assert.equal(await page.locator('#save-state').getAttribute('data-dirty'), 'false');
    await cards.nth(1).locator('[data-field="alias"]').fill('dashboard-e2e-edited');
    assert.match(await secondSummary.innerText(), /dashboard-e2e-edited/);
    await secondSummary.click();
    await secondSummary.click();
    assert.equal(await cards.nth(1).locator('[data-field="alias"]').inputValue(), 'dashboard-e2e-edited');
    await cards.nth(1).locator('[data-field="alias"]').fill(beforeAliases[1]);
    assert.equal(await page.locator('#save-state').getAttribute('data-dirty'), 'false');
    await secondSummary.click();
    assert.equal(await cards.locator('details[open]').count(), 1);

    await recordDashboardUsage(page, new URL(dashboardUrl).origin, managementKey, beforeAliases[0], [modelA, modelB]);
    await page.getByRole('tab', { name: 'Usage tracking' }).click();
    await page.locator('#usage-panel').waitFor({ state: 'visible' });
    await waitForUsageReady(page);
    assert.equal(await page.locator('#group-dimension').inputValue(), 'router_model');
    const routerTotal = page.locator('#usage-groups .router-total');
    await routerTotal.waitFor();
    assert.equal(await routerTotal.count(), 1);
    assert.match(await routerTotal.innerText(), /dashboard-e2e-0/);
    const providers = page.locator('.provider-subtotal .provider-subtotal-name');
    assert.deepEqual((await providers.allTextContents()).sort(), [modelA, modelB]);
    assert.match(await page.locator('#group-page-status').innerText(), /of 1 groups/);
    assert.equal(await page.locator('#usage-requests tr').count(), 5);
    await page.locator('#usage-requests').getByText(modelA, { exact: true }).first().waitFor();
    const retryRow = page.locator('#usage-requests tr').filter({ hasText: 'dashboard-e2e-0-retry' });
    await retryRow.getByText(modelB, { exact: true }).waitFor();
    for (const selector of [
      '#usage-range', '#usage-granularity', '#usage-router-model', '#usage-provider-model',
      '#usage-source', '#usage-service-tier', '#usage-result', '#usage-refresh',
      '#group-dimension', '#group-page-size', '#request-page-size', '#token-chart',
      '#model-chart', '#cost-chart', '#efficiency-chart',
    ]) assert.equal(await page.locator(selector).count(), 1, `${selector} should be present`);

    await page.locator('#usage-range').selectOption('custom');
    assert.equal(await page.locator('#usage-custom-range').isVisible(), true);
    const to = new Date(Date.now() + 60_000);
    const from = new Date(to.getTime() - 60 * 60 * 1000);
    await page.locator('#usage-from').fill(localDateTime(from));
    await page.locator('#usage-from').dispatchEvent('change');
    await page.locator('#usage-to').fill(localDateTime(to));
    await page.locator('#usage-to').dispatchEvent('change');
    await page.locator('#usage-granularity').selectOption('day');
    await page.locator('#group-dimension').selectOption('provider');
    await page.locator('#group-page-size').selectOption('25');
    await page.locator('#request-page-size').selectOption('25');
    await page.locator('#usage-result').selectOption('success');
    await page.locator('#usage-refresh').click();
    await waitForUsageReady(page);

    const sortButton = page.locator('#group-headers button[data-sort-field]').first();
    await sortButton.click();
    await waitForUsageReady(page);
    await page.locator('#group-columns summary').click();
    const column = page.locator('#group-column-options input[data-column-kind="group"]').first();
    const columnKey = await column.getAttribute('data-column-key');
    await column.uncheck();
    assert.equal(await page.locator(`#group-table th[data-column="${columnKey}"]`).count(), 0);
    await page.locator(`#group-column-options input[data-column-kind="group"][data-column-key="${columnKey}"]`).check();

    assert.match(await page.locator('#metric-token-detail').innerText(), /160 cache read · 80 cache write/);
    const writeLegend = page.locator('[data-token-series="cache_creation"]');
    const tokenChart = page.locator('#token-chart');
    const tooltip = page.locator('#chart-tooltip');
    await tokenChart.focus();
    await page.keyboard.press('End');
    await tooltip.waitFor({ state: 'visible' });
    assert.match(await tooltip.innerText(), /Cache write\s+[1-9]\d*/);
    await writeLegend.click();
    assert.equal(await writeLegend.getAttribute('aria-pressed'), 'false');
    await tokenChart.focus();
    await page.keyboard.press('End');
    assert.doesNotMatch(await tooltip.innerText(), /Cache write/);
    await writeLegend.click();
    assert.equal(await writeLegend.getAttribute('aria-pressed'), 'true');

    const tokenLegend = page.locator('[data-token-series="input"]');
    await tokenLegend.click();
    assert.equal(await tokenLegend.getAttribute('aria-pressed'), 'false');
    await tokenLegend.click();
    assert.equal(await tokenLegend.getAttribute('aria-pressed'), 'true');
    await page.getByRole('button', { name: 'Zoom token trend in' }).click();
    await page.getByRole('button', { name: 'Reset token trend zoom' }).click();

    await page.locator('#usage-pricing').click();
    await page.locator('#pricing-dialog[open]').waitFor();
    await page.locator('#pricing-model-name').fill('dashboard-e2e-price-model');
    await page.locator('#pricing-add').click();
    const priceRow = page.locator('.price-row').first();
    assert.equal(await priceRow.locator('[data-price-field="name"]').inputValue(), 'dashboard-e2e-price-model');
    await priceRow.locator('[data-price-field="input"]').fill('1.25');
    await priceRow.locator('[data-price-field="output"]').fill('2.5');
    await priceRow.locator('[data-price-field="cache_read"]').fill('0.1');
    await priceRow.locator('[data-price-field="cache_creation"]').fill('0.2');
    await priceRow.locator('.price-advanced summary').click();
    await priceRow.locator('[data-price-field="cache_creation_5m"]').fill('0');
    assert.equal(await priceRow.locator('[data-price-field="cache_creation_1h"]').inputValue(), '');
    await priceRow.locator('[data-price-field="accounting_mode"]').selectOption('input_excludes_cache');
    await page.locator('#pricing-save').click();
    await page.locator('#pricing-dialog[open]').waitFor({ state: 'detached' });
    await page.locator('#usage-pricing').click();
    await page.locator('.price-row').waitFor();
    const savedPrice = page.locator('.price-row').first();
    assert.equal(await savedPrice.locator('[data-price-field="name"]').inputValue(), 'dashboard-e2e-price-model');
    assert.equal(await savedPrice.locator('[data-price-field="input"]').inputValue(), '1.25');
    assert.equal(await savedPrice.locator('[data-price-field="accounting_mode"]').inputValue(), 'input_excludes_cache');
    await savedPrice.locator('.price-advanced summary').click();
    assert.equal(await savedPrice.locator('[data-price-field="cache_creation_5m"]').inputValue(), '0');
    assert.equal(await savedPrice.locator('[data-price-field="cache_creation_1h"]').inputValue(), '');
    const syncPath = '**/model-router/usage/prices/sync';
    await page.route(syncPath, route => route.abort());
    const syncRequest = page.waitForRequest(request => request.url().endsWith('/usage/prices/sync'));
    await page.locator('#pricing-sync').click();
    const syncModels = (await syncRequest).postDataJSON().models;
    assert.ok(syncModels.every(model => typeof model === 'string'));
    assert.ok(syncModels.includes(modelA) && syncModels.includes('dashboard-e2e-price-model'));
    assert.equal(new Set(syncModels).size, syncModels.length);
    await page.unroute(syncPath);
    await page.locator('#pricing-cancel').click();

    await page.locator('#usage-reset').click();
    await page.locator('#reset-dialog[open]').waitFor();
    await page.locator('#reset-confirmation').fill('reset');
    assert.equal(await page.locator('#reset-confirm').isEnabled(), true);
    await page.locator('#reset-confirm').click();
    await page.locator('#reset-dialog[open]').waitFor({ state: 'detached' });
    await waitForUsageReady(page);

    await page.setViewportSize({ width: 1440, height: 900 });
    await page.getByRole('tab', { name: 'Configuration' }).click();
    assert.equal(await page.locator('#configuration-panel').isVisible(), true);
    await page.getByRole('tab', { name: 'Usage tracking' }).click();
    assert.equal(await page.locator('#usage-panel').isVisible(), true);
    const saveGrouping = page.waitForResponse((response) =>
      response.url().endsWith('/usage/preferences') && response.request().method() === 'PUT' && response.ok() &&
      response.request().postDataJSON().group_dimension === 'provider_model'
    );
    await page.locator('#group-dimension').selectOption('provider_model');
    await saveGrouping;
    await page.reload({ waitUntil: 'domcontentloaded' });
    await page.locator('#workspace').waitFor({ state: 'visible' });
    await page.getByRole('tab', { name: 'Usage tracking' }).click();
    await waitForUsageReady(page);
    assert.equal(await page.locator('#group-dimension').inputValue(), 'provider_model');

    await page.getByRole('tab', { name: 'Configuration' }).click();
    await page.locator('#add-route').click();
    const child = page.locator('.route-card').last();
    await child.locator('input[data-field="alias"]').fill('browser-child');
    await child.locator('select[data-target-field="model"]').selectOption(JSON.stringify({ model: 'dashboard-e2e-model-a', provider: 'openai-compatible-east' }));
    const options = await child.locator('select[data-target-field="model"] option').allTextContents();
    assert.ok(options.includes('openai-compatible/east/shared'));
    assert.ok(options.includes('openai-compatible/west/shared'));
    await page.locator('#add-route').click();
    const parent = page.locator('.route-card').last();
    await parent.locator('input[data-field="alias"]').fill('browser-parent');
    await parent.locator('select[data-target-field="model"]').selectOption(JSON.stringify({ group: 'browser-child' }));
    const saveNested = page.waitForResponse(response => new URL(response.url()).pathname === configPath &&
      response.request().method() === 'PATCH' && response.ok());
    await page.locator('#save').click();
    await saveNested;
    await page.reload({ waitUntil: 'domcontentloaded' });
    await page.locator('#workspace').waitFor({ state: 'visible' });
    const savedParent = page.locator('.route-card').last();
    await savedParent.locator('summary').click();
    assert.equal(await savedParent.locator('select[data-target-field="model"]').inputValue(), JSON.stringify({ group: 'browser-child' }));

    const base = new URL(dashboardUrl).origin;
    const headers = { Authorization: 'Bearer local-test-key' };
    await page.getByRole('tab', { name: 'Routing activity' }).click();
    const held = page.request.post(base + '/v1/chat/completions', {
      headers, data: { model: 'browser-parent', messages: [{ role: 'user', content: 'dashboard fixture hold' }] },
    });
    const row = page.locator('#activity-list').getByRole('button', { name: /browser-parent/ });
    await row.click();
    await page.locator('#activity-outcome').getByText('In progress', { exact: true }).waitFor();
    await page.locator('#activity-timeline').getByText(/browser-parent → browser-child/).first().waitFor();
    assert.equal((await held).status(), 200);
    await page.locator('#activity-outcome').getByText('Succeeded', { exact: true }).waitFor();
    await page.getByRole('button', { name: 'History', exact: true }).click();
    await row.waitFor();
    assert.equal(await row.getAttribute('aria-current'), 'true');
    await page.locator('#activity-usage-records').getByText(/Attempt 1 · 110 tokens/).waitFor();
    if (process.env.MODEL_ROUTER_SCREENSHOT_DIR) {
      for (const width of [1440, 800, 390]) {
        await page.setViewportSize({ width, height: 900 });
        await page.screenshot({ path: `${process.env.MODEL_ROUTER_SCREENSHOT_DIR}/routing-activity-${width}.png` });
      }
    }
    assert.deepEqual(pageErrors, [], 'dashboard should not raise browser runtime errors');
    assert.deepEqual(failedApiResponses, [], 'dashboard management requests should succeed');
  } finally {
    await browser.close();
  }
});

test('route catalog overrides round-trip independently through CPA', { timeout: 90_000 }, async () => {
  const { dashboardUrl, managementKey, executablePath } = dashboardEnvironment();
  const base = new URL(dashboardUrl).origin;
  const configUrl = base + configPath;
  const management = { Authorization: 'Bearer ' + managementKey };
  const auth = { Authorization: 'Bearer local-test-key' };
  const alias = 'browser-claude-catalog-route';
  const browser = await chromium.launch({ executablePath, headless: true, args: ['--no-sandbox', '--disable-setuid-sandbox'] });
  try {
    const page = await browser.newPage();
    page.setDefaultTimeout(8_000);
    const original = await page.request.get(configUrl, { headers: management });
    assert.ok(original.ok());
    const other = await original.json();
    const route = { alias, targets: [
      { provider: 'openai-compatible-east', model: 'broken' },
      { provider: 'openai-compatible-west', model: 'dashboard-e2e-model-b' },
    ] };
    const seeded = await page.request.patch(configUrl, {
      headers: { ...management, 'If-Match': original.headers().etag },
      data: { enabled: true, routes: [...(other.routes || []), route] },
    });
    assert.ok(seeded.ok());
    await page.goto(dashboardUrl);
    await page.locator('#management-key').fill(managementKey);
    await page.locator('#connect').click();
    const card = page.locator('.route-card').filter({ has: page.locator('.route-summary-alias', { hasText: alias }) });
    const window = card.getByRole('textbox', { name: 'Context window (tokens)' });
    const efforts = ['low', 'medium', 'high'];
    const boxes = efforts.map(effort => card.getByRole('checkbox', { name: new RegExp(`^${effort}$`, 'i') }));
    const readCatalog = async () => {
      const response = await page.request.get(base + '/v1/models?client_version=0.156.0', { headers: auth });
      assert.ok(response.ok());
      return (await response.json()).models;
    };
    const waitEntry = async (matches) => {
      for (let attempt = 0; attempt < 80; attempt++) {
        const entry = (await readCatalog()).find(model => model.slug === alias);
        if (entry && matches(entry)) return entry;
        await new Promise(resolve => setTimeout(resolve, 100));
      }
      assert.fail('Codex catalog did not reflect the saved route');
    };
    const openEditor = async () => {
      await page.locator('#model-status[data-tone="ready"]').waitFor();
      await card.locator('summary').click();
    };
    await openEditor();
    assert.equal(await window.inputValue(), '');
    assert.equal(await card.locator('[data-catalog-effort="max"], [data-catalog-effort="ultra"]').count(), 0);
    for (const box of boxes) assert.equal(await box.isChecked(), false);
    const baseline = await waitEntry(() => true);
    const unrelated = (await readCatalog()).find(model => model.slug === 'west/dashboard-e2e-model-b');
    assert.equal(unrelated.context_window, 128000);
    const saveAndReload = async (context, levels) => {
      assert.equal(await page.locator('#save-state').getAttribute('data-dirty'), 'true');
      const saved = page.waitForResponse(response => response.url() === configUrl && response.request().method() === 'PATCH');
      await page.locator('#save').click();
      assert.equal((await saved).status(), 200);
      await page.waitForFunction(() => document.querySelector('#save-state').textContent === 'Saved in CPA');
      const config = await page.request.get(configUrl, { headers: management });
      assert.ok(config.ok());
      const stored = (await config.json()).routes.find(row => row.alias === alias);
      assert.equal(stored.context_window, context);
      assert.deepEqual(stored.supported_reasoning_levels, levels);
      assert.deepEqual(stored.targets.map(({ model, provider }) => ({ model, provider })), route.targets);
      await page.reload({ waitUntil: 'domcontentloaded' });
      await openEditor();
      assert.equal(await window.inputValue(), context === undefined ? '' : String(context));
      for (const [index, box] of boxes.entries()) assert.equal(await box.isChecked(), levels?.includes(efforts[index]) ?? false);
      const entry = await waitEntry(model => model.context_window === (context ?? baseline.context_window) &&
        isDeepStrictEqual(model.supported_reasoning_levels.map(level => level.effort), levels ?? baseline.supported_reasoning_levels.map(level => level.effort)));
      if (levels) assert.ok(levels.includes(entry.default_reasoning_level));
      assert.deepEqual((await readCatalog()).find(model => model.slug === unrelated.slug), unrelated);
      return entry;
    };
    const [low, medium, high] = boxes;
    await window.fill('1000000');
    await medium.check();
    await high.check();
    await saveAndReload(1000000, ['medium', 'high']);
    await window.fill('321000');
    await saveAndReload(321000, ['medium', 'high']);
    await high.uncheck();
    await low.check();
    await saveAndReload(321000, ['low', 'medium']);
    await window.fill('');
    await saveAndReload(undefined, ['low', 'medium']);
    await window.fill('321000');
    await saveAndReload(321000, ['low', 'medium']);
    await low.uncheck();
    await medium.uncheck();
    await saveAndReload(321000, undefined);
    await window.fill('');
    assert.deepEqual(await saveAndReload(undefined, undefined), baseline);
  } finally {
    await browser.close();
  }
});

test('reasoning checkbox roundtrips preserve configured order and catalog defaults', { timeout: 90_000 }, async () => {
  const { dashboardUrl, managementKey, executablePath } = dashboardEnvironment();
  const base = new URL(dashboardUrl).origin;
  const configUrl = base + configPath;
  const management = { Authorization: 'Bearer ' + managementKey };
  const browser = await chromium.launch({ executablePath, headless: true, args: ['--no-sandbox', '--disable-setuid-sandbox'] });
  try {
    const page = await browser.newPage();
    page.setDefaultTimeout(8_000);
    const original = await page.request.get(configUrl, { headers: management });
    assert.equal(original.status(), 200);
    const existing = await original.json();
    const cases = [['high', 'low'], ['high', 'minimal'], ['low', 'high']].map((levels, index) => ({
      alias: 'claude-checkbox-order-' + index,
      context_window: 321000,
      supported_reasoning_levels: levels,
      targets: [{ provider: 'openai-compatible-west', model: 'dashboard-e2e-model-b' }],
    }));
    const seeded = await page.request.patch(configUrl, {
      headers: { ...management, 'If-Match': original.headers().etag },
      data: { enabled: true, routes: [...existing.routes, ...cases] },
    });
    assert.equal(seeded.status(), 200);
    const readEntry = async (route, window) => {
      for (let attempt = 0; attempt < 80; attempt++) {
        const response = await page.request.get(base + '/v1/models?client_version=0.156.0', { headers: { Authorization: 'Bearer local-test-key' } });
        assert.equal(response.status(), 200);
        const entry = (await response.json()).models.find(model => model.slug === route.alias);
        if (entry?.context_window === window && isDeepStrictEqual(entry.supported_reasoning_levels.map(level => level.effort), route.supported_reasoning_levels)) return entry;
        await new Promise(resolve => setTimeout(resolve, 50));
      }
      assert.fail('catalog must retain the configured order');
    };
    await page.goto(dashboardUrl);
    await page.locator('#management-key').fill(managementKey);
    await page.locator('#connect').click();
    for (const route of cases) {
      await page.locator('#model-status[data-tone="ready"]').waitFor();
      const card = page.locator('.route-card').filter({ has: page.locator('.route-summary-alias', { hasText: route.alias }) });
      await card.locator('summary').click();
      const baseline = await readEntry(route, 321000);
      const medium = card.locator('[data-catalog-effort="medium"]');
      const high = card.locator('[data-catalog-effort="high"]');
      await medium.check();
      await medium.uncheck();
      assert.equal(await page.locator('#save-state').getAttribute('data-dirty'), 'false');
      await high.uncheck();
      await high.check();
      assert.equal(await page.locator('#save-state').getAttribute('data-dirty'), 'false');
      const beforeSave = await page.request.get(configUrl, { headers: management });
      assert.deepEqual((await beforeSave.json()).routes.find(row => row.alias === route.alias).supported_reasoning_levels, route.supported_reasoning_levels);
      // Save a separate catalog edit to exercise serialization, not just dirty detection.
      await card.locator('[data-field="context_window"]').fill('322000');
      const saved = page.waitForResponse(response => response.url() === configUrl && response.request().method() === 'PATCH');
      await page.locator('#save').click();
      assert.equal((await saved).status(), 200);
      await page.waitForFunction(() => document.querySelector('#save-state').textContent === 'Saved in CPA');
      const config = await page.request.get(configUrl, { headers: management });
      const stored = (await config.json()).routes.find(row => row.alias === route.alias);
      assert.deepEqual(stored.supported_reasoning_levels, route.supported_reasoning_levels);
      assert.equal(stored.catalogEffortOrder, undefined, 'draft ordering metadata must never be persisted');
      assert.equal((await readEntry(route, 322000)).default_reasoning_level, baseline.default_reasoning_level);
      await page.reload({ waitUntil: 'domcontentloaded' });
    }
  } finally {
    await browser.close();
  }
});

test('Save completion preserves newer reasoning edits independently per route', { timeout: 90_000 }, async () => {
  const { dashboardUrl, managementKey, executablePath } = dashboardEnvironment();
  const base = new URL(dashboardUrl).origin;
  const configUrl = base + configPath;
  const management = { Authorization: 'Bearer ' + managementKey };
  const browser = await chromium.launch({ executablePath, headless: true, args: ['--no-sandbox', '--disable-setuid-sandbox'] });
  try {
    const page = await browser.newPage();
    page.setDefaultTimeout(8_000);
    const aliases = ['claude-save-order-edited', 'claude-save-order-untouched'];
    const getConfig = async () => {
      const response = await page.request.get(configUrl, { headers: management });
      assert.equal(response.status(), 200);
      return response;
    };
    const initial = await getConfig();
    const original = await initial.json();
    const seeded = await page.request.patch(configUrl, {
      headers: { ...management, 'If-Match': initial.headers().etag },
      data: { enabled: true, routes: [...original.routes, ...aliases.map(alias => ({
        alias, context_window: 321000, supported_reasoning_levels: ['high', 'minimal'],
        targets: [{ provider: 'openai-compatible-west', model: 'dashboard-e2e-model-b' }],
      }))] },
    });
    assert.equal(seeded.status(), 200);
    const stored = async alias => (await (await getConfig()).json()).routes.find(route => route.alias === alias);
    const draft = alias => page.evaluate(alias => {
      const route = state.routes.find(route => route.alias === alias);
      return { levels: route.supported_reasoning_levels, history: route.catalogEffortOrder ?? null, dirty: state.dirty };
    }, alias);
    const catalog = async (alias, window, levels) => {
      for (let attempt = 0; attempt < 80; attempt++) {
        const response = await page.request.get(base + '/v1/models?client_version=0.156.0', { headers: { Authorization: 'Bearer local-test-key' } });
        assert.equal(response.status(), 200);
        const entry = (await response.json()).models.find(model => model.slug === alias);
        if (entry?.context_window === window && isDeepStrictEqual(entry.supported_reasoning_levels.map(level => level.effort), levels)) return entry;
        await new Promise(resolve => setTimeout(resolve, 50));
      }
      assert.fail('saved catalog did not converge');
    };
    const holdSave = async fail => {
      let release;
      const gate = new Promise(resolve => { release = resolve; });
      const request = page.waitForRequest(request => request.url() === configUrl && request.method() === 'PATCH');
      const handler = async route => {
        if (route.request().method() !== 'PATCH') return route.continue();
        await gate;
        if (fail) return route.fulfill({ status: 503, contentType: 'application/json', body: '{"error":"fixture_save_failure"}' });
        return route.continue();
      };
      await page.route(configUrl, handler);
      return { release, request, cleanup: () => page.unroute(configUrl, handler) };
    };
    const finishSave = async held => {
      const response = page.waitForResponse(response => response.url() === configUrl && response.request().method() === 'PATCH');
      held.release();
      const status = (await response).status();
      await page.waitForFunction(() => !state.busy);
      await held.cleanup();
      return status;
    };
    await page.goto(dashboardUrl);
    await page.locator('#management-key').fill(managementKey);
    await page.locator('#connect').click();
    await page.locator('#model-status[data-tone="ready"]').waitFor();
    const cards = aliases.map(alias => page.locator('.route-card').filter({ has: page.locator('.route-summary-alias', { hasText: alias }) }));
    for (const card of cards) {
      await card.locator('summary').click();
      await card.locator('[data-catalog-effort="medium"]').check();
      await card.locator('[data-catalog-effort="medium"]').uncheck();
    }
    const [edited, untouched] = aliases;
    const high = cards[0].locator('[data-catalog-effort="high"]');
    const window = cards[0].locator('[data-field="context_window"]');
    const patches = [];
    page.on('request', request => { if (request.url() === configUrl && request.method() === 'PATCH') patches.push(request.postDataJSON()); });
    await window.fill('322000');
    let held = await holdSave(false);
    await page.locator('#save').click();
    assert.deepEqual((await held.request).postDataJSON().routes.find(route => route.alias === edited).supported_reasoning_levels, ['high', 'minimal']);
    assert.equal(await high.isEnabled(), true);
    await high.uncheck();
    assert.deepEqual((await stored(edited)).supported_reasoning_levels, ['high', 'minimal']);
    assert.equal(await finishSave(held), 200);
    assert.deepEqual((await draft(edited)).levels, ['minimal']);
    assert.notEqual((await draft(edited)).history, null, 'newer edits retain their history');
    assert.equal((await draft(untouched)).history, null, 'untouched route completes cleanup independently');
    await high.check();
    assert.deepEqual((await draft(edited)).levels, ['high', 'minimal']);
    assert.equal((await draft(edited)).dirty, false);
    assert.equal(patches.length, 1, 'restoring the checkbox does not write again');
    assert.equal((await catalog(edited, 322000, ['high', 'minimal'])).default_reasoning_level, 'high');

    // A genuine later edit remains dirty and is persisted only by a second explicit Save.
    await window.fill('323000');
    held = await holdSave(false);
    await page.locator('#save').click();
    await held.request;
    await high.uncheck();
    assert.equal(await finishSave(held), 200);
    assert.deepEqual((await stored(edited)).supported_reasoning_levels, ['high', 'minimal']);
    assert.equal((await draft(edited)).dirty, true);
    const saved = page.waitForResponse(response => response.url() === configUrl && response.request().method() === 'PATCH');
    await page.locator('#save').click();
    assert.equal((await saved).status(), 200);
    await page.waitForFunction(() => !state.busy);
    assert.deepEqual((await stored(edited)).supported_reasoning_levels, ['minimal']);
    assert.equal((await catalog(edited, 323000, ['minimal'])).default_reasoning_level, 'minimal');
    assert.equal((await draft(edited)).history, null);

    // A failed write must retain the post-submit draft and its ordering history.
    const otherHigh = cards[1].locator('[data-catalog-effort="high"]');
    const otherWindow = cards[1].locator('[data-field="context_window"]');
    await otherWindow.fill('322000');
    held = await holdSave(true);
    await page.locator('#save').click();
    await held.request;
    await otherHigh.uncheck();
    assert.equal(await finishSave(held), 503);
    assert.deepEqual((await draft(untouched)).levels, ['minimal']);
    assert.notEqual((await draft(untouched)).history, null);
    assert.equal((await draft(untouched)).dirty, true);
    assert.deepEqual((await stored(untouched)).supported_reasoning_levels, ['high', 'minimal']);
    assert.equal((await stored(untouched)).context_window, 321000);
    await otherHigh.check();
    await otherWindow.fill('321000');
    assert.deepEqual((await draft(untouched)).levels, ['high', 'minimal']);
    assert.equal((await draft(untouched)).dirty, false);
    assert.equal((await catalog(untouched, 321000, ['high', 'minimal'])).default_reasoning_level, 'high');
  } finally {
    await browser.close();
  }
});

test('legacy config converts once and a stale dashboard cannot overwrite a concurrent edit', async () => {
  const { dashboardUrl, managementKey, executablePath } = dashboardEnvironment();
  const url = new URL(dashboardUrl);
  assert.equal(url.pathname, '/v0/resource/plugins/model-router/config');
  const configUrl = url.origin + configPath;
  const headers = { Authorization: 'Bearer ' + managementKey };
  const browser = await chromium.launch({ executablePath, headless: true, args: ['--no-sandbox', '--disable-setuid-sandbox'] });
  try {
    const page = await browser.newPage();
    const preserved = { store: { source: 'fixture' }, fallback: { no_fallback_on_status: [429] }, retention_days: 30 };
    const alias = 'legacy-router-example';
    const legacy = { ...preserved, enabled: true, 'model-routes': [{ alias, models: ['east/shared'] }] };
    const initial = await page.request.get(configUrl, { headers });
    assert.equal(initial.status(), 200);
    const seed = await page.request.put(configUrl, {
      headers: { ...headers, 'If-Match': initial.headers().etag }, data: legacy,
    });
    assert.equal(seed.status(), 200);
    const events = configurationEvents(page);
    const requests = [];
    page.on('request', request => {
      if (isManagement(request.url())) requests.push(request);
    });
    await page.goto(dashboardUrl);
    await page.locator('#management-key').fill(managementKey);
    await page.locator('#connect').click();
    await page.locator('#model-status[data-tone="ready"]').waitFor();
    assert.deepEqual(await routeAliases(page), [alias]);
    assert.ok(requests.every(request => request.method() === 'GET'));

    const priority = page.locator('#plugin-priority');
    async function save(value, method, etag, expectedStatus = 200) {
      await priority.fill(String(value));
      const start = requests.length;
      const write = page.waitForResponse(response => response.url() === configUrl && response.request().method() === method);
      await page.locator('#save').click();
      const result = await write;
      assert.equal(result.status(), expectedStatus);
      await page.waitForFunction(text => document.querySelector('#save-state').textContent === text,
        expectedStatus === 200 ? 'Saved in CPA' : 'Save failed');
      const sent = requests.slice(start);
      assert.deepEqual(sent.map(request => [request.method(), new URL(request.url()).pathname]),
        [['POST', validatePath], [method, configPath]]);
      assert.ok(sent[1].headers()['if-match'] === etag && Boolean(etag));
      const body = sent[1].postDataJSON();
      assert.deepEqual(sent[0].postDataJSON(), { enabled: body.enabled, routes: body.routes });
      assert.equal(body.priority, value);
      assert.equal(body.routes[0].alias, alias);
      if (method === 'PATCH') assert.deepEqual(Object.keys(body).sort(), ['enabled', 'priority', 'routes']);
      return result.headers().etag;
    }

    const convertedTag = await save(10, 'PUT', seed.headers().etag);
    const nextTag = await save(11, 'PATCH', convertedTag);
    const current = await (await page.request.get(configUrl, { headers })).json();
    assert.equal(Object.hasOwn(current, 'model-routes'), false);
    assert.equal(current.routes[0].alias, alias);
    for (const [key, value] of Object.entries(preserved)) assert.deepEqual(current[key], value);

    const competing = await page.request.patch(configUrl, {
      headers: { ...headers, 'If-Match': nextTag }, data: { retention_days: 31 },
    });
    assert.equal(competing.status(), 200);
    await save(12, 'PATCH', nextTag, 412);
    assert.match(await page.locator('#toast').innerText(), /reload.*reapply/);
    assert.equal(await priority.inputValue(), '12');
    assert.equal(await page.locator('#save-state').getAttribute('data-dirty'), 'true');
    assert.deepEqual(await (await page.request.get(configUrl, { headers })).json(), { ...current, retention_days: 31 });

    page.once('dialog', dialog => dialog.accept());
    await page.locator('#reload').click();
    await page.waitForFunction(() => document.querySelector('#save-state').dataset.dirty === 'false');
    assert.equal(await priority.inputValue(), '11');
    await save(12, 'PATCH', competing.headers().etag);
    const saved = await (await page.request.get(configUrl, { headers })).json();
    assert.deepEqual(saved, { ...current, priority: 12, retention_days: 31 });
    const overviewResponse = await page.request.get(url.origin + '/v0/management/plugins/model-router/usage/overview', { headers });
    assert.equal(overviewResponse.status(), 200);
    const overview = await overviewResponse.json();
    assert.equal(Date.parse(overview.generated_at) - Date.parse(overview.retained_since), 30 * 24 * 60 * 60 * 1000,
      'the live Go handler enforces 30 days while CPA preserves the legacy YAML value of 31');
    assert.ok(requests.every(request => !new URL(request.url()).pathname.endsWith('/api-keys')));
    const writes = events.filter(event => event.phase === 'save' && event.outcome !== 'start');
    assert.deepEqual(writes.map(event => [event.level, event.status, event.outcome]), [
      ['info', 200, 'success'], ['info', 200, 'success'], ['warning', 412, 'conflict'], ['info', 200, 'success'],
    ]);
    for (const write of writes) {
      const operation = events.filter(event => event.operation_id === write.operation_id);
      assert.deepEqual(operation.map(event => [event.phase, event.outcome]), [
        ['validate', 'start'], ['validate', 'success'], ['save', 'start'], ['save', write.outcome],
      ]);
      assert.equal(write.path, configPath);
      assert.equal(write.route_count, 1);
      assert.ok(write.elapsed_ms >= 0 && write.version_available);
    }
    for (const value of [managementKey, alias, convertedTag.slice(1, -1), 'Authorization', 'If-Match']) {
      assert.ok(!JSON.stringify(events).includes(value), 'configuration diagnostics leaked a private value');
    }

    // Exercise the dashboard behind a proxy that strips the real host's ETag.
    await priority.fill('13');
    await page.route(configUrl, async route => {
      const response = await route.fetch();
      const forwarded = response.headers();
      delete forwarded.etag;
      await route.fulfill({ response, headers: forwarded });
    }, { times: 1 });
    const beforeReload = requests.length;
    page.once('dialog', dialog => dialog.accept());
    await page.locator('#reload').click();
    await page.locator('#toast').filter({ hasText: 'usable configuration version' }).waitFor();
    assert.ok(events.some(event => event.level === 'error' && event.phase === 'load' && event.outcome === 'missing_version'));
    assert.equal(await priority.inputValue(), '13');
    await page.locator('#save').click();
    await page.locator('#toast').filter({ hasText: 'before saving.' }).waitFor();
    assert.ok(requests.slice(beforeReload).every(request => request.method() === 'GET'));
  } finally {
    await browser.close();
  }
});

const fixturePrefix = '/fixture-panel';
const reservedFixturePrefix = '/setup';
const fixtureBridge = fixturePrefix + '/api/v2/cpamp';
const discoveryPath = '/v8/management/plugins';
const scopePath = '/v8/management/plugin-routes/model-router';
const pluginPath = '/plugins/model-router';
const managerKey = 'synthetic-manager-for-embedded-frame';
const headerFailures = ['missing_plugin_generation','invalid_plugin_generation','invalid_plugin_sha256'];
const headerGuidance = /check that CPAMP forwards the Model Router registration headers, then reload/i;
const bridgeAllowed = [
  [configPath, ['GET', 'PATCH', 'PUT']], [discoveryPath, ['GET']],
  ...Object.entries({catalog:['GET'], validate:['POST'], activity:['GET'], 'activity/detail':['GET'], 'route-order':['GET','PUT'],
    'usage/status':['GET'], 'usage/recover':['POST'], 'usage/preferences':['GET','PUT'], 'usage/dashboard':['GET'], 'usage/groups':['GET'], 'usage/prices':['GET','PUT']})
    .map(([suffix, methods]) => [scopePath + pluginPath + '/' + suffix, methods]),
];

// The fixture is not CPAMP: it serves the real local dashboard, checks synthetic Manager auth,
// and forwards only enumerated requests with a different, loopback-only CPA credential.
async function bridgeHost(t,{dashboardUrl, cpaOrigin, dashboardPath, managementKey}) {
  assert.ok(managementKey !== managerKey, 'the fixture and CPA must use different credentials');
  const records = [];
  const options = {};
  let origin = '', errors = 0, unexpected = 0, redirectTargetHits = 0, managementAttempts = 0;
  const html = await fetch(dashboardUrl, {redirect:'error',signal:t.signal});
  assert.equal(html.status,200);
  const dashboard = await html.text();
  const server = createServer((req,res) => serve(req,res).catch(() => {
    errors++;res.writeHead(500);res.end('fixture could not complete the request');
  }));
  async function serve(req,res) {
    const url = new URL(req.url,origin);
    if (url.origin !== origin || req.headers.host !== new URL(origin).host) { unexpected++;res.writeHead(404).end();return; }
    const path = url.pathname;
    if (path === '/favicon.ico') { res.writeHead(204).end();return; }
    const parentPath = options.mode==='reserved-prefix'?reservedFixturePrefix:fixturePrefix;
    if (req.method === 'GET' && path === parentPath + '/console') {
      const marker = {state:'verified_effective', revision:3, verifiedEffectiveControlBasePath:fixturePrefix};
      if (options.mode === 'partial-prefix') marker.verifiedEffectiveControlBasePath = '/fixture';
      if (options.mode === 'reserved-prefix') marker.verifiedEffectiveControlBasePath = reservedFixturePrefix;
      if (options.mode === 'bad-revision') marker.revision = 0;
      if (options.mode === 'nonverified') marker.state = 'unverified';
      const text = options.mode === 'invalid-json' ? '{' : JSON.stringify(marker);
      const noMarker = ['absent','cross'].includes(options.mode);
      res.writeHead(200,{'Content-Type':'text/html','Referrer-Policy':'no-referrer','Cache-Control':'no-store'});
      res.end('<!doctype html><meta name="referrer" content="no-referrer">' +
        (noMarker ? '' : '<script id="cpamp-routing-context" type="application/json">' + text + '</script>') +
        (options.edge ? '<meta name="cpamp-edge-auth-same-origin-cookies" content="true">' : '') +
        '<iframe name="dashboard" referrerpolicy="no-referrer" ' +
        (options.mode === 'opaque' ? 'sandbox="allow-scripts" ' : '') +
        'src="' + (options.mode === 'cross' ? dashboardUrl : dashboardPath) + '"></iframe>');
      return;
    }
    if (req.method === 'GET' && path === dashboardPath) {
      res.writeHead(200,{'Content-Type':'text/html','Referrer-Policy':'no-referrer','Cache-Control':'no-store'}).end(dashboard);return;
    }
    if (path === '/fixture-redirect-result') { redirectTargetHits++;res.writeHead(404).end();return; }
    managementAttempts++;
    const logical = path.startsWith(fixtureBridge + '/') ? path.slice(fixtureBridge.length) : '';
    const fault = options.reply?.path===logical && options.reply?.method===req.method ? options.reply : null;
    // Price sync may call a provider; permit only a locally synthesized response, never a forward.
    const stubbedPriceSync = fault && req.method==='POST' && logical===scopePath+pluginPath+'/usage/prices/sync';
    const allowedPath = bridgeAllowed.find(([path,methods])=>path===logical && methods.includes(req.method))?.[0];
    if (!allowedPath && !stubbedPriceSync) { unexpected++;res.writeHead(404).end();return; }
    const scoped = logical.startsWith(scopePath + '/');
    const row = {path:logical, method:req.method, authorized:req.headers.authorization === 'Bearer '+managerKey,
      cookie:Boolean(req.headers.cookie), generation:Boolean(req.headers['x-cpa-plugin-generation']),
      digest:Boolean(req.headers['x-cpa-plugin-sha256']), matched:/^"[a-f0-9]{64}"$/.test(req.headers['if-match'] || ''),
      rawQuery:url.search === '?view=history&probe=needle%2Fliteral+value', sameOrigin:req.headers.origin===origin,
      noReferrer:!req.headers.referer, originReferrer:req.headers.referer===origin+'/'};
    records.push(row);
    // CPAMP RC1 rejects an opaque Origin before a request can reach CPA.
    if (req.headers.origin==='null') {
      row.status=403;res.writeHead(403).end('cross-site admin request rejected\n');return;
    }
    if (!row.authorized) { row.status=401;res.writeHead(401,{'Content-Type':'application/json'}).end('{"error":"unauthorized"}');return; }
    if (options.redirect === logical) { row.status=302;res.writeHead(302,{Location:'/fixture-redirect-result'}).end();return; }
    if (fault) {
      if (fault.once) delete options.reply;
      if (fault.gate) {fault.gate.started();await fault.gate.held;}
      row.status=fault.status;row.cause=fault.code;
      res.writeHead(fault.status,{'Content-Type':'application/json'}).end(JSON.stringify({error:fault.code}));return;
    }
    if (logical===discoveryPath && options.gate){const gate=options.gate;delete options.gate;gate.started();await gate.held;}
    const headers = {Authorization:'Bearer '+managementKey, Accept:'application/json'};
    for (const name of ['content-type','if-match',...(scoped?['x-cpa-plugin-generation','x-cpa-plugin-sha256']:[])]) {
      if (typeof req.headers[name] === 'string') headers[name]=req.headers[name];
    }
    const parts=[];for await(const part of req)parts.push(part);
    // Only the query comes from the request. Never resolve it or a request path against CPA.
    const target=new URL(cpaOrigin);
    target.pathname=allowedPath;
    target.search=url.search;
    const reply=await fetch(target,{method:req.method,headers,redirect:'error',
      body:parts.length?Buffer.concat(parts):undefined,signal:AbortSignal.timeout(10000)});
    row.status=reply.status;
    const output={'Content-Type':'application/json','Cache-Control':'no-store'};
    for (const name of ['etag','x-cpa-version']) {
      if (reply.headers.has(name) && !(name==='etag' && options.stripVersion)) output[name]=reply.headers.get(name);
    }
    let body=await reply.text();
    if (reply.status===409) {
      const cause=JSON.parse(body).error;
      row.cause=['plugin_generation_mismatch','plugin_artifact_mismatch','revision_conflict'].includes(cause)?cause:'other';
      if (options.failRediscovery && logical===scopePath+pluginPath+'/catalog' && cause==='plugin_generation_mismatch') {
        delete options.failRediscovery;
        options.reply={path:discoveryPath,method:'GET',status:404,code:'unavailable'};
      }
    }
    if (logical===discoveryPath && reply.ok) {
      const list=JSON.parse(body), [router]=list.plugins.filter(p=>p.id==='model-router');
      row.pairs=router?.management_routes?.length;
      if (options.project?.length) {
        const mode=options.project.shift();
        if (mode==='generation') router.runtime_generation++;
        if (mode==='digest') router.artifact_sha256=(router.artifact_sha256?.startsWith('0')?'1':'0').repeat(64);
        if (mode==='missing-route') router.management_routes=router.management_routes.filter(r=>r.path!=='/v0/management'+pluginPath+'/catalog');
        body=JSON.stringify(list);
      }
    }
    const hold=options.holdCPAReply;
    if (hold?.path===logical && hold.method===req.method) {
      delete options.holdCPAReply;hold.gate.started();await hold.gate.held;
    }
    res.writeHead(reply.status,output).end(body);
  }
  server.listen(0,'127.0.0.1');await once(server,'listening');
  origin='http://127.0.0.1:'+server.address().port;
  // Register teardown before the caller launches Chromium, which can itself fail.
  t.after(async()=>{
    const stopped=once(server,'close');server.close();server.closeAllConnections();await stopped;
    assert.equal(errors,0,'fixture transport failed');assert.equal(unexpected,0,'unapproved request reached fixture');
    assert.equal(redirectTargetHits,0,'the browser followed a management redirect');
  });
  return {origin,records,options,attempts:()=>managementAttempts};
}

function bridgeEvents(page) {
  const events=[];
  page.on('console',message=>{
    const match=/^model_router\.(bridge|config) (.*)$/.exec(message.text());
    if (match) {
      try {events.push({...JSON.parse(match[2]),family:match[1],level:message.type()});}
      catch {events.push({malformed:true});}
    }
  });
  return events;
}

// Simulate the CPAMP v1 parent API using real CPA registration and browser requests.
async function installPortal(context,host,env,{staleGeneration,holdRefresh,...overrides}){
  const reply=await fetch(env.cpaOrigin+discoveryPath,{headers:{Authorization:'Bearer '+env.managementKey},redirect:'error'});
  assert.equal(reply.status,200);
  const router=(await reply.json()).plugins.find(p=>p.id==='model-router');
  const live={version:1,mode:'full-web',pluginId:'model-router',bridgeRevision:1,
    capabilities:['config','plugin-routes','host-request'],managementBase:fixtureBridge+'/v8/management',
    pluginConfigUrl:fixtureBridge+configPath,pluginRouteBase:fixtureBridge+scopePath,
    runtimeGeneration:router.runtime_generation+(staleGeneration?1:0),artifactSha256:router.artifact_sha256,
    managementRoutes:router.management_routes,...overrides};
  await context.addInitScript(({origin,live,key,generation,holdRefresh})=>{
    if(self!==top||location.origin!==origin)return;
    const getBridgeContext=caller=>caller===frames.dashboard&&!window.signedOut?Object.freeze({...live}):null;
    window.changeRegistration=()=>{
      live.managementRoutes=live.managementRoutes.filter(r=>!r.path.endsWith('/usage/preferences'));
      live.bridgeRevision++;
    };
    window.addEventListener('message',async({source,origin:sender,data})=>{
      if(sender!==origin||!getBridgeContext(source)||data?.type!=='cpamp:plugin-refresh-bridge'||data.version!==1||
         data.observedGeneration!==live.runtimeGeneration)return;
      const updated=live.runtimeGeneration!==generation;
      if(updated){live.runtimeGeneration=generation;live.bridgeRevision++;}
      const bridge=getBridgeContext(source);
      if(holdRefresh)await new Promise(resolve=>{window.releaseRefresh=resolve;});
      source.postMessage({type:'cpamp:plugin-refresh-bridge-result',version:1,requestId:data.requestId,
        status:updated?'updated':'unchanged',bridge},origin);
    });
    Object.defineProperty(window,'__CPAMP_PLUGIN_HOST__',{value:Object.freeze({
      version:1,getBridgeContext,
      async request(caller,{target,path,method,query,headers,body,signal}){
        if(!getBridgeContext(caller)||Object.keys(headers).some(k=>!['accept','content-type','if-match'].includes(k.toLowerCase()))){
          throw new Error('Unexpected caller or headers');
        }
        const sent=new Headers(headers);
        sent.set('Authorization','Bearer '+key);
        let url=live.pluginConfigUrl;
        if(target==='route'){
          if(!live.managementRoutes.some(r=>r.path===path&&r.method===method))throw new Error('Undeclared route');
          url=live.pluginRouteBase+path.slice('/v0/management'.length)+(query?'?'+query:'');
          sent.set('X-CPA-Plugin-Generation',String(live.runtimeGeneration));
          if(live.artifactSha256)sent.set('X-CPA-Plugin-SHA256',live.artifactSha256);
        }else if(target!=='config')throw new Error('Unknown target');
        const res=await fetch(url,{method,body,headers:sent,signal,credentials:'omit',redirect:'error',cache:'no-store'});
        return {ok:res.ok,status:res.status,etag:res.headers.get('etag'),headers:Object.fromEntries(res.headers),body:await res.text()};
      }
    })});
  },{origin:host.origin,live,key:managerKey,generation:router.runtime_generation,holdRefresh});
}

async function openBridge(browser,host,env,options={}) {
  const {dashboardUrl}=env;
  const context=await browser.newContext({serviceWorkers:'block'});
  if(options.portal)await installPortal(context,host,env,options.portal);
  const parentPath=options.mode==='reserved-prefix'?reservedFixturePrefix:fixturePrefix;
  const base=host.origin+parentPath+'/api/v2/cpamp';
  const state={rememberPassword:true,sessionMode:'manager_embedded',apiBase:base,sessionPanelBase:base,
    managementKey:managerKey,...options.session};
  const local={'cli-proxy-auth':JSON.stringify({state,version:0}),managementKey:'direct-cache-fixture'};
  const session={cpa_model_router_key:'direct-cache-fixture'};
  if(options.mode==='absent'){delete local.managementKey;delete session.cpa_model_router_key;}
  await context.addInitScript(({origin,local,session})=>{
    if (location.origin!==origin || self!==top) return;
    for(const [k,v] of Object.entries(local)) localStorage.setItem(k,v);
    for(const [k,v] of Object.entries(session)) sessionStorage.setItem(k,v);
  },{origin:host.origin,local,session});
  await context.addCookies([{name:'fixture_edge',value:'local',url:host.origin}]);
  const page=await context.newPage(), events=bridgeEvents(page);
  let blocked=0, unexpectedCPA=0;
  const cpaOrigin=new URL(dashboardUrl).origin;
  await context.route('**/*',route=>{
    const url=new URL(route.request().url());
    if(options.portal&&url.pathname.startsWith(fixtureBridge+'/')&&route.request().frame()!==page.mainFrame()){
      blocked++;return route.abort();
    }
    if (url.origin===host.origin || (options.mode==='cross' && url.href===dashboardUrl)) return route.continue();
    if(url.origin===cpaOrigin) unexpectedCPA++;else blocked++;
    return route.abort();
  });
  Object.assign(host.options,{mode:options.mode??'verified',edge:Boolean(options.edge)});
  await page.goto(host.origin+parentPath+'/console');
  const frame=page.frame({name:'dashboard'});
  assert.ok(frame,'dashboard frame must load');
  return {page,frame,events, activateRemembered:async()=>{
    state.rememberPassword=true;local['cli-proxy-auth']=JSON.stringify({state,version:0});
    await page.evaluate(value=>localStorage.setItem('cli-proxy-auth',value),local['cli-proxy-auth']);
  }, close:async()=>{
    try{
      const untouched=await page.evaluate(({local,session})=> Object.entries(local).every(([k,v])=>localStorage.getItem(k)===v)
        && Object.entries(session).every(([k,v])=>sessionStorage.getItem(k)===v)
        && !Object.keys(sessionStorage).some(k=>!Object.hasOwn(session,k) && (sessionStorage[k]||'').includes('synthetic-manager')),
        {local,session});
      assert.ok(untouched,'embedded mode must not change host credentials or copy the Manager key into a direct cache');
      assert.equal(unexpectedCPA,0,'no unsolicited direct requests may reach CPA');assert.equal(blocked,0,'no external requests are allowed');
    }finally{await context.close();}
  }};
}

const bridgeEnabled=process.env.MODEL_ROUTER_CPAMP_TEST==='1';
const scopedPath=suffix=>scopePath+pluginPath+'/'+suffix;
const scopedLogical=suffix=>'/v0/management'+pluginPath+'/'+suffix;
const managerAcross=(frame,path,options={})=>frame.evaluate(async({path,options})=>{
  try {return {ok:true,value:await requestManagementJSON(path,options)};}
  catch {return {ok:false};}
},{path,options});

test('route display order is shared without saving configuration drafts', {
  skip:process.env.MODEL_ROUTER_ORDER_TEST!=='1',timeout:90_000
},async t=>{
  const env=dashboardEnvironment();
  const browser=await chromium.launch({executablePath:env.executablePath,headless:true,args:['--no-sandbox']});
  t.after(()=>browser.close());
  const {dashboardUrl,cpaOrigin,managementKey}=env;
  const orderPath=scopedLogical('route-order');
  const initial=['auto','translation-CN','extra'];
  const translated=['translation-CN','auto','extra'];
  const extraAhead=['translation-CN','extra','auto'];
  const row=(page,index)=>page.locator('.route-card[data-index="'+index+'"]');
  const up=(page,index)=>row(page,index).locator('[data-action="up"]');
  const field=(page,index,name)=>row(page,index).locator('[data-field="'+name+'"]');
  async function open(){
    const page=await browser.newPage({viewport:{width:1100,height:900}});
    await page.goto(dashboardUrl);
    await page.locator('#management-key').fill(managementKey);
    await page.locator('#connect').click();
    await page.locator('#workspace').waitFor({state:'visible'});
    return page;
  }
  function waitOrderWrite(page,status){
    return page.waitForResponse(r=>new URL(r.url()).pathname===orderPath&&r.request().method()==='PUT'&&r.status()===status);
  }
  async function read(path){
    const response=await fetch(cpaOrigin+path,{headers:{Authorization:'Bearer '+managementKey}});
    assert.equal(response.status,200);
    return response.json();
  }
  const page=await open();
  await t.test('ordinary editor checks retain whole-name lowercase matching',async()=>{
    const errors=await page.evaluate(()=>{
      const route=(alias,target)=>({alias,strategy:'priority',cooldown_seconds:1,targets:[{weight:1,...target}]});
      const first=route('ΟΣ',{provider:'openai-compatible-west',model:'shared'});
      return [validateClient([first,{...first,alias:'ος'}]),validateClient([first,route('parent',{model:'ος'})])];
    });
    assert.deepEqual(errors,[['Route 2: alias duplicates route 1.'],['Route 2, target 1: use the group selector to reference ος.']]);
  });
  const requests=[];
  page.setDefaultTimeout(8000);
  page.on('request',r=>requests.push([new URL(r.url()).pathname,r.method()]));
  assert.deepEqual(await routeAliases(page),initial);
  const initialOrder=await read(orderPath);
  const generation=initialOrder.storage_generation;
  assert.equal(typeof generation,'string');
  assert.ok(generation);
  assert.deepEqual(initialOrder,{storage_generation:generation,revision:0,aliases:[]});
  assert.equal(await row(page,1).locator('[data-route-drag]').count(),1,'a saved row has a drag handle');
  await row(page,1).locator('summary').click();
  await field(page,1,'cooldown_seconds').fill('23');
  await field(page,1,'alias').fill('renamed-draft');
  await page.locator('#add-route').click();
  assert.equal(await up(page,3).isEnabled(),false);
  const errors=[];
  page.on('pageerror',error=>errors.push(error.message));
  await page.evaluate(()=>{
    window.fixtureDragEvents=[];
    for(const kind of ['dragstart','dragenter','dragover','drop','dragend']){
      document.addEventListener(kind,event=>window.fixtureDragEvents.push([kind,event.target.closest('.route-card')?.dataset.index,event.defaultPrevented]));
    }
  });
  const handle=row(page,1).locator('[data-route-drag]');
  const destination=row(page,0).locator('summary');
  await handle.scrollIntoViewIfNeeded();
  await destination.scrollIntoViewIfNeeded();
  const source=await handle.boundingBox(), target=await destination.boundingBox();
  assert.ok(source&&target,'drag source and destination must both have a layout box');
  const [first]=await Promise.all([waitOrderWrite(page,200),(async()=>{
    const x=source.x+source.width/2,y=source.y+source.height/2;
    await page.mouse.move(x,y);
    await page.mouse.down();
    await page.mouse.move(x-12,y,{steps:3});
    await page.mouse.move(target.x+50,target.y+6,{steps:8});
    // Move twice over the destination so a native dragover is delivered.
    await page.mouse.move(target.x+51,target.y+7);
    await page.mouse.up();
  })()]).catch(async error=>{
    throw new Error(`Drag failed: ${JSON.stringify({errors, requests, events:await page.evaluate(()=>window.fixtureDragEvents),
      status:await page.locator('#route-order-status').textContent()})}`,{cause:error});
  });
  assert.deepEqual(first.request().postDataJSON(),{storage_generation:generation,revision:0,aliases:translated});
  assert.deepEqual(await routeAliases(page),['renamed-draft','auto','extra','route-4']);
  assert.equal(await field(page,1,'cooldown_seconds').inputValue(),'23');
  assert.deepEqual(requests.filter(([,method])=>method!=='GET'),[[orderPath,'PUT']]);

  const second=await open();
  assert.deepEqual(await routeAliases(second),translated);
  assert.equal(await field(second,1,'cooldown_seconds').inputValue(),'1');
  page.once('dialog',d=>d.accept());
  await page.locator('#reload').click();
  await page.waitForFunction(()=>document.querySelector('#save-state').dataset.dirty==='false');
  assert.deepEqual(await routeAliases(page),translated,'discard must preserve display order');

  // Two tabs share the same starting revision. Hold the stale HTTP request to
  // queue a second move, then let the actual server reject the first request.
  const secondSave=waitOrderWrite(second,200);
  await up(second,2).press('Enter');
  await secondSave;
  assert.deepEqual(await routeAliases(second),extraAhead);
  assert.equal(await second.evaluate(()=>document.activeElement.closest('.route-card').dataset.index),'2');
  await row(page,1).locator('summary').click();
  await field(page,1,'cooldown_seconds').fill('23');
  let release;
  const held=new Promise(resolve=>release=resolve);
  await page.route('**'+orderPath,async route=>{
    if(route.request().method()==='PUT')await held;
    await route.continue();
  });
  const start=requests.length;
  const conflict=waitOrderWrite(page,409);
  await up(page,0).press('Enter');
  await up(page,2).press('Enter');
  release();
  assert.equal((await (await conflict).json()).error,'revision_conflict');
  await page.locator('#toast').filter({hasText:'Another session changed'}).waitFor();
  await page.waitForFunction(expected=>[...document.querySelectorAll('[data-field="alias"]')].every((input,i)=>input.value===expected[i]),extraAhead);
  assert.deepEqual(requests.slice(start),[[orderPath,'PUT'],[orderPath,'GET']],
    'conflict recovery must fetch only display order, never configuration or catalog');
  assert.equal(await field(page,1,'cooldown_seconds').inputValue(),'23');

  await page.unroute('**'+orderPath);
  const advance=responseGate();
  await page.route('**'+orderPath,async route=>{
    if(route.request().method()==='PUT'&&route.request().postDataJSON().revision===2){
      const response=await route.fetch({maxRedirects:0});
      advance.started();
      await advance.held;
      await route.fulfill({response});
    }else await route.continue();
  });
  const rapidStart=requests.length;
  const committed=waitOrderWrite(page,200), failed=waitOrderWrite(page,500);
  try{
    await up(page,0).press('Enter');
    await waitForHeldRequest(advance,committed);
    assert.deepEqual(await read(orderPath),{storage_generation:generation,revision:3,aliases:translated});
    await page.keyboard.press('Enter');
    assert.deepEqual(await routeAliases(page),initial,'C is displayed before B is confirmed');
    assert.deepEqual(requests.slice(rapidStart).filter(([path,method])=>path===orderPath&&method==='PUT'),[[orderPath,'PUT']],
      'C must not be sent while B’s response is held');
  }finally{advance.release();}
  const confirmed=await committed;
  assert.equal((await confirmed.json()).revision,3);
  assert.deepEqual((await failed).request().postDataJSON(),{storage_generation:generation,revision:3,aliases:initial});
  await page.locator('#toast').filter({hasText:'Could not save route display order'}).waitFor();
  await page.waitForFunction(()=>!routeOrderState.writing);
  assert.deepEqual(requests.slice(rapidStart).filter(([path])=>path===orderPath),[[orderPath,'PUT'],[orderPath,'PUT']],
    'a definite write rejection must restore the last confirmed order without a recovery GET');
  assert.deepEqual(await routeAliases(page),translated);
  assert.deepEqual(await read(orderPath),{storage_generation:generation,revision:3,aliases:translated});
  const fresh=await open();
  assert.deepEqual(await routeAliases(fresh),translated,'reopen after a real write failure retains the last commit');
  assert.ok(requests.every(([path,method])=>path!==configPath||method==='GET'));
  // The Go fixture checks the actual target attempts for this live request. Run it
  // before Save can reload the plugin and mask a display-order routing regression.
  const completion=await fetch(cpaOrigin+'/v1/chat/completions',{
    method:'POST',headers:{Authorization:'Bearer local-test-key','Content-Type':'application/json'},
    body:JSON.stringify({model:'translation-CN',messages:[{role:'user',content:'hello'}],stream:false}),
    signal:AbortSignal.timeout(15000)
  });
  assert.equal(completion.status,200);
  assert.equal((await completion.json()).model,'translation-CN');
  const configBefore=await read(configPath);
  const expectedConfig=structuredClone(configBefore);
  const translatedRoute=expectedConfig.routes.find(route=>route.alias==='translation-CN');
  assert.equal(translatedRoute.cooldown_seconds,1);
  translatedRoute.cooldown_seconds=23;
  await page.locator('#save').click();
  await page.waitForFunction(()=>document.querySelector('#save-state').dataset.dirty==='false');
  assert.deepEqual(await read(configPath),expectedConfig,
    'explicit Save changes only translation-CN’s cooldown, preserving routing and serialized order');

  if(bridgeEnabled){
    const host=await bridgeHost(t,env);
    const view=await openBridge(browser,host,env,{portal:{}});
    try{
      await view.frame.locator('#workspace').waitFor({state:'visible'});
      assert.deepEqual(await routeAliases(view.frame),translated);
      await up(view.frame,2).press('Enter');
      await view.frame.waitForFunction(()=>document.querySelector('#route-order-status').textContent==='Display order saved.');
      assert.deepEqual(await read(orderPath),{storage_generation:generation,revision:4,aliases:extraAhead});
      assert.ok(host.records.some(r=>r.path===scopedPath('route-order')&&r.method==='PUT'&&r.status===200&&r.generation));
    }finally{await view.close();}
  }

  // A lost reply is not a rollback: send a real PUT, verify SQLite committed
  // it, then drop the reply while a second optimistic move is queued.
  for(const refreshFails of [false,true]){
    const tab=await open(), seen=[];
    const before=await read(orderPath), [a,b,c]=before.aliases;
    const gate=responseGate();
    await row(tab,1).locator('summary').click();
    await field(tab,1,'cooldown_seconds').fill('43');
    tab.on('request',r=>seen.push([new URL(r.url()).pathname,r.method()]));
    await tab.route('**'+orderPath,async route=>{
      if(route.request().method()==='PUT'){
        const committed=await route.fetch({maxRedirects:0});
        assert.equal(committed.status(),200);
        gate.started();
        await gate.held;
        await route.abort('failed');
      }else if(refreshFails)await route.abort('failed');
      else await route.continue();
    });
    const move=tab.locator('.route-card').last().getByRole('button',{name:'Move route up'});
    try{
      await move.press('Enter');
      await waitForHeldRequest(gate,tab.waitForEvent('requestfailed'));
      assert.deepEqual(await read(orderPath),{...before,revision:before.revision+1,aliases:[a,c,b]});
      await tab.keyboard.press('Enter');
      assert.deepEqual(await routeAliases(tab),[c,a,b]);
    }finally{gate.release();}
    await tab.waitForFunction(()=>!routeOrderState.writing);
    assert.deepEqual(seen,[[orderPath,'PUT'],[orderPath,'GET']], 'an unknown outcome must reread only order, never replay a queued move');
    assert.deepEqual(await routeAliases(tab),refreshFails?[a,b,c]:[a,c,b]);
    assert.equal(await field(tab,1,'cooldown_seconds').inputValue(),'43');
    const status=tab.locator('#route-order-status');
    assert.match(await status.textContent(),/could not confirm/i);
    if(refreshFails){
      assert.match(await status.textContent(),/reload/i);
      assert.equal(await tab.locator('.route-order-actions button:enabled').count(),0);
    }else assert.ok(await tab.locator('.route-order-actions button:enabled').count()>0);
    await tab.close();
  }

  let lifecycle=await open();
  lifecycle.setDefaultTimeout(8000);
  const deletedAlias='translation-CN';
  const beforeDelete=await read(orderPath);
  assert.ok(beforeDelete.aliases.indexOf(deletedAlias)<beforeDelete.aliases.length-1);
  const remove=async()=>{
    const index=(await routeAliases(lifecycle)).indexOf(deletedAlias);
    assert.ok(index>=0);
    const card=lifecycle.locator('.route-card').nth(index);
    await card.locator('summary').click();
    await card.locator('[data-action="remove"]').click();
  };
  const discard=async()=>{
    lifecycle.once('dialog',d=>d.accept());
    await lifecycle.locator('#reload').click();
    await lifecycle.waitForFunction(()=>!state.busy&&document.querySelector('#save-state').dataset.dirty==='false');
    assert.deepEqual(await routeAliases(lifecycle),beforeDelete.aliases);
  };
  await remove();
  assert.deepEqual(await read(orderPath),beforeDelete,'draft deletion must not clear the saved position');
  await discard();

  await lifecycle.route('**'+configPath,route=>route.request().method()==='PATCH'?
    route.continue({headers:{...route.request().headers(),'if-match':'"outdated-dashboard-fixture"'}}):route.continue());
  await remove();
  const rejected=lifecycle.waitForResponse(r=>new URL(r.url()).pathname===configPath&&r.request().method()==='PATCH');
  await lifecycle.locator('#save').click();
  assert.equal((await rejected).status(),412,'CPA must reject the deliberately stale configuration save');
  await lifecycle.waitForFunction(()=>!state.busy);
  assert.deepEqual(await read(orderPath),beforeDelete,'failed deletion must not clear the saved position');
  await lifecycle.unroute('**'+configPath);
  await discard();

  const stale=await open();
  await row(stale,2).locator('summary').click();
  await field(stale,2,'cooldown_seconds').fill('43');
  const cleanupWrites=[];
  lifecycle.on('response',response=>{
    const path=new URL(response.url()).pathname,method=response.request().method();
    if(path===orderPath&&method==='PUT'||path===configPath&&method==='PATCH')cleanupWrites.push([path,response.status()]);
  });
  await remove();
  await lifecycle.locator('#save').click();
  await lifecycle.waitForFunction(()=>!state.busy&&document.querySelector('#save-state').dataset.dirty==='false');
  const remaining=beforeDelete.aliases.filter(alias=>alias!==deletedAlias);
  let cleared={...beforeDelete,revision:beforeDelete.revision+1,aliases:remaining};
  assert.deepEqual(cleanupWrites,[[configPath,200],[orderPath,500],[orderPath,200]],
    'one real SQLite cleanup rejection must be retried without saving configuration again');
  assert.deepEqual(await read(orderPath),cleared,'successful dashboard deletion must clear only the deleted position');
  assert.deepEqual(await routeAliases(lifecycle),remaining);

  const staleRows=stale.locator('.route-card');
  const moveUnrelated=()=>staleRows.evaluateAll(cards=>cards.filter(card=>
    card.querySelector('[data-field="alias"]').value!=='translation-CN')[1].querySelector('[data-action="up"]').click());
  const staleConflict=waitOrderWrite(stale,409);
  await moveUnrelated();
  await staleConflict;
  await stale.waitForFunction(()=>!routeOrderState.writing);
  const staleMove=waitOrderWrite(stale,200);
  await moveUnrelated();
  await staleMove;
  await stale.waitForFunction(()=>!routeOrderState.writing);
  cleared={...cleared,revision:cleared.revision+1,aliases:remaining.reverse()};
  assert.deepEqual(await read(orderPath),cleared,'an unrelated move must not rank a deleted route from a stale tab');
  assert.equal(await field(stale,2,'cooldown_seconds').inputValue(),'43');
  const blockedPromotion=stale.waitForResponse(r=>new URL(r.url()).pathname===configPath&&r.request().method()==='GET');
  await staleRows.last().getByRole('button',{name:'Move route up'}).press('Enter');
  await blockedPromotion;
  await stale.locator('#route-order-status').filter({hasText:'Reload before assigning new display positions'}).waitFor();
  assert.deepEqual(await read(orderPath),cleared,'a stale tab with the current order revision must not rank a deleted route');
  assert.equal(await field(stale,2,'cooldown_seconds').inputValue(),'43');
  await lifecycle.close();
  lifecycle=await open();
  await lifecycle.locator('#add-route').click();
  const recreated=lifecycle.locator('.route-card').last();
  await recreated.locator('[data-field="alias"]').fill('  '+deletedAlias+'  ');
  await recreated.locator('[data-target-field="model"]').selectOption(JSON.stringify({model:'shared',provider:'openai-compatible-west'}));
  const recreatedSave=lifecycle.waitForResponse(r=>new URL(r.url()).pathname===configPath&&r.request().method()==='PATCH');
  await lifecycle.locator('#save').click();
  const recreateResponse=await recreatedSave;
  assert.equal(recreateResponse.status(),200);
  assert.equal(recreateResponse.request().postDataJSON().routes.at(-1).alias,deletedAlias,'Save must trim the recreated route name');
  await lifecycle.waitForFunction(()=>!state.busy&&document.querySelector('#save-state').dataset.dirty==='false');
  assert.deepEqual(await read(orderPath),cleared,'recreation must not recover or rewrite an old position');
  assert.deepEqual((await routeAliases(lifecycle)).map(alias=>alias.trim()),[...remaining,deletedAlias]);
  const reopened=await open();
  assert.deepEqual(await routeAliases(reopened),[...remaining,deletedAlias],'the recreated route must still be unranked after reopening');

  const headers={Authorization:'Bearer '+managementKey};
  const savedConfig=await reopened.request.get(cpaOrigin+configPath,{headers});
  const {routes}=await savedConfig.json();
  const dormant=remaining[0];
  const externalDelete=await reopened.request.patch(cpaOrigin+configPath,{
    headers:{...headers,'If-Match':savedConfig.headers().etag},data:{routes:routes.filter(route=>route.alias!==dormant)}
  });
  assert.equal(externalDelete.status(),200);
  assert.deepEqual(await read(orderPath),cleared,'an external deletion must not touch the order');
  const reordered=await open();
  await row(reordered,0).locator('summary').click();
  await field(reordered,0,'cooldown_seconds').fill('43');
  const promoting=responseGate(),promotionRequests=[];
  reordered.on('request',r=>promotionRequests.push([new URL(r.url()).pathname,r.method()]));
  await reordered.route('**'+configPath,async route=>{
    if(route.request().method()!=='GET'||promotionRequests.filter(([path,method])=>path===configPath&&method==='GET').length!==1){
      await route.continue();return;
    }
    const response=await route.fetch({maxRedirects:0});
    promoting.started();
    await promoting.held;
    await route.fulfill({response});
  });
  try{
    await reordered.locator('.route-card').last().getByRole('button',{name:'Move route up'}).press('Enter');
    await waitForHeldRequest(promoting,reordered.waitForEvent('requestfailed',{timeout:8000}));
    reordered.once('dialog',d=>d.accept());
    await reordered.locator('#reload').click();
    await reordered.waitForFunction(()=>state.busy);
  }finally{promoting.release()}
  await reordered.waitForFunction(()=>!state.busy);
  assert.equal(await field(reordered,0,'cooldown_seconds').inputValue(),String(routes.find(r=>r.alias!==dormant).cooldown_seconds));
  assert.deepEqual(promotionRequests.filter(([,method])=>method!=='GET'),[[orderPath,'PUT']],
    'discard must let the pending promotion finish without saving the draft');
  const promotedOrder={...cleared,revision:cleared.revision+1,aliases:[dormant,deletedAlias,remaining[1]]};
  assert.deepEqual(await read(orderPath),promotedOrder,
    'an unrelated dashboard move must preserve an externally absent route’s saved slot');
  await reordered.unroute('**'+configPath);

  const renamedAlias=deletedAlias.toLowerCase();
  const renamedIndex=1;
  const save=async()=>{
    const saved=reordered.waitForResponse(r=>new URL(r.url()).pathname===configPath&&r.request().method()==='PATCH');
    await reordered.locator('#save').click();
    assert.equal((await saved).status(),200);
    await reordered.waitForFunction(()=>!state.busy&&document.querySelector('#save-state').dataset.dirty==='false');
  };
  await row(reordered,renamedIndex).locator('summary').click();
  await field(reordered,renamedIndex,'alias').fill(renamedAlias);
  await save();
  assert.deepEqual(await routeAliases(reordered),[renamedAlias,remaining[1]],'a case-only rename must retain its saved position');
  assert.deepEqual(await read(orderPath),promotedOrder,'renaming must not write display order');
  const renamedMove=waitOrderWrite(reordered,200);
  await row(reordered,renamedIndex).getByRole('button',{name:'Move route down'}).press('Enter');
  await renamedMove;
  await reordered.waitForFunction(()=>!routeOrderState.writing);
  assert.deepEqual(await read(orderPath),{...promotedOrder,revision:promotedOrder.revision+1,aliases:[dormant,remaining[1],deletedAlias]},
    'moving a case-renamed route must use its existing slot, not add a duplicate');
  assert.equal((await read(configPath)).routes[renamedIndex].alias,renamedAlias,'a move must not change the spelling in CPA');

  for(const failedPath of [orderPath,configPath]){
    const orderBefore=await read(orderPath), seen=[];
    const record=r=>{
      const path=new URL(r.url()).pathname;
      if(path===orderPath||path===configPath)seen.push([path,r.method()]);
    };
    let failed=false;
    await reordered.route('**'+failedPath,async route=>{
      if(!failed&&route.request().method()==='GET'){
        failed=true;
        if(failedPath===orderPath)await route.abort('failed');
        else await route.fulfill({status:503,json:{error:'unavailable'}});
      }else await route.continue();
    });
    reordered.on('request',record);
    const card=row(reordered,renamedIndex);
    if(!await card.locator('details').evaluate(element=>element.open))await card.locator('summary').click();
    await card.locator('[data-action="remove"]').click();
    await save();
    reordered.off('request',record);
    await reordered.unroute('**'+failedPath);
    const firstReads=failedPath===orderPath?[[orderPath,'GET']]:[[orderPath,'GET'],[configPath,'GET']];
    assert.deepEqual(seen,[[configPath,'PATCH'],...firstReads,[orderPath,'GET'],[configPath,'GET'],[orderPath,'PUT']],
      'a transient cleanup read must retry once without another configuration save');
    const reset={...orderBefore,revision:orderBefore.revision+1,aliases:[dormant,remaining[1]]};
    assert.deepEqual(await read(orderPath),reset,'deletion must clear the slot even if its spelling differs');
    await reordered.locator('#add-route').click();
    const restored=row(reordered,renamedIndex);
    await restored.locator('[data-field="alias"]').fill(deletedAlias);
    await restored.locator('[data-target-field="model"]').selectOption(JSON.stringify({model:'shared',provider:'openai-compatible-west'}));
    await save();
    assert.deepEqual(await routeAliases(reordered),[remaining[1],deletedAlias]);
    assert.deepEqual(await read(orderPath),reset,'recreating the old spelling must not restore a cleared slot');
    if(failedPath===orderPath){
      const move=waitOrderWrite(reordered,200);
      await restored.getByRole('button',{name:'Move route up'}).press('Enter');
      await move;
      await reordered.waitForFunction(()=>!routeOrderState.writing);
    }
  }

  if(bridgeEnabled){
    const host=await bridgeHost(t,env), scopedOrder=scopedPath('route-order');
    for(const path of [scopedOrder,configPath])await t.test(`embedded cleanup retries timed-out ${path===configPath?'configuration':'order'} GET`,async()=>{
      const view=await openBridge(browser,host,env,{portal:{}}), gate=responseGate();
      const {frame}=view;
      try{
        await frame.locator('#workspace').waitFor({state:'visible'});
        const waitIdle=()=>frame.waitForFunction(()=>!state.busy&&document.querySelector('#save-state').dataset.dirty==='false',{},{timeout:22_000});
        const aliases=await routeAliases(frame), index=aliases.indexOf(deletedAlias);
        assert.ok(index>=0);
        if(index>0){
          await frame.locator('.route-card').nth(index).getByRole('button',{name:'Move route up'}).press('Enter');
          await frame.waitForFunction(()=>!routeOrderState.writing);
        }
        const prior=await read(orderPath);
        assert.ok(prior.aliases.includes(deletedAlias));
        const card=frame.locator('.route-card').first();
        await card.locator('summary').click();
        await card.locator('[data-action="remove"]').click();
        const start=host.records.length;
        host.options.reply={path,method:'GET',status:200,code:'delayed',once:true,gate};
        await frame.locator('#save').click();
        await waitForHeldRequest(gate,waitIdle());
        await waitIdle();
        const persisted=await read(orderPath);
        const trace=host.records.slice(start).filter(r=>r.path===scopedOrder||r.path===configPath).map(r=>[r.path,r.method]);
        gate.release();
        await frame.locator('#add-route').click();
        const draft=frame.locator('.route-card').last();
        await draft.locator('[data-field="alias"]').fill(deletedAlias);
        await draft.locator('[data-target-field="model"]').selectOption(JSON.stringify({model:'shared',provider:'openai-compatible-west'}));
        await frame.locator('#save').click();
        await waitIdle();
        const firstReads=path===scopedOrder?[[scopedOrder,'GET']]:[[scopedOrder,'GET'],[configPath,'GET']];
        assert.deepEqual(trace,[[configPath,'PATCH'],...firstReads,[scopedOrder,'GET'],[configPath,'GET'],[scopedOrder,'PUT']]);
        assert.deepEqual(persisted,{...prior,revision:prior.revision+1,aliases:prior.aliases.filter(alias=>alias!==deletedAlias)});
      }finally{gate.release();await view.close();}
    });
  }
});

test('route display keeps distinct saved aliases', {
  skip:!process.env.MODEL_ROUTER_ORDER_ALIAS_TEST,timeout:30_000
},async t=>{
  const env=dashboardEnvironment();
  const browser=await chromium.launch({executablePath:env.executablePath,headless:true,args:['--no-sandbox']});
  t.after(()=>browser.close());
  const page=await browser.newPage();
  await page.goto(env.dashboardUrl);
  await page.locator('#management-key').fill(env.managementKey);
  await page.locator('#connect').click();
  await page.locator('#workspace').waitFor({state:'visible'});
  const variant=process.env.MODEL_ROUTER_ORDER_ALIAS_TEST;
  const padded=variant==='padded-group', unicodeCase=variant.startsWith('unicode-');
  const first=unicodeCase?'\uA7CBroute':'alpha';
  const second=unicodeCase?'\u0264route':variant==='unique-unmatched-picker'?'child':padded?' padded-child ':'\uFEFFalpha';
  const pickerOnly=variant.endsWith('-picker');
  const grouped=padded||variant==='prefixed-group'||pickerOnly;
  const tail=grouped?['parent-route']:[];
  const orderPath=scopedLogical('route-order');
  const read=async path=>{
    const response=await page.request.get(env.cpaOrigin+path,{headers:{Authorization:'Bearer '+env.managementKey}});
    assert.equal(response.status(),200);
    return response.json();
  };
  const expectedConfig=await read(configPath);
  assert.deepEqual(expectedConfig.routes.map(route=>route.alias),[first,second,...tail]);
  assert.deepEqual(await routeAliases(page),[first,second,...tail]);
  const saved=page.waitForResponse(r=>r.url().endsWith(orderPath)&&r.request().method()==='PUT');
  await page.locator('.route-card').nth(1).getByRole('button',{name:'Move route up'}).press('Enter');
  const response=await saved;
  assert.equal(response.status(),200);
  const savedOrder=await response.json();
  const savedAlias=padded?'padded-child':second;
  assert.deepEqual(savedOrder.aliases,[savedAlias,first,...tail]);
  if(grouped){
    const noMatch=variant.endsWith('unmatched-picker');
    const group=variant==='unicode-padded-picker'?' '+second+' ':noMatch?(unicodeCase?'\u0264ROUTE':'CHILD'):second;
    assert.equal(expectedConfig.routes[2].targets[0].group,group,'CPA must expose the original group selector');
    if(!padded){
      const parent=page.locator('.route-card').last();
      await parent.locator('summary').click();
      const picker=parent.locator('[data-target-field="model"]');
      assert.deepEqual(await picker.locator('optgroup[label="Router groups"] option').evaluateAll(options=>
        options.map(option=>JSON.parse(option.value).group)),[first,second]);
      assert.deepEqual(JSON.parse(await picker.inputValue()),{group:noMatch?group:second});
      assert.equal(await parent.locator('[data-model-availability="unavailable"]').count(),Number(noMatch));
    }
    if(pickerOnly){
      assert.deepEqual(await read(configPath),expectedConfig,'rendering the picker must not rewrite the saved selector');
      await page.reload();
      await page.locator('#workspace').waitFor({state:'visible'});
      const picker=page.locator('.route-card').last().locator('[data-target-field="model"]');
      assert.deepEqual(JSON.parse(await picker.inputValue()),{group:noMatch?group:second});
      assert.deepEqual(await read(orderPath),savedOrder);
      return;
    }
    expectedConfig.routes[1].alias=savedAlias;
    expectedConfig.routes[1].cooldown_seconds=23;
    const moved=page.locator('.route-card').first();
    await moved.locator('summary').click();
    await moved.locator('[data-field="cooldown_seconds"]').fill('23');
    const configSaved=page.waitForResponse(r=>new URL(r.url()).pathname===configPath&&r.request().method()==='PATCH');
    await page.locator('#save').click();
    const savedConfigResponse=await configSaved;
    assert.equal(savedConfigResponse.status(),200);
    assert.deepEqual(savedConfigResponse.request().postDataJSON().routes,expectedConfig.routes,
      'Save must trim the route name without rewriting the untouched group');
    await page.waitForFunction(()=>!state.busy&&document.querySelector('#save-state').dataset.dirty==='false');
    assert.deepEqual(await read(configPath),expectedConfig);
    assert.deepEqual(await read(orderPath),savedOrder,'Configuration Save without deletion must not write display order');
  }
  await page.reload();
  await page.locator('#workspace').waitFor({state:'visible'});
  assert.deepEqual(await routeAliases(page),[savedAlias,first,...tail],'reload must keep the alias in its saved display position');
  if(!grouped){
    const deleteFirst=variant.endsWith('-first');
    const card=page.locator('.route-card').nth(deleteFirst?1:0);
    await card.locator('summary').click();
    await card.locator('[data-action="remove"]').click();
    await page.locator('#save').click();
    await page.waitForFunction(()=>!state.busy&&document.querySelector('#save-state').dataset.dirty==='false');
    const survivor=deleteFirst?second:first;
    assert.deepEqual((await read(configPath)).routes,expectedConfig.routes.filter(route=>route.alias===survivor));
    assert.deepEqual(await read(orderPath),{...savedOrder,revision:savedOrder.revision+1,aliases:[survivor]},
      'deleting one Go-distinct alias must leave the other saved position intact');
  }
});

test('route display order startup preserves reconnect guidance', {
  skip:process.env.MODEL_ROUTER_ORDER_TEST!=='1',timeout:30_000
},async t=>{
  const env=dashboardEnvironment();
  const browser=await chromium.launch({executablePath:env.executablePath,headless:true,args:['--no-sandbox']});
  t.after(()=>browser.close());
  await t.test('direct: order read rejects the key after config and catalog loaded',async()=>{
    const page=await browser.newPage(),gate=responseGate();
    await page.route('**'+scopedLogical('route-order'),async route=>{
      gate.started();
      await gate.held;
      await route.fulfill({status:401,json:{error:'unauthorized',message:'The management key was rejected.'}});
    });
    try{
      await page.goto(env.dashboardUrl);
      await page.locator('#management-key').fill(env.managementKey);
      await page.locator('#connect').click();
      await gate.arrived;
      gate.release();
      await page.waitForFunction(()=>!state.busy);
      assert.equal(await page.locator('#auth-dock').isVisible(),true);
      assert.match(await page.locator('#auth-note').textContent(),/rejected/i);
      assert.equal(await page.locator('#workspace').isVisible(),false);
    }finally{gate.release();await page.close();}
  });
  if(bridgeEnabled)await t.test('embedded: order read sees sign-out after config and catalog loaded',async()=>{
    const host=await bridgeHost(t,env),gate=responseGate();
    host.options.reply={path:scopedPath('route-order'),method:'GET',status:503,code:'storage_unavailable',gate};
    const view=await openBridge(browser,host,env,{portal:{}});
    try{
      await gate.arrived;
      await view.page.evaluate(()=>window.signedOut=true);
      gate.release();
      await view.frame.waitForFunction(()=>!state.busy);
      assert.equal(await view.frame.locator('#auth-dock').isVisible(),true);
      assert.match(await view.frame.locator('#auth-note').textContent(),/sign-in|reopen/i);
      assert.equal(await view.frame.locator('#workspace').isVisible(),false);
    }finally{gate.release();await view.close();}
  });
});

test('recover stopped migration with saved settings and empty history', {
  skip:process.env.DASHBOARD_RECOVERY_TEST!=='1',timeout:60000
},async t=>{
  const env=dashboardEnvironment();
  const browser=await chromium.launch({executablePath:env.executablePath,headless:true,args:['--no-sandbox','--disable-setuid-sandbox']});
  let page,frame,view;
  t.after(async()=>{try{await view?.close();}finally{await browser.close();}});
  if(bridgeEnabled){
    const host=await bridgeHost(t,env);
    view=await openBridge(browser,host,env,{portal:{}});
    ({page,frame}=view);
  }else{
    page=await browser.newPage({viewport:{width:390,height:844}});
    frame=page.mainFrame();
    await page.goto(env.dashboardUrl);
    await frame.locator('#management-key').fill(env.managementKey);
    await frame.locator('#connect').click();
  }
  const writes=[];
  page.on('request',req=>{if(req.method()!=='GET')writes.push(new URL(req.url()).pathname);});
  const recover=frame.locator('#migration-alert #migration-recover');
  await recover.waitFor();
  assert.equal(await frame.locator('#workspace').evaluate(el=>el.inert),true);
  assert.equal(await frame.locator('#usage-reset').isDisabled(),true);
  // An already-open page may first learn of the lock when Usage opens.
  await frame.evaluate(()=>showStorageStatus({locked:false,pending:false,message:''}));
  const locked=page.waitForResponse(r=>r.url().endsWith('/usage/preferences')&&r.status()===423);
  await frame.getByRole('tab',{name:'Usage tracking'}).click();
  await locked;
  await frame.locator('#workspace[inert]').waitFor();
  await frame.evaluate(()=>checkMigration());
  await recover.click();
  assert.match(await frame.locator('#reset-dialog').textContent(),/original database/);
  assert.equal(await frame.locator('#reset-confirm').isDisabled(),true);
  await frame.locator('#reset-cancel').click();
  assert.deepEqual(writes,[]);
  await recover.click();
  await frame.locator('#reset-confirmation').fill('reset');
  // Activity polling can return lock hints more often than the status poll.
  for(let i=0;i<2;i++){
    const status=await frame.evaluate(async()=>{
      try{await requestManagementJSON(ACTIVITY_API);}catch(error){return error.status;}
    });
    assert.equal(status,423);
    assert.equal(await frame.locator('#reset-dialog').isVisible(),true);
  }
  await frame.evaluate(()=>checkMigration());
  await frame.locator('#reset-confirm').click();
  await frame.locator('#workspace:not([inert])').waitFor();
  assert.equal(await frame.locator('#migration-alert').isVisible(),false);
  assert.equal(await frame.locator('#usage-reset').isEnabled(),true);
  assert.deepEqual(await routeAliases(frame),['before-recovery','after-recovery']);
  assert.equal(writes.length,1);
  assert.ok(writes[0].endsWith('/usage/recover'));
  await waitForUsageReady(frame);
  assert.equal(await frame.locator('#usage-range').inputValue(),'7d');
  assert.equal(await frame.locator('#group-dimension').inputValue(),'provider_model');
  for(const range of ['5h','7d']){
    const saved=page.waitForResponse(r=>r.url().endsWith('/usage/preferences')&&r.request().method()==='PUT');
    await frame.locator('#usage-range').selectOption(range);
    const response=await saved;
    assert.ok(response.ok());
    const prefs=await response.json();
    assert.equal(prefs.time_range,range);
    assert.equal(prefs.request_page_size,17);
    assert.equal(prefs.group_page_size,37);
    assert.deepEqual(prefs.hidden_request_columns,['api_key','source']);
  }
  await frame.getByRole('tab',{name:'Configuration'}).click();
  const orderSave=page.waitForResponse(r=>r.url().endsWith('/route-order')&&r.request().method()==='PUT');
  const move=frame.locator('.route-card').nth(1).getByRole('button',{name:'Move route up'});
  await frame.waitForFunction(()=>document.querySelectorAll('.route-card [data-action="up"]')[1]?.disabled===false);
  await move.press('Enter');
  const saved=await orderSave;
  assert.equal(saved.status(),200);
  assert.deepEqual((await saved.json()).aliases,['after-recovery','before-recovery']);
  assert.deepEqual(await routeAliases(frame),['after-recovery','before-recovery']);
});

function responseGate() {
  let started,release;
  const arrived=new Promise(resolve=>{started=resolve});
  const held=new Promise(resolve=>{release=resolve});
  return {arrived,held,started,release};
}

async function waitForHeldRequest(gate,pending) {
  const timeout=AbortSignal.timeout(7500);
  await Promise.race([
    gate.arrived,pending.then(()=>{throw new Error('request finished before the fixture could hold its response')}),
    once(timeout,'abort').then(()=>{throw new Error('fixture did not receive the expected request')}),
  ]);
}

function checkPrivateEvents(events, sensitive=[]) {
  assert.ok(events.length>0 && !events.some(e=>e.malformed),'structured console evidence is required');
  const text=JSON.stringify(events);
  for(const value of [managerKey,'direct-cache-fixture',fixturePrefix,'needle','If-Match','Authorization',...sensitive]){
    assert.ok(!text.includes(value),'console diagnostics exposed a protected field or value');
  }
  assert.ok(!/[a-f0-9]{64}/i.test(text),'console diagnostics exposed a digest or strong ETag');
}

function fixtureConfiguration(env){
  const url=new URL(configPath,env.dashboardUrl),headers={Authorization:'Bearer '+env.managementKey};
  return {
    async read(){
      const r=await fetch(url,{headers,redirect:'error'});
      assert.equal(r.status,200);return {data:await r.json(),tag:r.headers.get('etag')};
    },
    async write(method,data,tag){
      const r=await fetch(url,{method,redirect:'error',headers:{...headers,'Content-Type':'application/json','If-Match':tag},body:JSON.stringify(data)});
      assert.equal(r.status,200);return r.headers.get('etag');
    }
  };
}

test('verified Full Web frame edits real CPA config using only versioned, validated writes', {skip:!bridgeEnabled,timeout:120000}, async t=>{
  const env=dashboardEnvironment(), host=await bridgeHost(t,env);
  const browser=await chromium.launch({executablePath:env.executablePath,headless:true,args:['--no-sandbox','--disable-setuid-sandbox']});
  try{
    const {read,write}=fixtureConfiguration(env);
    const alias='bridge-private-route', preserved={retention_days:30,store:{source:'bridge-fixture'}};
    const initial=await read();
    const seedTag=await write('PUT',{...preserved,enabled:true,'model-routes':[{alias,models:['east/shared'],'cooldown-seconds':30}]},initial.tag);
    const view=await openBridge(browser,host,env);
    try{
      const {page,frame,events}=view;
      await frame.locator('#model-status[data-tone="ready"]').waitFor();
      assert.ok(await frame.evaluate(()=>!document.referrer));
      const field=frame.locator('input[data-field="cooldown_seconds"]').first();
      async function expand(){if (!await field.isVisible()) await frame.locator('.route-card summary').first().click();}
      async function discardAndReload(){
        page.once('dialog',dialog=>dialog.accept());
        await frame.locator('#reload').click();
        await frame.waitForFunction(()=>document.querySelector('#save-state').dataset.dirty==='false');
        await expand();
      }
      await expand();assert.equal(await field.inputValue(),'30');
      async function save(value,method,tag,status=200) {
        await field.fill(String(value));
        const start=host.records.length;
        const pending=page.waitForResponse(r=>{
          const path=new URL(r.url()).pathname;
          return (path===fixtureBridge+scopedPath('validate') && !r.ok()) ||
            (path===fixtureBridge+configPath && r.request().method()===method);
        });
        await frame.locator('#save').click();
        const response=await pending;
        assert.equal(response.request().method(),method,`validation failed with HTTP ${response.status()} before ${method}`);
        assert.equal(response.status(),status);
        await frame.waitForFunction(text=>document.querySelector('#save-state').textContent===text,status===200?'Saved in CPA':'Save failed');
        const sent=host.records.slice(start).filter(r=>r.method!=='GET');
        assert.deepEqual(sent.map(r=>[r.method,r.path]),[['POST',scopedPath('validate')],[method,configPath]]);
        assert.ok(sent.every(r=>r.sameOrigin && r.originReferrer),'validation and save need the host Origin and an origin-only Referer');
        assert.ok(sent[1].matched && (await response.request().allHeaders())['if-match']===tag,'save must use exactly the loaded strong version');
        return response.headers().etag;
      }
      await frame.locator('#plugin-priority').fill('10');
      const convertedTag=await save(30,'PUT',seedTag);
      assert.equal((await read()).data.routes[0].cooldown_seconds,30);
      const tag37=await save(37,'PATCH',convertedTag);
      const current=await read();assert.equal(current.data.routes[0].cooldown_seconds,37);
      assert.ok(!Object.hasOwn(current.data,'model-routes'));
      for (const [k,v] of Object.entries(preserved)) assert.deepEqual(current.data[k],v);
      const newer={...current.data,routes:current.data.routes.map(r=>({...r,cooldown_seconds:45}))};
      const tag45=await write('PATCH',{routes:newer.routes},tag37);
      await save(43,'PATCH',tag37,412);
      assert.equal(await field.inputValue(),'43');
      assert.equal(await frame.locator('#save-state').getAttribute('data-dirty'),'true');
      assert.ok(isDeepStrictEqual((await read()).data,newer),'the competing CPA configuration must be preserved');
      assert.match(await frame.locator('#toast').innerText(),/reload.*reapply/i);
      await discardAndReload();assert.equal(await field.inputValue(),'45');

      for(const [status,code,guidance] of [
        [403,'forbidden',/did not confirm the save.*check CPAMP Manager and edge access.*reload/i],
        [410,'gone',/did not confirm the save.*versioned configuration bridge.*reload/i],
        [502,'upstream_unavailable',/did not confirm the save.*reload/i],
      ]){
        host.options.reply={path:configPath,method:'PATCH',status,code};
        await save(44,'PATCH',tag45,status);
        delete host.options.reply;
        await frame.locator('#auth-note[data-tone="error"]').filter({hasText:guidance}).waitFor({state:'visible'});
        assert.equal(await field.inputValue(),'44');
        assert.equal(await frame.locator('#save-state').getAttribute('data-dirty'),'true');
        assert.equal((await read()).data.routes[0].cooldown_seconds,45);
        assert.equal(events.filter(e=>e.level==='error' && e.path===configPath && e.status===status).length,1,
          'an unconfirmed save gets one actionable error, not duplicate transport and configuration errors');
        const blockedRetry=host.attempts();
        await frame.locator('#save').click();
        await frame.locator('#toast').filter({hasText:/before saving/i}).waitFor();
        assert.equal(host.attempts(),blockedRetry,'reload is required before another save after a config bridge failure');
        if(status===403)await t.test('reconnecting after a failed save requires consent to discard the draft',async()=>{
          const key=frame.locator('#management-key');
          await key.fill(managerKey);
          async function answerPrompt(accept,action){
            let answer;
            const onDialog=dialog=>{
              answer=(accept?dialog.accept():dialog.dismiss()).then(()=>dialog.message());
            };
            page.on('dialog',onDialog);
            try{
              await action();
              assert.ok(answer,'reconnect must prompt before discarding a dirty draft');
              assert.match(await answer,/discard.*(changes|edits)/i);
            }finally{page.off('dialog',onDialog);}
          }
          await answerPrompt(false,()=>frame.locator('#connect').press('Space'));
          assert.equal(host.attempts(),blockedRetry,'cancel must not fetch, even with the same Manager key');
          assert.ok(await key.inputValue()===managerKey,'cancel must not consume the typed key');
          assert.equal(await field.inputValue(),'44');
          assert.equal(await frame.locator('#save-state').getAttribute('data-dirty'),'true');
          const start=host.records.length;
          await answerPrompt(true,()=>key.press('Enter'));
          await frame.waitForFunction(()=>!state.busy && document.querySelector('#save-state').dataset.dirty==='false');
          await expand();
          const sent=host.records.slice(start);
          assert.deepEqual(sent.map(r=>r.path).sort(),[configPath,discoveryPath,scopedPath('catalog'),scopedPath('route-order')].sort());
          assert.ok(sent.every(r=>r.method==='GET' && r.authorized && r.status===200),'confirmed reconnect reloads; it never resubmits the failed save');
          assert.equal(await field.inputValue(),'45');
        });
        else await discardAndReload();
        assert.equal(await field.inputValue(),'45','recovering the route must not require a new Manager key');
        assert.equal(await frame.locator('#auth-dock').isVisible(),false);
      }

      async function rejectValidation(code,cause,level,guidance){
        const sent=host.records.length,logged=events.length,path=scopedPath('validate');
        const pending=page.waitForResponse(r=>new URL(r.url()).pathname===fixtureBridge+path && r.request().method()==='POST');
        await frame.locator('#save').click();
        const response=await pending;
        assert.equal(response.status(),400);
        assert.ok((await response.json()).error===code);
        await frame.waitForFunction(()=>document.querySelector('#save-state').textContent==='Save failed');
        assert.deepEqual(host.records.slice(sent).map(r=>[r.path,r.method,r.status]),[[path,'POST',400]],
          'validation rejection must not replay validation or dispatch a write');
        assert.equal(await frame.locator('#save-state').getAttribute('data-dirty'),'true');
        assert.equal((await read()).data.routes[0].cooldown_seconds,45);
        assert.deepEqual(events.slice(logged).filter(e=>e.family==='bridge' && e.path===scopedLogical('validate') && e.status===400)
          .map(e=>[e.level,e.outcome,e.attempt]),[[level,cause,1]]);
        assert.match(await frame.locator('#toast').innerText(),guidance);
      }
      await field.fill('46');
      host.options.reply={path:scopedPath('validate'),method:'POST',status:400,code:'invalid_plugin_generation'};
      await rejectValidation('invalid_plugin_generation','identity_headers_rejected','error',headerGuidance);
      await frame.locator('#auth-note[data-tone="error"]').filter({hasText:headerGuidance}).waitFor({state:'visible'});
      assert.equal(await field.inputValue(),'46');
      delete host.options.reply;
      await discardAndReload();

      // Two ordinary groups pointing at each other reach real CPA validation and must not be saved.
      const cards=frame.locator('.route-card'), start=await cards.count();
      const groupA='bridge-cycle-a',groupB='bridge-cycle-b';
      const addRoute=frame.getByRole('button',{name:'Add route',exact:true});
      for(const [index,name] of [groupA,groupB].entries()){
        assert.equal(await addRoute.isEnabled(),true);
        await addRoute.press('Enter');
        assert.equal(await cards.count(),start+index+1);
        const alias=cards.nth(start+index).locator('input[data-field="alias"]');
        await alias.fill(name);
        await alias.blur();
      }
      for(const [index,group] of [groupB,groupA].entries()){
        const select=cards.nth(start+index).locator('select[data-target-field="model"]');
        const value=JSON.stringify({group});
        assert.ok(await select.evaluate((element,target)=>[...element.options].some(option=>option.value===target),value));
        await select.selectOption(value);
      }
      await rejectValidation('invalid_config','validation_rejected','warning',/check your route settings/i);
      assert.equal(await frame.locator('#auth-dock').isVisible(),false);
      await discardAndReload();

      await field.fill('46');host.options.stripVersion=true;
      const before=host.records.length;
      page.once('dialog',dialog=>dialog.accept());
      await frame.locator('#reload').click();
      await frame.locator('#toast').filter({hasText:/usable configuration version/i}).waitFor();
      assert.equal(await field.inputValue(),'46');
      await frame.locator('#save').click();
      await frame.locator('#toast').filter({hasText:/before saving/i}).waitFor();
      assert.ok(host.records.slice(before).every(r=>r.method==='GET'));
      assert.equal((await read()).data.routes[0].cooldown_seconds,45);
      assert.ok(events.some(e=>e.family==='config' && e.level==='error' && e.outcome==='missing_version'));
      assert.ok(events.some(e=>e.family==='config' && e.phase==='save' && e.status===412));
      const discovery=host.records.filter(r=>r.path===discoveryPath);
      assert.ok(discovery.length>=2 && discovery.every(r=>r.pairs===18),'discovery must refresh after successful config writes');
      assert.ok(host.records.every(r=>r.authorized && !r.cookie && (r.method==='GET'?r.noReferrer:r.originReferrer)));
      assert.ok(host.records.every(r=>r.path.startsWith(scopePath+'/')?r.generation:(!r.generation&&!r.digest)));
      delete host.options.stripVersion;
      await discardAndReload();
      await t.test('losing the Manager session after dispatch preserves the draft and requires a reload',async()=>{
        const gate=responseGate(), priority=frame.locator('#plugin-priority');
        const maxHold=setTimeout(gate.release,15000);
        let finished;
        try{
          const draft=(await priority.inputValue())==='11'?'12':'11';
          await priority.fill(draft);
          const start=host.records.length, logged=events.length;
          host.options.holdCPAReply={path:configPath,method:'PATCH',gate};
          finished=frame.locator('#save').click().then(()=>frame.waitForFunction(()=>!state.busy,null,{timeout:15000}));
          await waitForHeldRequest(gate,finished);
          assert.equal((await read()).data.priority,Number(draft),'the conditional write already reached CPA');
          host.options.reply={path:scopedPath('usage/preferences'),method:'GET',status:401,code:'unauthorized',once:true};
          assert.equal((await managerAcross(frame,scopedLogical('usage/preferences'))).ok,false);
          assert.equal(host.records.at(-1).status,401);
          gate.release();await finished;
          assert.ok(events.slice(logged).some(e=>e.family==='bridge' && e.path===configPath && e.outcome==='session_changed'));
          assert.equal(await priority.inputValue(),draft);
          assert.equal(await frame.locator('#save-state').getAttribute('data-dirty'),'true');
          assert.equal(await frame.locator('#save-state').textContent(),'Save failed');
          assert.ok(await frame.evaluate(()=>configETag===''),'an unconfirmed save must discard the loaded version');
          assert.deepEqual(host.records.slice(start).filter(r=>r.method!=='GET').map(r=>[r.path,r.method,r.status]),
            [[scopedPath('validate'),'POST',200],[configPath,'PATCH',200]]);
          const beforeRetry=host.attempts();
          await frame.locator('#save').click();
          await frame.locator('#toast').filter({hasText:/before saving/i}).waitFor();
          assert.equal(host.attempts(),beforeRetry,'saving again must not validate or replay the write');
        }finally{
          clearTimeout(maxHold);gate.release();delete host.options.reply;delete host.options.holdCPAReply;
          await finished?.catch(()=>{});
        }
      });
      checkPrivateEvents(events,[env.managementKey,alias,groupA,groupB,seedTag.slice(1,-1)]);
      t.diagnostic('Bridge configuration: legacy PUT and PATCH followed validation; 412, 403 and 502 preserved the winning configuration and draft; missing version blocked the write.');
    }finally{await view.close();}
  }finally{await browser.close();}
});

test('signed-in Full Web portal handles Model Router requests without a second login', {skip:!bridgeEnabled,timeout:120000},async t=>{
  const env=dashboardEnvironment(),host=await bridgeHost(t,env),{read,write}=fixtureConfiguration(env);
  const browser=await chromium.launch({executablePath:env.executablePath,headless:true,args:['--no-sandbox','--disable-setuid-sandbox']});
  try{
    for(const rememberPassword of [false,true]){
      await t.test(rememberPassword?'portal takes precedence over a stale saved key':'no saved Manager key',async()=>{
        const routes=[{alias:'portal-route',models:['east/shared'],cooldown_seconds:30}];
        await write('PUT',{enabled:true,routes},(await read()).tag);
        const session={rememberPassword,managementKey:rememberPassword?'stale-manager-key':undefined};
        const start=host.records.length,view=await openBridge(browser,host,env,{portal:{},session});
        const {frame,page,events}=view;
        try{
          await frame.locator('#model-status[data-tone="ready"]').waitFor();
          assert.equal(await frame.locator('#auth-dock').isVisible(),false);
          assert.ok(events.some(e=>e.auth_source==='host'&&e.path===configPath&&e.outcome==='success'));
          assert.equal(await frame.locator('#management-key').inputValue(),'');
          const activity=scopedLogical('activity')+'?view=history&probe=needle%2Fliteral+value';
          assert.ok((await managerAcross(frame,activity)).ok && host.records.at(-1).rawQuery);
          assert.ok((await managerAcross(frame,scopedLogical('usage/preferences'))).ok);
          const field=frame.locator('input[data-field="cooldown_seconds"]').first();
          if(!await field.isVisible())await frame.locator('.route-card summary').first().click();
          assert.equal(await field.inputValue(),'30');
          async function save(value,status){
            await field.fill(value);
            const before=host.records.length;
            await frame.locator('#save').click();
            await frame.waitForFunction(()=>!state.busy);
            const sent=host.records.slice(before);
            assert.deepEqual(sent.map(r=>[r.method,r.path,r.status]),[['POST',scopedPath('validate'),200],['PATCH',configPath,status]]);
            assert.ok(sent.every(r=>r.sameOrigin)&&sent[1].matched);
          }
          await save('37',200);
          const current=await read();
          assert.equal(current.data.routes[0].cooldown_seconds,37);
          assert.equal(await frame.locator('#save-state').innerText(),'Saved in CPA');
          if(rememberPassword){
            await write('PATCH',{routes:[{...routes[0],cooldown_seconds:45}]},current.tag);
            await save('39',412);
            assert.equal((await read()).data.routes[0].cooldown_seconds,45);
          }else{
            const gate=responseGate(),before=host.records.length;
            host.options.holdCPAReply={path:scopedPath('validate'),method:'POST',gate};
            await field.fill('39');
            const pending=frame.locator('#save').click().then(()=>frame.waitForFunction(()=>!state.busy));
            try{
              await waitForHeldRequest(gate,pending);
              await page.evaluate(()=>{window.signedOut=true});
            }finally{gate.release();delete host.options.holdCPAReply;}
            await pending;
            assert.equal((await managerAcross(frame,scopedLogical('catalog'))).ok,false);
            assert.deepEqual(host.records.slice(before).map(r=>r.method),['POST'],'sign-out must stop the save without fallback');
            assert.equal((await read()).data.routes[0].cooldown_seconds,37);
          }
          assert.equal(await field.inputValue(),'39');
          assert.equal(await frame.locator('#save-state').getAttribute('data-dirty'),'true');
          assert.equal(await frame.locator('#management-key').isVisible(),false);
          assert.ok(await frame.evaluate(()=>configETag===''));
          assert.ok(host.records.slice(start).every(r=>r.authorized&&!r.cookie&&r.path!==discoveryPath));
          checkPrivateEvents(events,[env.managementKey,'stale-manager-key','portal-route']);
        }finally{await view.close();}
      });
    }
    await t.test('only a refreshed portal registration permits one read retry',async()=>{
      const start=host.records.length,view=await openBridge(browser,host,env,{portal:{staleGeneration:true}});
      try{
        const {frame}=view;
        await frame.locator('#model-status[data-tone="ready"]').waitFor();
        assert.deepEqual(host.records.slice(start).filter(r=>r.path===scopedPath('catalog')).map(r=>[r.status,r.cause]),
          [[409,'plugin_generation_mismatch'],[200,undefined]]);
        const before=host.records.length;
        host.options.reply={path:scopedPath('validate'),method:'POST',status:409,code:'plugin_generation_mismatch',once:true};
        await frame.locator('#plugin-priority').fill('17');
        await frame.locator('#save').click();
        await frame.waitForFunction(()=>!state.busy);
        assert.equal(await frame.locator('#save-state').getAttribute('data-dirty'),'true');
        assert.equal((await managerAcross(frame,scopedLogical('catalog'))).ok,false);
        assert.deepEqual(host.records.slice(before).map(r=>[r.method,r.status]),[['POST',409]],
          'do not replay validation or send a read with the unchanged registration');
      }finally{delete host.options.reply;await view.close();}
    });
    await t.test('a concurrent read can see the new portal generation before the refresh reply',async()=>{
      const start=host.records.length,view=await openBridge(browser,host,env,{portal:{staleGeneration:true,holdRefresh:true}});
      try{
        const {frame,page}=view;
        await page.waitForFunction(()=>typeof window.releaseRefresh==='function');
        await frame.evaluate(path=>{
          window.activityRead=requestManagementJSON(path).then(()=>true,()=>false);
        },scopedLogical('activity'));
        await page.evaluate(()=>window.releaseRefresh());
        await frame.waitForFunction(()=>!state.busy);
        assert.equal(await frame.locator('#model-status').getAttribute('data-tone'),'ready',await frame.locator('#auth-note').textContent());
        assert.ok(await frame.evaluate(()=>window.activityRead));
        assert.equal(await frame.locator('#auth-dock').isVisible(),false);
        const reads=host.records.slice(start);
        assert.deepEqual(reads.filter(r=>r.path===scopedPath('catalog')).map(r=>r.status),[409,200]);
        assert.deepEqual(reads.filter(r=>r.path===scopedPath('activity')).map(r=>r.status),[200]);
      }finally{await view.close();}
    });
    await t.test('a refresh reply for a superseded portal revision cannot authorize a retry',async()=>{
      const start=host.records.length,view=await openBridge(browser,host,env,{portal:{staleGeneration:true,holdRefresh:true}});
      try{
        const {frame,page}=view;
        await page.waitForFunction(()=>typeof window.releaseRefresh==='function');
        await page.evaluate(()=>{window.changeRegistration();window.releaseRefresh();});
        await frame.waitForFunction(()=>!state.busy);
        assert.equal(await frame.locator('#workspace').isVisible(),false);
        assert.match(await frame.locator('#auth-note').textContent(),/reopen Model Router/i);
        assert.deepEqual(host.records.slice(start).filter(r=>r.path===scopedPath('catalog')).map(r=>r.status),[409]);
      }finally{await view.close();}
    });
    await t.test('an external portal revision during validation stops the conditional save',async()=>{
      const view=await openBridge(browser,host,env,{portal:{}}),gate=responseGate();
      try{
        const {frame,page}=view;
        await frame.locator('#model-status[data-tone="ready"]').waitFor();
        const start=host.records.length,previous=await read();
        host.options.holdCPAReply={path:scopedPath('validate'),method:'POST',gate};
        await frame.locator('#plugin-priority').fill('23');
        const pending=frame.locator('#save').click().then(()=>frame.waitForFunction(()=>!state.busy));
        try{
          await waitForHeldRequest(gate,pending);
          await page.evaluate(()=>window.changeRegistration());
        }finally{gate.release();}
        await pending;
        assert.deepEqual(host.records.slice(start).map(r=>[r.method,r.status]),[['POST',200]]);
        assert.equal((await read()).tag,previous.tag);
        assert.equal(await frame.locator('#plugin-priority').inputValue(),'23');
        assert.ok(await frame.evaluate(()=>!configETag&&state.dirty));
      }finally{delete host.options.holdCPAReply;await view.close();}
    });
    await t.test('a rejected portal session cannot retry with the saved key',async()=>{
      const view=await openBridge(browser,host,env,{portal:{}});
      try{
        const {frame}=view;
        await frame.locator('#model-status[data-tone="ready"]').waitFor();
        const before=host.records.length;
        host.options.reply={path:scopedPath('validate'),method:'POST',status:401,code:'unauthorized',once:true};
        await frame.locator('#plugin-priority').fill('29');
        await frame.locator('#save').click();
        await frame.locator('#auth-note').filter({hasText:/sign-in.*reopen/i}).waitFor();
        assert.equal(await frame.locator('#management-key').isVisible(),false);
        assert.equal(await frame.locator('#plugin-priority').inputValue(),'29');
        assert.ok(await frame.evaluate(()=>!configETag&&state.dirty));
        assert.equal((await managerAcross(frame,scopedLogical('catalog'))).ok,false);
        assert.deepEqual(host.records.slice(before).map(r=>[r.method,r.status]),[['POST',401]]);
      }finally{delete host.options.reply;await view.close();}
    });
    await t.test('a portal bound to a different plugin cannot fall back to a remembered key',async()=>{
      const before=host.attempts(),view=await openBridge(browser,host,env,{portal:{pluginId:'other'}});
      try{
        await view.frame.locator('#auth-note[data-tone="error"]').waitFor();
        assert.equal(await view.frame.locator('#management-key').isVisible(),false);
        assert.equal(host.attempts(),before);
      }finally{await view.close();}
    });
  }finally{await browser.close();}
});

test('Full Web frame verifies context, isolates credentials, and recovers explicitly', {skip:!bridgeEnabled,timeout:120000},async t=>{
  const env=dashboardEnvironment(),host=await bridgeHost(t,env);
  const browser=await chromium.launch({executablePath:env.executablePath,headless:true,args:['--no-sandbox','--disable-setuid-sandbox']});
  try{
    for(const mode of ['opaque','invalid-json','partial-prefix','bad-revision','nonverified','reserved-prefix','absent','cross']){
      await t.test(mode,async()=>{
        const before=host.attempts(),view=await openBridge(browser,host,env,{mode});
        try{
          await view.frame.locator('#auth-dock').waitFor({state:'visible'});
          const blocked=!['absent','cross'].includes(mode);
          if(blocked){
            assert.equal(await view.frame.locator('#connect').isDisabled(),true);
            assert.match(await view.frame.locator('#auth-note').innerText(),/reopen|upgrade/i);
            assert.ok(view.events.some(e=>e.family==='bridge' && e.outcome==='invalid_context' && e.level==='error'));
            assert.equal((await managerAcross(view.frame,scopedLogical('catalog'))).ok,false);
            checkPrivateEvents(view.events,[env.managementKey,reservedFixturePrefix]);
          }else assert.match(await view.frame.locator('#auth-title').textContent(),/CPAMC/i);
          assert.equal(host.attempts(),before,'untrusted, opaque and non-Manager sessions must not dispatch any management request');
        }finally{await view.close();}
      });
    }
    const invalidSessions=[{rememberPassword:false},{sessionMode:'direct'},{apiBase:host.origin},{sessionPanelBase:host.origin}];
    for(const session of invalidSessions){
      const before=host.records.length,view=await openBridge(browser,host,env,{session});
      try{
        await view.frame.locator('#auth-dock').waitFor({state:'visible'});
        assert.match(await view.frame.locator('#auth-title').textContent(),/Manager/i);
        await view.frame.locator('#management-key').fill(managerKey);
        assert.equal((await managerAcross(view.frame,scopedLogical('catalog'))).ok,false);
        assert.equal(host.records.length,before,'typing a key or unrelated saved state must not dispatch it');
        await view.frame.locator('#connect').click();
        await view.frame.locator('#model-status[data-tone="ready"]').waitFor();
        assert.ok(host.records.slice(before).every(r=>r.authorized && !r.cookie));
        const authenticated=host.records.length;await view.frame.goto(view.frame.url());
        await view.frame.locator('#auth-dock').waitFor({state:'visible'});
        assert.equal(host.records.length,authenticated,'manual credentials must not survive frame reload');
      }finally{await view.close();}
    }
    const view=await openBridge(browser,host,env,{session:{managementKey:'fixture-rejected'},edge:true});
    try{
      const {frame,events}=view;
      await frame.locator('#auth-note').filter({hasText:/reject/i}).waitFor();
      await frame.waitForFunction(()=>!document.getElementById('connect').disabled);
      assert.ok(events.some(e=>e.family==='bridge' && e.status===401 && e.level==='warning'));
      const before=host.records.length;
      assert.equal((await managerAcross(frame,scopedLogical('catalog'))).ok,false);
      assert.equal(host.records.length,before,'the rejected Manager key must not be retried automatically');
      await frame.locator('#management-key').fill(managerKey);
      await frame.locator('#connect').click();await frame.locator('#model-status[data-tone="ready"]').waitFor();
      assert.ok(host.records.slice(before).every(r=>r.authorized && r.cookie),'edge cookies require opted-in same-origin parent');
      const connected=host.records.length;
      await view.page.evaluate(()=>{const m=document.querySelector('#cpamp-routing-context');const data=JSON.parse(m.textContent);data.revision++;m.textContent=JSON.stringify(data);});
      assert.equal((await managerAcross(frame,scopedLogical('catalog'))).ok,false);
      assert.equal(host.records.length,connected,'a stale frame must stop before using credentials');
      assert.match(await frame.locator('#auth-note').innerText(),/reopen/i);
      checkPrivateEvents(events,[env.managementKey,'fixture-rejected']);
    }finally{await view.close();}
  }finally{await browser.close();}
});

test('registered bridge queries, scoped identity conflicts, and bounded console evidence', {skip:!bridgeEnabled,timeout:120000},async t=>{
  const env=dashboardEnvironment(),host=await bridgeHost(t,env);
  const browser=await chromium.launch({executablePath:env.executablePath,headless:true,args:['--no-sandbox','--disable-setuid-sandbox']});
  const prefs=scopedLogical('usage/preferences'), prefsURL=new URL(prefs,env.dashboardUrl);
  const realPrefs=async()=>{
    const r=await fetch(prefsURL,{headers:{Authorization:'Bearer '+env.managementKey},redirect:'error'});
    assert.equal(r.status,200);return r.json();
  };
  const put=data=>({method:'PUT',headers:{'Content-Type':'application/json'},body:JSON.stringify(data)});
  try{
    for(const [projection,cause] of [['generation','plugin_generation_mismatch'],['digest','plugin_artifact_mismatch']]){
      await t.test('real CPA GET conflict: '+cause,async()=>{
        const from=host.records.length;host.options.project=[projection];
        const view=await openBridge(browser,host,env);
        try{
          await view.frame.locator('#model-status[data-tone="ready"]').waitFor();
          const sent=host.records.slice(from), catalog=sent.filter(r=>r.path===scopedPath('catalog'));
          assert.deepEqual(catalog.map(r=>[r.status,r.cause]),[[409,cause],[200,undefined]]);
          assert.equal(sent.filter(r=>r.path===discoveryPath).length,2);
          const events=view.events.filter(e=>e.family==='bridge' && e.phase==='scoped' && e.path===scopedLogical('catalog'));
          const m=events.find(e=>e.status===409 && e.outcome===cause);
          assert.ok(m && m.level==='warning' && m.attempt===1 && Number.isSafeInteger(m.discovery_id));
          const related=events.filter(e=>e.operation_id===m.operation_id);
          assert.deepEqual(related.map(e=>[e.attempt,e.outcome]),[[1,'start'],[1,cause],[2,'start'],[2,'success']]);
          const recovered=related.at(-1);
          assert.ok(recovered.status===200 && recovered.discovery_id!==m.discovery_id);
          for(const e of related){
            assert.ok(e.mode==='bridge' && e.method==='GET' && e.context_revision===3 && e.auth_source==='remembered');
            assert.ok(e.api==='v8' && typeof e.elapsed_ms==='number' && e.elapsed_ms>=0 && typeof e.digest_present==='boolean');
          }
          assert.ok(view.events.some(e=>e.phase==='discovery'&&e.discovery_id===recovered.discovery_id&&e.outcome==='success'&&e.format==='management_routes'&&e.route_count===18));
          checkPrivateEvents(view.events,[env.managementKey]);
        }finally{await view.close();}
      });
      await t.test('real CPA write conflict requires a new explicit write: '+cause,async()=>{
        const view=await openBridge(browser,host,env,{session:{rememberPassword:false}});
        try{
          await view.frame.locator('#auth-dock').waitFor({state:'visible'});
          const previous=await realPrefs(), next={...previous,group_dimension:previous.group_dimension==='provider_model'?'router_model':'provider_model'};
          host.options.project=[projection];
          await view.activateRemembered();
          const from=host.records.length;
          assert.equal((await managerAcross(view.frame,prefs,put(next))).ok,false);
          const attempts=host.records.slice(from);
          assert.deepEqual(attempts.map(r=>[r.path,r.method,r.status]),[[discoveryPath,'GET',200],[scopedPath('usage/preferences'),'PUT',409]]);
          assert.equal(attempts.at(-1).cause,cause);
          assert.deepEqual(await realPrefs(),previous,'real preferences were not changed by the stale write');
          assert.ok((await managerAcross(view.frame,prefs,put(next))).ok,'explicit resubmission should use fresh registration');
          assert.equal((await realPrefs()).group_dimension,next.group_dimension);
          assert.deepEqual(host.records.slice(from+attempts.length).map(r=>[r.path,r.status]),[[discoveryPath,200],[scopedPath('usage/preferences'),200]]);
          checkPrivateEvents(view.events,[env.managementKey]);
        }finally{await view.close();}
      });
    }
    await t.test('a failed preference read warns through usage refreshes until reopening retries it',async()=>{
      const view=await openBridge(browser,host,env);
      try{
        const {page,frame}=view;
        await frame.locator('#model-status[data-tone="ready"]').waitFor();
        const previous=await realPrefs(),from=host.records.length;
        const path=scopedPath('usage/preferences');
        host.options.reply={path,method:'GET',status:503,code:'unavailable',once:true};
        const usage=frame.getByRole('tab',{name:'Usage tracking'});
        const warning=frame.locator('#usage-panel [role="alert"]');
        await usage.click();await waitForUsageReady(frame);
        assert.ok(await warning.isVisible(),'refresh hid the preference warning');
        assert.match(await warning.innerText(),/won’t be saved.*Reopen Usage tracking/i);
        const range=frame.locator('#usage-range');
        const refreshed=page.waitForResponse(r=>new URL(r.url()).pathname===fixtureBridge+scopedPath('usage/dashboard')&&r.ok());
        await range.selectOption(previous.time_range==='5h'?'7d':'5h');
        await refreshed;await waitForUsageReady(frame);
        assert.ok(await warning.isVisible());
        await frame.getByRole('tab',{name:'Configuration'}).click();
        await usage.click();await waitForUsageReady(frame);
        assert.equal(await warning.isVisible(),false);
        assert.equal(await range.inputValue(),previous.time_range);
        assert.deepEqual(host.records.slice(from).filter(r=>r.path===path).map(r=>[r.method,r.status]),[['GET',503],['GET',200]]);
        assert.deepEqual(await realPrefs(),previous);
      }finally{await view.close();}
    });
    await t.test('embedded activity and usage tabs persist preferences through the scoped bridge',async()=>{
      const view=await openBridge(browser,host,env);
      try{
        const {page,frame}=view;await frame.locator('#model-status[data-tone="ready"]').waitFor();
        const activity=page.waitForResponse(r=>new URL(r.url()).pathname===fixtureBridge+scopedPath('activity') && r.ok());
        await frame.getByRole('tab',{name:'Routing activity'}).click();await activity;
        await frame.getByRole('tab',{name:'Usage tracking'}).click();await waitForUsageReady(frame);
        const grouping=frame.locator('#group-dimension');
        const next=(await grouping.inputValue())==='router_model'?'provider_model':'router_model';
        const saved=page.waitForResponse(r=>new URL(r.url()).pathname===fixtureBridge+scopedPath('usage/preferences') && r.request().method()==='PUT' && r.ok());
        const refreshed=page.waitForResponse(r=>new URL(r.url()).pathname===fixtureBridge+scopedPath('usage/groups') && r.request().method()==='GET' && r.ok());
        await grouping.selectOption(next);
        await Promise.all([saved,refreshed]);
        assert.equal((await realPrefs()).group_dimension,next);
        await frame.goto(frame.url());await frame.locator('#model-status[data-tone="ready"]').waitFor();
        await frame.getByRole('tab',{name:'Usage tracking'}).click();await waitForUsageReady(frame);
        assert.equal(await grouping.inputValue(),next);checkPrivateEvents(view.events,[env.managementKey]);
      }finally{await view.close();}
    });
    await t.test('concurrent stale GETs each retry once on the same newer discovery',async()=>{
      const view=await openBridge(browser,host,env,{session:{rememberPassword:false}}), late=responseGate();
      let first;
      try{
        const {frame,events}=view, activity=scopedLogical('activity'), from=host.records.length;
        await frame.locator('#auth-dock').waitFor({state:'visible'});
        await view.activateRemembered();
        host.options.project=['generation'];
        host.options.holdCPAReply={path:scopedPath('usage/preferences'),method:'GET',gate:late};
        first=managerAcross(frame,prefs);
        await waitForHeldRequest(late,first);
        // Let the second stale response trigger discovery while the first response is still held.
        assert.ok((await managerAcross(frame,activity)).ok);
        late.release();
        assert.ok((await first).ok,'the older response must reuse the newer discovery');
        const sent=host.records.slice(from);
        const discoveries=events.filter(e=>e.phase==='discovery' && e.outcome==='success').map(e=>e.discovery_id);
        assert.equal(sent.filter(r=>r.path===discoveryPath).length,2);
        assert.equal(discoveries.length,2);
        assert.ok(discoveries.every(Number.isSafeInteger) && discoveries[0]!==discoveries[1]);
        for(const suffix of ['usage/preferences','activity']){
          assert.deepEqual(sent.filter(r=>r.path===scopedPath(suffix)).map(r=>[r.method,r.status,r.cause]),
            [['GET',409,'plugin_generation_mismatch'],['GET',200,undefined]]);
          const trace=events.filter(e=>e.phase==='scoped' && e.path===scopedLogical(suffix));
          const starts=trace.filter(e=>e.outcome==='start');
          assert.deepEqual(starts.map(e=>[e.attempt,e.discovery_id]),[[1,discoveries[0]],[2,discoveries[1]]]);
          assert.equal(starts[0].operation_id,starts[1].operation_id);
          assert.ok(trace.some(e=>e.outcome==='success' && e.attempt===2 && e.discovery_id===discoveries[1]));
        }
        assert.equal(sent.length,6);
        checkPrivateEvents(events,[env.managementKey]);
      }finally{
        late.release();delete host.options.project;delete host.options.holdCPAReply;
        const settled=first?.catch(()=>{});await view.close();await settled;
      }
    });
    await t.test('two stale identities exhaust GET recovery with persistent registration guidance',async()=>{
      const from=host.records.length;host.options.project=['generation','digest'];
      const view=await openBridge(browser,host,env);
      try{
        const {frame,events}=view;
        await frame.waitForFunction(()=>!state.busy);
        await frame.locator('#auth-note[data-tone="error"]').filter({hasText:/check.*registered.*reload/i}).waitFor({state:'visible'});
        assert.equal(await frame.locator('#workspace').isVisible(),false);
        const sent=host.records.slice(from), catalog=sent.filter(r=>r.path===scopedPath('catalog'));
        assert.equal(sent.filter(r=>r.path===discoveryPath).length,2);
        assert.deepEqual(catalog.map(r=>[r.status,r.cause]),[[409,'plugin_generation_mismatch'],[409,'plugin_artifact_mismatch']]);
        const warnings=events.filter(e=>e.family==='bridge' && e.path===scopedLogical('catalog') && e.level==='warning');
        assert.deepEqual(warnings.map(e=>[e.attempt,e.status,e.outcome]),[
          [1,409,'plugin_generation_mismatch'],[2,409,'plugin_artifact_mismatch'],
        ]);
        assert.ok(warnings[0].operation_id===warnings[1].operation_id && warnings[0].discovery_id!==warnings[1].discovery_id);
        await frame.locator('#connect').click();
        await frame.locator('#model-status[data-tone="ready"]').waitFor();
        assert.deepEqual(host.records.slice(from).filter(r=>r.path===scopedPath('catalog')).map(r=>r.status),[409,409,200],
          'a third attempt is permitted only after manual reconnection');
        checkPrivateEvents(events,[env.managementKey]);
      }finally{delete host.options.project;await view.close();}
    });
    await t.test('a terminal discovery failure reports its own status, not the prior 409',async()=>{
      const from=host.records.length;
      Object.assign(host.options,{project:['generation'],failRediscovery:true});
      const view=await openBridge(browser,host,env);
      try{
        const {frame,events}=view, catalog=scopedLogical('catalog');
        await frame.waitForFunction(()=>!state.busy && document.querySelector('#auth-note').dataset.tone==='error');
        assert.equal(await frame.locator('#workspace').isVisible(),false);
        assert.deepEqual(host.records.slice(from).filter(r=>r.path===discoveryPath || r.path===scopedPath('catalog'))
          .map(r=>[r.path,r.status]),[[discoveryPath,200],[scopedPath('catalog'),409],[discoveryPath,404]]);
        const stale=events.find(e=>e.family==='bridge' && e.path===catalog && e.level==='warning' && e.outcome==='plugin_generation_mismatch');
        const failed=events.find(e=>e.family==='bridge' && e.phase==='discovery' && e.outcome==='discovery_unavailable');
        const config=events.find(e=>e.family==='config' && e.phase==='catalog' && e.outcome==='not_completed');
        assert.ok(stale && stale.attempt===1 && stale.status===409);
        assert.ok(failed && failed.attempt===2 && failed.status===404 && failed.discovery_id!==stale.discovery_id);
        assert.ok(config && config.status===404 && config.attempt===2 && config.discovery_id===failed.discovery_id &&
          config.operation_id===failed.operation_id && config.operation_id===stale.operation_id);
        checkPrivateEvents(events,[env.managementKey]);
      }finally{delete host.options.project;delete host.options.failRediscovery;delete host.options.reply;await view.close();}
    });
    await t.test('an aborted waiter does not cancel another; activity, preferences and pricing reuse discovery',async()=>{
      const view=await openBridge(browser,host,env,{session:{rememberPassword:false}});
      const gate=responseGate();
      try{
        await view.frame.locator('#auth-dock').waitFor({state:'visible'});await view.activateRemembered();
        host.options.gate=gate;
        const from=host.records.length;
        const results=view.frame.evaluate(async({catalog,activity})=>{
          const ctrl=new AbortController();window.cancelFixtureWaiter=()=>ctrl.abort();
          const first=requestManagementJSON(catalog,{signal:ctrl.signal}).then(()=>false,e=>e.name==='AbortError');
          const second=requestManagementJSON(activity+'?view=history&probe=needle%2Fliteral+value').then(()=>true,()=>false);
          try{return await Promise.all([first,second]);}finally{delete window.cancelFixtureWaiter;}
        },{catalog:scopedLogical('catalog'),activity:scopedLogical('activity')});
        await waitForHeldRequest(gate,results);
        await view.frame.evaluate(()=>window.cancelFixtureWaiter());gate.release();
        assert.deepEqual(await results,[true,true]);
        assert.deepEqual(host.records.slice(from).map(r=>r.path),[discoveryPath,scopedPath('activity')]);
        assert.ok(host.records.at(-1).rawQuery);
        const prices=scopedLogical('usage/prices'), book=await managerAcross(view.frame,prices);
        assert.ok(book.ok);
        const writes=host.attempts();
        const conflict=await managerAcross(view.frame,prices,put({revision:book.value.revision+1,prices:book.value.prices,sync_settings:book.value.sync_settings}));
        assert.equal(conflict.ok,false);
        assert.equal(host.records.at(-1).cause,'revision_conflict','price conflicts are not identity conflicts');
        assert.equal(host.attempts(),writes+1,'a real stale price-book write must not be replayed');
        assert.ok(view.events.some(e=>e.path===prices && e.method==='PUT' && e.status===409 && e.outcome==='pricing_conflict'));
        assert.ok((await managerAcross(view.frame,prefs)).ok);
        assert.equal(host.records.slice(from).filter(r=>r.path===discoveryPath).length,1);
        checkPrivateEvents(view.events,[env.managementKey]);
      }finally{gate.release();delete host.options.gate;await view.close();}
    });
    await t.test('only revision conflicts on pricing mutations receive stale-price guidance',async()=>{
      const view=await openBridge(browser,host,env);
      try{
        const {frame,events}=view;
        await frame.locator('#model-status[data-tone="ready"]').waitFor();
        for(const [suffix,method,code,cause] of [
          ['usage/prices','PUT','plugin_fused','registration_unavailable'],
          ['usage/prices/sync','POST','plugin_fused','registration_unavailable'],
          ['usage/prices/sync','POST','sync_in_progress','conflict'],
          ['usage/prices/sync','POST','revision_conflict','pricing_conflict'],
          ['usage/prices','GET','revision_conflict','conflict'],
          ['usage/preferences','PUT','revision_conflict','conflict'],
        ]){
          delete host.options.reply;
          assert.ok((await managerAcross(frame,prefs)).ok);
          const path=scopedPath(suffix), logical=scopedLogical(suffix), start=host.records.length, previous=events.length;
          host.options.reply={path,method,status:409,code};
          assert.equal((await managerAcross(frame,logical,method==='GET'?{}:{...put({}),method})).ok,false);
          assert.deepEqual(host.records.slice(start).map(r=>[r.path,r.method,r.status,r.cause]),[[path,method,409,code]]);
          const outcome=events.slice(previous).filter(e=>e.family==='bridge' && e.path===logical && e.status===409);
          assert.deepEqual(outcome.map(e=>[e.level,e.outcome,e.attempt]),[['warning',cause,1]]);
          if(cause==='registration_unavailable'){
            await frame.locator('#auth-note[data-tone="error"]').filter({hasText:/check.*registered.*reload/i}).waitFor({state:'visible'});
          }
        }
        checkPrivateEvents(events,[env.managementKey]);
      }finally{delete host.options.reply;await view.close();}
    });
    await t.test('a cache-only refresh preserves a confirmed scoped write without accepting an obsolete write 401',async()=>{
      const view=await openBridge(browser,host,env), confirmed=responseGate(), obsolete=responseGate();
      const pending=[];
      try{
        const {frame,events}=view, path=scopedPath('usage/preferences'), activity=scopedPath('activity');
        await frame.locator('#model-status[data-tone="ready"]').waitFor();
        const previous=await realPrefs();
        const next={...previous,group_dimension:previous.group_dimension==='router_model'?'provider_model':'router_model'};
        const from=host.records.length;
        host.options.holdCPAReply={path,method:'PUT',gate:confirmed};
        const write=managerAcross(frame,prefs,put(next));pending.push(write);
        await waitForHeldRequest(confirmed,write);
        assert.equal((await realPrefs()).group_dimension,next.group_dimension,'CPA committed the write before refreshing discovery');
        host.options.reply={path,method:'PUT',status:401,code:'unauthorized',gate:obsolete,once:true};
        const rejected=managerAcross(frame,prefs,put(previous));pending.push(rejected);
        await waitForHeldRequest(obsolete,rejected);
        host.options.reply={path:activity,method:'GET',status:409,code:'plugin_generation_mismatch',once:true};
        assert.ok((await managerAcross(frame,scopedLogical('activity'))).ok);
        const discoveries=events.filter(e=>e.phase==='discovery' && e.outcome==='success');
        assert.equal(discoveries.length,2);
        assert.notEqual(discoveries[0].discovery_id,discoveries[1].discovery_id);
        assert.equal(discoveries[0].generation,discoveries[1].generation);
        assert.ok(discoveries.every(e=>e.auth_source==='remembered'));
        confirmed.release();obsolete.release();
        const [accepted,denied]=await Promise.all(pending);
        assert.ok(accepted.ok && accepted.value?.group_dimension===next.group_dimension,'the browser must acknowledge the committed write');
        assert.equal(denied.ok,false);
        assert.equal(await frame.locator('#auth-dock').isVisible(),false);
        const current=await managerAcross(frame,prefs);
        assert.ok(current.ok && current.value.group_dimension===next.group_dimension);
        assert.deepEqual(host.records.slice(from).map(r=>[r.path,r.method,r.status]),[
          [path,'PUT',200],[path,'PUT',401],[activity,'GET',409],[discoveryPath,'GET',200],[activity,'GET',200],[path,'GET',200],
        ],'neither write is replayed; the key and refreshed cache remain usable');
        checkPrivateEvents(events,[env.managementKey]);
      }finally{
        confirmed.release();obsolete.release();delete host.options.reply;delete host.options.holdCPAReply;
        const settled=Promise.allSettled(pending);await view.close();await settled;
      }
    });
    await t.test('a late 401 on a replaced registration cannot reject the current key',async()=>{
      const view=await openBridge(browser,host,env), gate=responseGate();
      let pending;
      try{
        const {frame,events}=view;
        await frame.locator('#model-status[data-tone="ready"]').waitFor();
        const original=events.find(e=>e.phase==='discovery' && e.outcome==='success')?.discovery_id;
        assert.ok(Number.isSafeInteger(original));
        const path=scopedPath('usage/preferences'), unauthorized={path,method:'GET',status:401,code:'unauthorized'};
        const heldIndex=host.records.length;
        host.options.reply={...unauthorized,gate};
        pending=managerAcross(frame,prefs);
        await waitForHeldRequest(gate,pending);
        delete host.options.reply;

        // A real conditional write and the next read establish a new registration under the same key.
        const priority=frame.locator('#plugin-priority');
        await priority.fill((await priority.inputValue())==='17'?'18':'17');
        await frame.locator('#save').click();
        await frame.waitForFunction(()=>document.querySelector('#save-state').textContent==='Saved in CPA');
        assert.ok((await managerAcross(frame,scopedLogical('catalog'))).ok);
        const replacement=events.filter(e=>e.phase==='discovery' && e.outcome==='success').at(-1)?.discovery_id;
        assert.ok(Number.isSafeInteger(replacement) && replacement!==original);

        const from=host.records.length;
        gate.release();
        assert.equal((await pending).ok,false);
        assert.equal(host.records[heldIndex].status,401);
        assert.ok(events.some(e=>e.path===prefs && e.discovery_id===original && e.outcome==='session_changed'));
        assert.equal(await frame.locator('#auth-dock').isVisible(),false);
        assert.ok((await managerAcross(frame,prefs)).ok);
        assert.deepEqual(host.records.slice(from).map(r=>[r.path,r.status]),[[path,200]],
          'obsolete response may not replay, clear the current key or invalidate the new discovery');
        assert.ok(events.some(e=>e.path===prefs && e.discovery_id===replacement && e.cache==='hit' && e.outcome==='success'));

        host.options.reply=unauthorized;
        assert.equal((await managerAcross(frame,prefs)).ok,false);
        delete host.options.reply;
        await frame.locator('#auth-note').filter({hasText:/reject/i}).waitFor({state:'visible'});
        assert.ok(events.some(e=>e.path===prefs && e.discovery_id===replacement && e.status===401 && e.outcome==='unauthorized'));
        const rejected=host.attempts();
        assert.equal((await managerAcross(frame,prefs)).ok,false);
        assert.equal(host.attempts(),rejected,'a 401 on the active registration must stop automatic use of the current key');
        checkPrivateEvents(events,[env.managementKey]);
      }finally{
        gate.release();delete host.options.reply;
        const settled=pending?.catch(()=>{});
        await view.close();await settled;
      }
    });
    await t.test('discovery completing after reconnect cannot replace the active discovery',async()=>{
      const view=await openBridge(browser,host,env,{session:{rememberPassword:false}}), gate=responseGate();
      let pending;
      try{
        const {frame,events}=view;
        await frame.locator('#auth-dock').waitFor({state:'visible'});
        await view.activateRemembered();
        host.options.gate=gate;
        pending=managerAcross(frame,scopedLogical('catalog'));
        await waitForHeldRequest(gate,pending);
        await frame.locator('#management-key').fill(managerKey);
        await frame.locator('#connect').click();
        await frame.locator('#model-status[data-tone="ready"]').waitFor();
        const active=events.find(e=>e.phase==='discovery' && e.outcome==='success');
        assert.ok(active && active.auth_source==='manual' && Number.isSafeInteger(active.discovery_id));
        const count=host.records.length;
        gate.release();
        assert.equal((await pending).ok,false);
        assert.ok(events.some(e=>e.phase==='discovery' && e.discovery_id!==active.discovery_id && e.outcome==='session_changed'));
        assert.ok((await managerAcross(frame,prefs)).ok);
        assert.deepEqual(host.records.slice(count).map(r=>[r.path,r.status]),[[scopedPath('usage/preferences'),200]]);
        assert.ok(events.some(e=>e.path===prefs && e.discovery_id===active.discovery_id && e.auth_source==='manual' && e.cache==='hit'));
        checkPrivateEvents(events,[env.managementKey]);
      }finally{
        gate.release();delete host.options.gate;
        const settled=pending?.catch(()=>{});
        await view.close();await settled;
      }
    });
  }finally{await browser.close();}
});

test('Full Web contract errors persist; a catalog-only failure is nonfatal', {skip:!bridgeEnabled,timeout:120000},async t=>{
  const env=dashboardEnvironment(),host=await bridgeHost(t,env);
  const browser=await chromium.launch({executablePath:env.executablePath,headless:true,args:['--no-sandbox','--disable-setuid-sandbox']});
  const fault=(path,status,code)=>({reply:{path,method:'GET',status,code}});
  try{
    for(const [label,options,cause] of [
      ['configuration access denied',fault(configPath,403,'forbidden'),'config_unavailable'],
      ['configuration endpoint missing',fault(configPath,404,'unavailable'),'config_unavailable'],
      ['configuration endpoint withdrawn',fault(configPath,410,'gone'),'config_unavailable'],
      ['configuration host unavailable',fault(configPath,503,'upstream_unavailable'),'config_unavailable'],
      ['discovery endpoint missing',fault(discoveryPath,404,'unavailable'),'discovery_unavailable'],
      ['catalog not registered',{project:['missing-route']},'route_not_registered'],
      ['catalog access denied',fault(scopedPath('catalog'),403,'forbidden'),'scoped_access_denied'],
      ['catalog bridge unavailable',fault(scopedPath('catalog'),503,'upstream_unavailable'),'catalog_bridge_unavailable'],
      ['catalog redirects',{redirect:scopedPath('catalog')},'request_failed'],
      ['catalog no longer registered on the host',fault(scopedPath('catalog'),404,'plugin_route_not_found'),'route_not_registered'],
      ['catalog plugin fused',fault(scopedPath('catalog'),409,'plugin_fused'),'registration_unavailable'],
      ['catalog registration owner changed',fault(scopedPath('catalog'),409,'plugin_route_owner_mismatch'),'registration_unavailable'],
      ...headerFailures.map(code=>['catalog registration headers: '+code,fault(scopedPath('catalog'),400,code),'identity_headers_rejected']),
      ['configuration redirects',{redirect:configPath},'request_failed'],
      ['catalog-only error',fault(scopedPath('catalog'),503,'catalog_unavailable'),'host_error'],
    ])await t.test(label,async()=>{
      const from=host.records.length;Object.assign(host.options,options);
      const view=await openBridge(browser,host,env);
      try{
        const {frame,events}=view;
        if(label==='catalog-only error'){
          await frame.locator('#workspace').waitFor({state:'visible'});await frame.locator('#model-status[data-tone="error"]').waitFor();
          assert.equal(await frame.locator('#auth-dock').isVisible(),false);
        }else{
          await frame.locator('#auth-dock').waitFor({state:'visible'});
          await frame.waitForFunction(()=>!state.busy && document.querySelector('#auth-note').dataset.tone==='error');
          assert.equal(await frame.locator('#workspace').isVisible(),false);
          const guidance=cause==='identity_headers_rejected'?headerGuidance:options.reply?.status===403?/check CPAMP Manager and edge access.*reload/i:
            cause==='registration_unavailable'?/check.*registered.*reload/i:/check|reload|reopen/i;
          assert.match(await frame.locator('#auth-note').innerText(),guidance);
        }
        const primary=events.filter(e=>e.family==='bridge' && e.outcome===cause && ['error','warning'].includes(e.level));
        assert.equal(primary.length,1,'one bounded failure at its responsible layer');
        if(label==='catalog not registered')assert.ok(host.records.slice(from).every(r=>r.path!==scopedPath('catalog')));
        if(options.reply){
          const {path,status,code}=options.reply;
          assert.deepEqual(host.records.slice(from).filter(r=>r.path===path).map(r=>[r.status,r.cause]),[[status,code]]);
          assert.equal(primary[0].status,status);
        }
        if(options.reply?.path===discoveryPath || options.reply?.status===403 || cause==='registration_unavailable'){
          const {path,status}=options.reply;
          delete host.options.reply;await frame.locator('#connect').click();
          await frame.locator('#model-status[data-tone="ready"]').waitFor();
          assert.deepEqual(host.records.slice(from).filter(r=>r.path===path).map(r=>[r.status,r.authorized]),[[status,true],[200,true]],
            'recovery must use the same Manager session without replaying the failing request');
          if(cause==='registration_unavailable')assert.equal(host.records.slice(from).filter(r=>r.path===discoveryPath).length,2);
          assert.ok(events.some(e=>e.family==='bridge' && e.phase==='discovery' && e.outcome==='success'));
        }
        checkPrivateEvents(events,[env.managementKey]);
      }finally{delete host.options.reply;delete host.options.project;delete host.options.redirect;await view.close();}
    });
  }finally{await browser.close();}
});
