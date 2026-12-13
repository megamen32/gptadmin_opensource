"""Run only through TestApprovalInboxBrowsers against its disposable loopback Node."""
import base64
import hashlib
import hmac
import json
import os
from pathlib import Path
import sys
import time

from playwright.sync_api import sync_playwright, expect

base, root = sys.argv[1:]
assert base.startswith('http://localhost:') and base.split(':')[-1].isdigit()
marker = Path(root) / 'approved.txt'


def encode(value):
    return base64.urlsafe_b64encode(value).rstrip(b'=')


def token():
    now = int(time.time())
    claims = dict(sub='fixture', client_id='fixture', profile_id='fixture', iss=base,
                  aud=base, resource=base, scope='gptadmin.read gptadmin.exec',
                  kid='gptadmin-hs256-v1', iat=now, exp=now+900)
    raw = encode(b'{"alg":"HS256","typ":"JWT"}') + b'.' + encode(json.dumps(claims).encode())
    return (raw + b'.' + encode(hmac.digest(os.environ.pop('INBOX_SECRET').encode(), raw, hashlib.sha256))).decode()


def device(browser, password):
    ctx = browser.new_context(permissions=['notifications'])
    login = ctx.request.post(base+'/admin/login', form={'password': password}, max_redirects=0)
    assert login.status == 302, login.status
    page = ctx.new_page()
    page.set_default_timeout(7000)
    cdp = ctx.new_cdp_session(page)
    cdp.send('WebAuthn.enable')
    cdp.send('WebAuthn.addVirtualAuthenticator', {'options': dict(protocol='ctap2', transport='internal',
             hasResidentKey=True, hasUserVerification=True, isUserVerified=True, automaticPresenceSimulation=True)})
    response = page.goto(base+'/admin/inbox/')
    assert response.ok, response.status
    page.evaluate('''async () => {
      const path='/admin/api/security/mfa/webauthn/register/';
      const options=await request(path+'begin',{});
      const key=await navigator.credentials.create({publicKey:PublicKeyCredential.parseCreationOptionsFromJSON(options.publicKey)});
      await request(path+'finish',key.toJSON());
    }''')
    return page


def sign(page, uid, choice):
    return page.evaluate('''async path=>{
      const options=await request(path+'/begin',{});
      if(options.publicKey.userVerification!=='required')throw Error('UV missing');
      const key=await navigator.credentials.get({publicKey:PublicKeyCredential.parseRequestOptionsFromJSON(options.publicKey)});
      return key.toJSON();
    }''', uid+'/'+choice)


def card(page, uid):
    return page.locator(f'article[data-id="{uid}"]')


