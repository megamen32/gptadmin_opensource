const { chromium, request } = require('playwright');
const assert = require('node:assert/strict');
const origin = process.env.QA_URL;
const endpoint = origin + '/admin/api/secrets';
const marker = 'synthetic-vault-value';

async function main() {
  const browser = await chromium.launch({ executablePath: process.env.CHROMIUM });
  const api = await request.newContext({ ignoreHTTPSErrors: true });
  const checks = [];
  try {
    const page = await browser.newPage({ ignoreHTTPSErrors: true });
    page.setDefaultTimeout(6000);
    const button = name => page.getByRole('button', { name, exact: true });
    page.on('console', message => checks.push(Promise.resolve(!message.text().includes(marker))));
    page.on('response', res => {
      if (res.url() === endpoint) checks.push(res.text().then(text =>
        res.headers()['cache-control'] === 'no-store' && !text.includes(marker)));
    });
    for (const headers of [{}, { Authorization: 'Bearer ' + process.env.QA_CLIENT }]) {
      const denied = await api.post(endpoint, { headers: { Origin: origin, ...headers }, data: { action: 'list' } });
      assert.equal(denied.status(), 403);
    }
    await page.goto(origin + '/');
    await page.locator('input[name=password]').fill('synthetic-login');
    await page.locator('input[name=password]').press('Enter');
    await page.getByRole('link', { name: 'Секреты', exact: true }).click();
    await button('Добавить секрет').waitFor();
    const csrf = await page.request.post(endpoint, { headers: { Origin: 'https://other.invalid' }, data: { action: 'list' } });
    assert.equal(csrf.status(), 403);
    for (const name of ['Red','Blue']) {
      await page.getByLabel('Новый набор').fill(name);
      await button('Создать набор').click();
      await page.locator('div').filter({has:button('Удалить набор')}).filter({hasText:new RegExp('^'+name+' ')}).first().waitFor();
    }
    const change = async (label, selection, instruction) => {
      await page.getByRole('link',{name:'Подключения',exact:true}).first().click();
      await page.locator('.v2-connection-row').filter({hasText:label}).click();
      const chooser = page.locator('select[name=secret_set]');
      await chooser.selectOption({label:selection});
      await page.getByLabel('Профиль инструкций').selectOption(instruction);
      page.once('dialog',d=>d.accept());
      const saved = page.waitForResponse(r=>r.url()===endpoint && r.request().postDataJSON().action==='bind');
      await button('Сохранить профили').click();
      assert.equal((await saved).status(),200);
      await Promise.all(checks);
      await page.reload();
      await chooser.waitFor();
      assert.equal(await chooser.locator('option:checked').innerText(),selection);
      assert.equal(await page.getByLabel('Профиль инструкций').inputValue(),instruction);
      await page.getByRole('link',{name:'Секреты',exact:true}).click();
    };
    await change('QA-Alice','Red + общие','qa-rules');
    await change('QA-Bob','Blue + общие','default');
    const rpc = async (token,name,args) => (await api.post(origin+'/mcp',{headers:{Authorization:'Bearer '+token},data:{jsonrpc:'2.0',id:1,method:'tools/call',params:{name,arguments:args}}})).text();
    for (const token of [process.env.QA_CLIENT,process.env.QA_OTHER]) {
      const rules = await rpc(token,'schema',{target:'hub',detail:'full'});
      assert.equal(rules.includes('Independent QA instructions'),token===process.env.QA_CLIENT);
    }
    for (const scope of ['Red','both','shared']) {
      await button('Добавить секрет').click();
      await page.getByLabel('Имя', { exact: true }).fill('QA-demo');
      const select = page.getByLabel('Кому доступен');
      assert.equal(await select.inputValue(), '');
      await select.selectOption(scope==='shared'?'shared':scope==='both'?[{label:'Red'},{label:'Blue'}]:{label:'Red'});
      await page.getByLabel('Аккаунт').fill('qa-account');
      for (const suffix of ['first', 'second']) {
        if (suffix === 'second') await button('Заменить').click();
        const field = page.getByLabel('Новое значение');
        assert.equal(await field.getAttribute('type'), 'password');
        await field.fill(marker + suffix);
        page.once('dialog', d => d.accept());
        await button('Сохранить').click();
        await field.waitFor({ state: 'detached' });
        assert.ok((await Promise.all(checks)).every(Boolean));
        await page.reload();
        await page.getByText('QA-demo', { exact: true }).waitFor();
        await page.locator('article').getByText(scope === 'shared' ? 'Общий для разрешённых профилей' : /Наборы: .*Red/).waitFor();
        assert.ok(!(await page.content()).includes(marker));
        assert.ok(!(await page.evaluate(() => JSON.stringify([localStorage, sessionStorage]))).includes(marker));
        const response = await api.post(origin + '/mcp', {
          headers: { Authorization: 'Bearer ' + process.env.QA_CLIENT },
          data: { jsonrpc: '2.0', id: 1, method: 'tools/call', params: { name: 'secret_status', arguments: { name: 'QA-demo' } } },
        });
        const body = await response.text();
        assert.ok(body.includes('QA-demo') && body.includes('ready') && !body.includes(marker));
        const other = await rpc(process.env.QA_OTHER,'secret_status',{name:'QA-demo'});
        assert.equal(other.includes('QA-demo'),scope!=='Red');
      }
      if(scope==='Red'){
        await button('Изменить').click();
        await page.getByLabel('Имя', { exact: true }).fill('QA-edited');
        await page.getByLabel('Кому доступен').selectOption({label:'Blue'});
        page.once('dialog', d => d.accept());
        await button('Сохранить').click();
        await page.getByText('QA-edited', { exact: true }).waitFor();
        assert.ok(!(await rpc(process.env.QA_CLIENT,'secret_status',{name:'QA-edited'})).includes('QA-edited'));
        assert.ok((await rpc(process.env.QA_OTHER,'secret_status',{name:'QA-edited'})).includes('QA-edited'));
        await button('Изменить').click();
        await page.getByLabel('Кому доступен').selectOption([{label:'Red'},{label:'Blue'}]);
        page.once('dialog', d => d.accept());
        await button('Сохранить').click();
        await page.getByText('QA-edited', { exact: true }).waitFor();
        assert.ok((await rpc(process.env.QA_CLIENT,'secret_status',{name:'QA-edited'})).includes('QA-edited'));
        assert.ok((await rpc(process.env.QA_OTHER,'secret_status',{name:'QA-edited'})).includes('QA-edited'));
        await button('Изменить').click();
        await page.getByLabel('Имя', { exact: true }).fill('QA-demo');
        await page.getByLabel('Кому доступен').selectOption({label:'Red'});
        page.once('dialog', d => d.accept());
        await button('Сохранить').click();
        await page.getByText('QA-demo', { exact: true }).waitFor();
        await change('QA-Bob','Owner — все текущие и будущие управляемые секреты','default');
        assert.ok((await rpc(process.env.QA_OTHER,'secret_status',{name:'QA-demo'})).includes('QA-demo'));
        assert.match(await rpc(process.env.QA_OTHER,'settings_get',{}),/denies|denied/);
        await change('QA-Bob','Без доступа','default');
        assert.ok(!(await rpc(process.env.QA_OTHER,'secret_status',{name:'QA-demo'})).includes('QA-demo'));
        await change('QA-Bob','Blue + общие','default');
      }
      page.once('dialog', d => d.dismiss());
      await button('Удалить').click();
      await page.getByText('QA-demo', { exact: true }).waitFor();
      page.once('dialog', d => d.accept());
      await button('Удалить').click();
      await page.getByText('Сохранённых секретов пока нет.').waitFor();
    }
    assert.ok((await Promise.all(checks)).every(Boolean));
    console.log('Chromium: admin login, denied employee/anonymous/foreign origin, independent Developer bindings, Owner action denial, overlapping and shared masked CRUD, reload, MCP readback, no-store passed');
  } finally { await api.dispose(); await browser.close(); }
}
main().catch(error => { console.error(error.stack); process.exitCode = 1; });
