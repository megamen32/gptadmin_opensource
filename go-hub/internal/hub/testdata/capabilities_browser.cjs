const { chromium } = require('playwright');
const assert = require('node:assert/strict');

(async () => {
  const browser = await chromium.launch({ executablePath: process.env.CHROMIUM });
  try {
    const page = await browser.newPage({ ignoreHTTPSErrors: true });
    page.setDefaultTimeout(10000);
    await page.goto(process.env.QA_URL + '/');
    await page.locator('input[name=password]').fill('synthetic-login');
    await page.locator('input[name=password]').press('Enter');
    await page.getByRole('link', { name: 'Настройки', exact: true }).click();
    await page.getByRole('heading', { name: 'Возможности', exact: true }).waitFor();
    for (const name of ['Browser Use', 'Computer Use', 'Secrets', 'Memory', 'Cloud OS', 'GPT-Approval для macOS', 'iPhone MCP']) await page.getByText(name, { exact: true }).waitFor();
    await page.getByLabel('Memory поставщик').selectOption('GrepMesh');
    const saved = page.waitForResponse(r => r.url().endsWith('/admin/api/settings') && r.request().method() === 'PUT');
    await page.getByRole('button', { name: 'Сохранить настройки' }).click();
    assert.equal((await saved).status(), 200);
    await page.reload();
    await page.waitForFunction(() => document.querySelector('[aria-label="Memory поставщик"]')?.value === 'GrepMesh');
    await page.getByLabel('Область настроек').selectOption({ label: 'QA machine' });
    assert.equal(await page.getByLabel('Memory поставщик').inputValue(), 'inherit');
    await page.getByLabel('Memory поставщик').selectOption('disabled');
    const savedOverride = page.waitForResponse(r => r.url().endsWith('/admin/api/settings') && r.request().method() === 'PUT');
    await page.getByRole('button', { name: 'Сохранить настройки' }).click();
    assert.equal((await savedOverride).status(), 200);
    await page.reload();
    await page.getByLabel('Область настроек').selectOption({ label: 'QA machine' });
    assert.equal(await page.getByLabel('Memory поставщик').inputValue(), 'disabled');
    console.log('Isolated browser: catalog, global Memory choice and machine override persist.');
  } finally { await browser.close(); }
})().catch(err => { console.error(err); process.exitCode = 1; });
