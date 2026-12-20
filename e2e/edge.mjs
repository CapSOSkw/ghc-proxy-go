import assert from 'node:assert/strict';
import { mkdir } from 'node:fs/promises';
import { fileURLToPath } from 'node:url';
import { chromium } from 'playwright';
import { expect } from 'playwright/test';

const [, , proxyURL, fakeURL] = process.argv;
const origins = [proxyURL, fakeURL].map(value => {
  const url = new URL(value);
  assert.equal(url.protocol, 'http:');
  assert.equal(url.hostname, '127.0.0.1');
  assert.ok(url.port && !['8313', '8315', '8318'].includes(url.port));
  return url.origin;
});
const artifacts = new URL('./artifacts/', import.meta.url);
await mkdir(artifacts, { recursive: true });

const browser = await chromium.launch({ channel: 'msedge', headless: true });
try {
  console.log('Microsoft Edge (msedge)', browser.version());
  const context = await browser.newContext({
    viewport: { width: 1280, height: 900 },
    deviceScaleFactor: 1,
    locale: 'en-US',
    timezoneId: 'UTC',
    serviceWorkers: 'block',
  });
  await context.route('**/*', route =>
    origins.includes(new URL(route.request().url()).origin) ? route.continue() : route.abort());
  const errors = [];
  context.on('page', page => page.on('pageerror', error => errors.push(error.message)));
  const page = await context.newPage();
  page.setDefaultTimeout(12_000);

  async function capture(phase) {
    for (const [name, width, height] of [['desktop', 1280, 900], ['mobile', 390, 844]]) {
      await page.setViewportSize({ width, height });
      await expect.poll(() => page.evaluate(() => ({
        width: innerWidth, overflow: document.documentElement.scrollWidth > innerWidth,
      }))).toEqual({ width, overflow: false });
      const file = `edge-${phase}-${name}-${width}.png`;
      await page.screenshot({ path: fileURLToPath(new URL(file, artifacts)), fullPage: true });
      console.log(`Screenshot e2e/artifacts/${file}`);
    }
    await page.setViewportSize({ width: 1280, height: 900 });
  }

  const state = page.locator('#state');
  const models = page.getByRole('table', { name: 'Models', exact: true });
  await page.goto(proxyURL);
  await expect(page.getByRole('heading', { name: 'ghc-proxy-go' })).toBeVisible();
  await expect(state).toHaveText('Signed out');
  await expect(models).toContainText('Sign in to load models.');
  console.log('PASS dashboard loads signed out with an empty model table');

  await page.getByRole('button', { name: 'Sign in with GitHub' }).click();
  const code = page.locator('#code');
  await expect(code).toHaveText('E2E-ONLY', { timeout: 12_000 });
  await expect(code).toBeVisible();
  const verify = page.getByRole('link', { name: 'Open GitHub' });
  await expect(verify).toHaveAttribute('href', fakeURL + '/verify');
  await capture('device-code');
  const opened = page.waitForEvent('popup');
  await verify.click();
  const popup = await opened;
  await popup.getByRole('textbox', { name: 'Device code' }).fill(await code.innerText());
  await popup.getByRole('button', { name: 'Authorize' }).click();
  await expect(popup.locator('body')).toHaveText('Device approved');
  await popup.close();
  await expect(state).toHaveText('Signed in', { timeout: 12_000 });
  await expect(code).toBeHidden();
  console.log('PASS public user code displayed; approval in the local fake GitHub tab completed sign-in');

  for (const model of ['gpt-e2e-chat', 'gpt-6.3-astra', 'claude-e2e']) {
    await expect(models.getByRole('cell', { name: model, exact: true })).toBeVisible();
  }
  await expect(models.getByRole('cell', { name: 'gpt-e2e-refresh', exact: true })).toHaveCount(0);
  const refresh = page.waitForResponse(response =>
    response.url() === proxyURL + '/v1/models/full/refresh' && response.request().method() === 'POST');
  await page.getByRole('button', { name: 'Refresh models' }).click();
  assert.equal((await refresh).status(), 200);
  await expect(models.getByRole('cell', { name: 'gpt-e2e-refresh', exact: true })).toBeVisible();
  console.log('PASS automatic model list and manual refresh (fourth model appears only after refresh)');

  // Generate real completions from the dashboard origin. No client API key is
  // supplied, so this also verifies the product's same-origin browser allowance.
  const messages = [{ role: 'user', content: 'synthetic browser prompt' }];
  for (const [path, payload, model, input, output] of [
    ['/v1/chat/completions', { model: 'gpt-e2e-chat', messages }, 'gpt-e2e-chat', 11, 7],
    ['/v1/responses', { model: 'gpt-6.3-astra', input: 'synthetic browser prompt' }, 'gpt-6.3-astra', 21, 9],
    ['/v1/messages', { model: 'claude-e2e', messages, max_tokens: 64 }, 'claude-e2e', 31, 11],
  ]) {
    const status = await page.evaluate(async ({ path, payload }) => {
      const response = await fetch(path, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(payload),
      });
      await response.json();
      return response.status;
    }, { path, payload });
    assert.equal(status, 200, path);
    const row = page.locator('#recent tr').filter({
      has: page.getByRole('cell', { name: path, exact: true }),
    });
    await expect(row.getByRole('cell').nth(2)).toHaveText(model);
    await expect(row.getByRole('cell').nth(3)).toHaveText('200');
    await expect(row.getByRole('cell').nth(5)).toHaveText(String(input));
    await expect(row.getByRole('cell').nth(6)).toHaveText(String(output));
  }
  console.log('PASS recent requests show all three routes with the fake usage counts');

  await page.getByLabel('Configuration file').selectOption('codex-catalog');
  await page.getByRole('button', { name: 'Preview', exact: true }).click();
  const preview = page.locator('#content');
  await expect(preview).toBeVisible();
  const catalog = JSON.parse(await preview.innerText());
  assert.deepEqual(catalog.models.map(model => model.slug), ['gpt-6.3-astra', 'gpt-e2e-refresh']);
  assert.ok(catalog.models[0].shell_type);
  console.log('PASS Codex catalog preview is JSON with both Responses models');
  await capture('dashboard');
  assert.deepEqual(errors, [], 'uncaught page errors');
} finally {
  await browser.close();
}
