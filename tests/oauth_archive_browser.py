"""Synthetic loopback only. Run via TestOAuthArchiveBrowser."""
import sys
from urllib.parse import urlencode
from playwright.sync_api import sync_playwright

origin = sys.argv[1]
assert origin.startswith('http://127.0.0.1:')
client = 'fixture-registration'
callback = 'https://actual.example/cb?x=1&y=2'
challenge = 'a' * 43


def authorize(cid=client, uri=callback):
    return origin + '/oauth/authorize?' + urlencode(dict(client_id=cid, redirect_uri=uri,
        response_type='code', state='hidden-state', code_challenge=challenge, code_challenge_method='S256'))


with sync_playwright() as pw:
    browser = pw.chromium.launch(channel='chrome')
    page = browser.new_page()
    page.set_default_timeout(4000)
    page.route('**/*', lambda route: route.continue_() if route.request.url.startswith(origin + '/') else route.abort())
    api = page.request
    endpoint = origin + '/admin/api/oauth/recover-registration'
    payload = dict(client_id=client, redirect_uri=callback)
    assert api.get(authorize()).json()['error'] == 'invalid_client'
    assert api.post(endpoint, data=payload, headers={'Origin': origin}).status in (401, 403)
    page.goto(authorize())
    assert page.locator('#login-form').count() == 1, 'expected owner login for HTML navigation'
    page.fill('#password', 'wrong-password')
    page.click('#login-form button[type=submit]')
    assert not page.locator('#restore').count() and 'неверный пароль' in page.inner_text('body')
    assert page.input_value('[name=next]').startswith('/oauth/authorize?'), 'lost continuation after denial'
    page.fill('#password', 'synthetic-password')
    page.click('#login-form button[type=submit]')
    page.wait_for_selector('#restore')
    assert 'точно совпадают' in page.inner_text('body')
    assert api.post(endpoint, data=payload, headers={'Origin': 'https://foreign.invalid'}).status == 403
    assert page.inner_text('#client') == client and page.inner_text('#callback') == callback
    assert page.inner_text('strong#hostname') == 'actual.example'
    assert all(x not in page.content() for x in ('hidden-state', challenge))
    page.click('#cancel')
    assert 'отменено' in page.inner_text('body')
    assert api.get(authorize()).json()['error'] == 'invalid_client'
    for cid, uri in [('missing<img>', callback), ('revoked', callback), (client, callback + '3'),
                     (client, 'https://actual.example@evil.invalid/cb?<img>')]:
        page.goto(authorize(cid, uri))
        assert page.inner_text('#client') == cid and page.inner_text('#callback') == uri
        assert not page.locator('#restore, img').count()
        assert 'не проверены' in page.inner_text('body')
        if '@' in uri:
            assert page.inner_text('strong#hostname') == 'evil.invalid'
        assert 'новую регистрацию' in page.inner_text('body')
        assert api.post(endpoint, data=dict(client_id=cid, redirect_uri=uri), headers={'Origin': origin}).status == 409
    page.goto(authorize())
    page.click('#restore')
    page.wait_for_selector('input[name=code_challenge]', state='attached')
    assert page.input_value('input[name=code_challenge]') == challenge
    assert page.input_value('input[name=state]') == 'hidden-state'
    assert api.get(authorize(client, 'https://foreign.invalid/cb')).status == 400
    browser.close()