def run(p):
    api = p.request.new_context(extra_http_headers={'Authorization':'Bearer '+token()})
    anonymous = p.request.new_context()
    landing = anonymous.get(base+'/admin/inbox/',max_redirects=0)
    assert landing.status==302 and landing.headers['location'].startswith('/admin/login?next=')
    password = os.environ.pop('INBOX_PASSWORD')
    browser = p.chromium.launch(executable_path=os.getenv('CHROMIUM_BIN'), args=['--disable-background-networking'])
    a, b = [device(browser, password) for _ in range(2)]
    a.locator('summary').click()
    expect(a.locator('#delivery')).to_contain_text('Delivery: mute')
    # Synthetic endpoints are removed while still muted, before any request exists.
    counts = a.evaluate('''async()=>{
      const key=await crypto.subtle.generateKey({name:'ECDH',namedCurve:'P-256'},true,['deriveBits']);
      const raw=await crypto.subtle.exportKey('raw',key.publicKey);
      const encode=buf=>btoa(String.fromCharCode(...new Uint8Array(buf))).replaceAll('+','-').replaceAll('/','_').replaceAll('=','');
      const keys={auth:encode(crypto.getRandomValues(new Uint8Array(16))),p256dh:encode(raw)};
      const counts=[];
      for(const op of ['subscribe','remove'])for(const kind of ['phone','mac']){
        const subscription={keys,endpoint:'https://fcm.googleapis.com/synthetic-'+kind};
        const state=await request('notifications',{op,kind,subscription});
        if(state.mode!=='mute'||state.private||state.devices)throw Error('unexpected state');
        counts.push(state.count);
      }
      return counts;
    }''')
    assert counts == [1,2,1,0]
    for mode in ['mac', 'phone', 'all', 'mute']:
        a.locator('#mode').select_option(mode)
        a.locator('#save').click()
        expect(a.locator('#delivery')).to_contain_text('Delivery: '+mode)
        assert b.evaluate("async()=> (await request('notifications',{op:'settings'})).mode") == mode
    # Inject a local push event into the shipped worker without a PushManager subscription.
    assert a.evaluate('Notification.permission') == 'granted'
    a.evaluate('''async()=>{await navigator.serviceWorker.register('worker.js');await navigator.serviceWorker.ready}''')
    worker = a.context.service_workers[0]
    worker.evaluate('''async()=>{
      const event=new Event('push');let shown;
      event.waitUntil=promise=>{shown=promise};self.dispatchEvent(event);await shown;
    }''')
    notice = a.evaluate('''async()=>{
      const [n]=await (await navigator.serviceWorker.ready).getNotifications();
      n.close();return [n.title,n.body,n.actions.length];
    }''')
    assert notice == ['GPTAdmin','Open your inbox to review requests.',0], notice
    print('Local worker: generic notification, zero decision actions, all four modes synchronized')

    def call(uid='', text='ok', expected=428):
        args = {'cmd':f'printf {text} >> approved.txt'}
        if uid:
            args['approval_id'] = uid
        res = api.post(base+'/mcp-relay/call', data=dict(target='shell:fixture',tool='shell_exec',arguments=args))
        assert res.status == expected, (res.status, res.text()[:400])
        return res.json().get('approval_id')

    def finish(page, uid, choice, proof):
        return page.request.post(base+'/admin/inbox/'+uid+'/'+choice+'/finish',data=proof,headers={'Origin':base}).status

    first, second = call(), call(text='other')
    for page in [a,b]:
        expect(card(page, first)).to_contain_text('printf ok')
    login = '/admin/api/security/mfa/webauthn/login'
    proof = sign(a, login.rsplit('/',1)[0], 'login')
    assert a.request.post(base+login+'/finish', data=proof).ok
    assert finish(a,first,'approve',proof) == 403
    assert a.request.post(base+'/admin/api/approvals/'+first,data={'action':'approve'}).status == 403
    assert finish(a,second,'approve',sign(a,first,'approve')) == 403
    assert finish(a,first,'approve',sign(a,first,'deny')) == 403
    card(a,second).get_by_text('Deny',exact=True).click()
    expect(card(b,second)).to_contain_text('rejected')
    call(second,'other')
    card(b,first).get_by_text('Approve',exact=True).click()
    expect(card(a,first)).to_contain_text('approved')
    card(a,first).get_by_text('Revoke',exact=True).click()
    expect(card(b,first)).to_contain_text('revoked')
    call(first)
    assert not marker.exists()
    race = call()
    proofs = [sign(page,race,'approve') for page in [a,b]]
    # Release both signed decisions from separate browser contexts at the same instant.
    start = int(time.time()*1000)+250
    for page,proof in zip([a,b],proofs):
        page.evaluate('''([start,path,body])=>{window.result=new Promise(resolve=>setTimeout(async()=>{
          resolve((await fetch(path,{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify(body)})).status)
        },start-Date.now()))}''',[start,race+'/approve/finish',proof])
    assert sorted(page.evaluate('window.result') for page in [a,b]) == [200,409]
    assert finish(a,race,'approve',proofs[0]) == 409
    call(race,'changed')
    assert not marker.exists()
    call(race,expected=200)
    call(race)
    for page in [a,b]:
        expect(card(page,race)).to_contain_text('consumed')
    expired = call(text='expired')
    stale = sign(a,expired,'approve')
    (Path(root)/'advance-clock').touch()
    assert finish(a,expired,'approve',stale) == 409
    expect(card(b,expired).locator('strong')).to_contain_text('expired')
    call(expired,'expired')
    assert marker.read_text()=='ok'
    print('Two contexts: general MFA rejected, request and choice bound, denied, revoked, race 200/409, consumed once, expired')
    browser.close()


with sync_playwright() as playwright:
    run(playwright)
