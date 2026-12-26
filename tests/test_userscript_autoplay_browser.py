"""Real browser contract for DeepSeek scoped MCP execution; no real MCP calls."""
from pathlib import Path
import os
import shutil

import pytest

from playwright import sync_api as playwright

pytestmark = [pytest.mark.requires_browser,
              pytest.mark.skipif(os.environ.get("GPTADMIN_BROWSER_TESTS") != "1", reason="opt-in browser acceptance lane")]

SCRIPT = Path(__file__).resolve().parents[1] / "public/mcp-bridge.user.js"
CHAT = "https://chat.deepseek.com/a/chat/s/aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
COMMAND = '{"target":"hub","tool":"ro","args":{"code":"return 7"}}'
FIXTURE = """
<html><body>
<div class="ds-virtual-list-visible-items" id="turns"></div>
<div id="composer"><div><textarea placeholder="Message DeepSeek"></textarea></div>
<div role="button" class="ds-button--primary ds-button--filled ds-button--circle _52c986b" id="send" tabindex="0" style="width:32px;height:32px">Send</div></div>
<script>
const settings = {oauth_access_token:"fixture-token",auto_enter:false};
window.GM_getValue=(key,fallback)=>key in settings?settings[key]:fallback;
window.GM_setValue=(key,value)=>settings[key]=value;
window.GM_registerMenuCommand=()=>{};
window.settings=settings;
window.calls=[];window.failNext=false;window.wrongId=false;window.mcpError=false;window.nextUserKey=null;
window.replyOverride=undefined;window.holdNext=false;window.pendingMcp=null;window.positiveUserKeys=false;
window.GM_xmlhttpRequest=req=>{
  const request=JSON.parse(req.data);
  calls.push({method:req.method,url:req.url,authorization:req.headers.Authorization,request});
  if(failNext){failNext=false;setTimeout(()=>req.ontimeout(),20);return;}
  const deliver=()=>req.onload({status:200,responseHeaders:"content-type: application/json",
    responseText:JSON.stringify(replyOverride!==undefined?(req.url.endsWith("/mcp-relay/call")?replyOverride:{jsonrpc:"2.0",id:request.id,result:replyOverride}):{jsonrpc:"2.0",id:wrongId?request.id+1:request.id,result:{isError:mcpError,structuredContent:{status:"completed",result:"fixture-result"}}})});
  if(holdNext){holdNext=false;pendingMcp=deliver;return;}
  setTimeout(deliver,20);
};
window.releaseMcp=()=>{const deliver=pendingMcp;pendingMcp=null;deliver();};
window.addUser=(key,text)=>{
  let item=document.createElement("div");item.setAttribute("data-virtual-list-item-key",String(-key));
  let msg=document.createElement("div");msg.className="ds-message";msg.textContent=text;
  item.append(msg);document.querySelector("#turns").append(item);
};
window.addPositiveUser=(key,text)=>{
  let item=document.createElement("div");item.setAttribute("data-virtual-list-item-key",String(key));
  let msg=document.createElement("div");msg.className="d29f3d7d ds-message _63c77b1";msg.textContent=text;
  item.append(msg);document.querySelector("#turns").append(item);
};
window.addAssistant=(key,text,done=false,quoted=false)=>{
  let item=document.createElement("div");item.setAttribute("data-virtual-list-item-key",String(key));
  let msg=document.createElement("div");msg.className="ds-message";
  let content=document.createElement("div");content.className="ds-markdown ds-assistant-message-main-content";
  let block=document.createElement("div");block.className="md-code-block md-code-block-dark";
  block.innerHTML='<div class="md-code-block-banner-wrap"><span class="d813de27">mcp</span></div><pre></pre>';
  block.querySelector("pre").textContent=text;
  if(quoted){let quote=document.createElement("blockquote");quote.append(block);content.append(quote);}
  else content.append(block);
  msg.append(content);item.append(msg);document.querySelector("#turns").append(item);
  if(done) finishAssistant(key);
};
window.finishAssistant=key=>{
  let item=document.querySelector('[data-virtual-list-item-key="'+key+'"]');
  let button=document.createElement("div");button.setAttribute("role","button");button.setAttribute("aria-label","Читать вслух");
  item.append(button);
};
window.submitted=[];
document.getElementById("send").onclick=()=>{
  let input=document.querySelector("textarea"),text=input.value;submitted.push(text);input.value="";
  if(nextUserKey!==null){(positiveUserKeys?addPositiveUser:addUser)(nextUserKey,text);nextUserKey=null;}
};
</script></body></html>
"""


@pytest.fixture
def bridge_page():
    with playwright.sync_playwright() as pw:
        chrome = os.environ.get("GPTADMIN_CI_BROWSER_EXECUTABLE") or shutil.which("google-chrome") or shutil.which("chromium")
        if not chrome:
            pytest.fail("Google Chrome or Chromium is required for browser acceptance")
        browser = pw.chromium.launch(headless=True, executable_path=chrome)
        try:
            page = browser.new_page()
            page.on("pageerror", lambda error: print("BROWSER ERROR", error))
            page.route("**/*", lambda route: route.fulfill(status=200, content_type="text/html; charset=utf-8", body=FIXTURE)
                       if route.request.url == CHAT else route.abort())
            page.goto(CHAT)
            yield page
        finally:
            browser.close()


def install(page):
    page.add_script_tag(path=str(SCRIPT))
    page.wait_for_selector("#mcp-toolbar")


def test_deepseek_manual_result_native_send_not_bridge_toolbar(bridge_page):
    page=bridge_page
    page.evaluate("arg=>{settings.auto_enter=true;addUser(2,'manual');addAssistant(2,arg,true);}", COMMAND)
    install(page)
    page.locator(".mcp-btn-main").click()
    page.locator(".mcp-inline-play").first.click()
    page.wait_for_timeout(1800)
    assert page.evaluate("calls.map(c=>c.request.params.name)") == ["ro"]
    assert page.evaluate("submitted.length") == 1, page.evaluate("({editor:document.querySelector('textarea').value,toast:document.getElementById('mcp-toast')?.textContent,calls,submitted})")
    assert "fixture-result" in page.evaluate("submitted[0]")
    assert page.locator("textarea").input_value() == ""


def test_deepseek_scoped_autoplay_browser(bridge_page):
    page=bridge_page
    page.evaluate("arg => {addUser(2,'old');addAssistant(2,arg,true);}", COMMAND)
    install(page)
    page.wait_for_timeout(650)
    assert page.evaluate("calls.length") == 0
    page.keyboard.press("Alt+k")
    assert page.locator("#mcp-cfg-autoexecute").count() == 1, "no explicit auto-execute setting"
    assert not page.locator("#mcp-cfg-autoexecute").is_checked()
    page.locator("#mcp-cfg-autoexecute").check()
    page.locator("#mcp-cfg-save").click()
    page.wait_for_timeout(900)
    assert page.evaluate("calls.length") == 0, "history replay"
    page.locator("textarea").fill("next command")
    page.locator("#send").click()
    page.evaluate("arg=>{addUser(5,'next command');addAssistant(4,arg,false);}", COMMAND)
    page.wait_for_timeout(900)
    assert page.evaluate("calls.length") == 0, "stream executed before completion"
    page.evaluate("finishAssistant(4)")
    page.wait_for_timeout(1500)
    assert page.evaluate("calls.length") == 1, page.evaluate("({editor:document.querySelector('textarea').value,toast:document.getElementById('mcp-toast')?.textContent,calls,submitted})")
    page.wait_for_function("document.querySelector('textarea').value.includes('fixture-result')")
    page.locator('[data-virtual-list-item-key="4"]').evaluate("(el)=>el.remove()")
    page.evaluate("arg=>addAssistant(4,arg,true)", COMMAND)
    page.wait_for_timeout(1500)
    assert page.evaluate("calls.length") == 1
    call=page.evaluate("calls[0]")
    assert call["authorization"] == "Bearer fixture-token"
    assert call["request"]["params"] == {"name":"ro","arguments":{"code":"return 7"}}
    assert page.evaluate("submitted") == ["next command"]
    page.evaluate("arg=>{history.pushState({},'', '/a/chat/s/bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb');addUser(4,'old elsewhere');addAssistant(4,arg,true);}", COMMAND)
    page.wait_for_timeout(1000)
    assert page.evaluate("calls.length") == 1


def enable(page, mode="hub-ro"):
    page.keyboard.press("Alt+k")
    page.locator("#mcp-cfg-autoexecute").check()
    if mode=="granted-tools":
        page.locator("#mcp-cfg-autoscope").focus()
        page.keyboard.press("End")
        page.keyboard.press("Tab")
    page.locator("#mcp-cfg-save").click()


def turn(page, user_key, assistant_key, text, command, quoted=False):
    page.locator("textarea").fill(text)
    page.locator("#send").click()
    page.evaluate("a=>{addUser(a[0],a[2]);addAssistant(a[1],a[3],false,a[4]);}",
                  [user_key, assistant_key, text, command, quoted])
    page.wait_for_timeout(650)
    page.evaluate("key=>finishAssistant(key)",assistant_key)


def test_auto_rejects_synthetic_enable_history_quote_and_ungranted_mode(bridge_page):
    page = bridge_page
    page.evaluate("arg=>{addUser(2,'old');addAssistant(2,arg,true);}",COMMAND)
    install(page)
    page.keyboard.press("Alt+k")
    page.evaluate("document.querySelector('#mcp-cfg-autoexecute').checked=true;document.querySelector('#mcp-cfg-save').click()")
    page.wait_for_timeout(300)
    assert page.locator("#mcp-auto-status").is_hidden()
    page.evaluate("document.querySelector('.mcp-inline-play').click()")
    assert page.evaluate("calls.length") == 0, "untrusted page click executed a manual command"
    enable(page)
    # History mount with a new virtual key but no local submission is inert.
    page.evaluate("arg=>{addUser(7,'loaded history');addAssistant(6,arg,true);}",COMMAND)
    page.wait_for_timeout(1000)
    assert page.evaluate("calls.length") == 0
    turn(page,9,8,"quote only",COMMAND,quoted=True)
    page.wait_for_timeout(1000)
    assert page.evaluate("calls.length") == 0
    turn(page,11,10,"not enabled", '{"target":"hub","tool":"exec","args":{"code":"return 1"}}')
    page.wait_for_timeout(1200)
    assert page.evaluate("calls.length") == 0
    assert "paused" in page.locator("#mcp-auto-status").inner_text()


def test_auto_send_chain_and_pause_on_unknown_outcome(bridge_page):
    page=bridge_page
    page.evaluate("arg=>{settings.auto_enter=true;addUser(2,'old');addAssistant(2,arg,true);}",COMMAND)
    install(page)
    enable(page)
    turn(page,5,4,"new",COMMAND)
    # Bridge auto-send produces the actual next user message; assistant
    # key differs from the negative user key as on the captured live DOM.
    page.evaluate("nextUserKey=7")
    page.wait_for_function("submitted.length === 2")
    page.evaluate("arg=>addAssistant(6,arg,false)",COMMAND)
    page.wait_for_timeout(650)
    assert page.evaluate("calls.length") == 1
    page.evaluate("nextUserKey=9;finishAssistant(6)")
    page.wait_for_function("submitted.length === 3")
    assert page.evaluate("calls.length") == 2
    assert all("fixture-result" in value for value in page.evaluate("submitted.slice(1)"))
    # Unknown transport outcome is returned but never replayed or chained.
    page.evaluate("arg=>{failNext=true;addAssistant(8,arg,false);}",COMMAND)
    page.wait_for_timeout(650)
    page.evaluate("nextUserKey=11;finishAssistant(8)")
    page.wait_for_function("calls.length === 3 && submitted.length === 4")
    assert "MCP Error" in page.evaluate("submitted[3]")
    assert "paused" in page.locator("#mcp-auto-status").inner_text()
    page.evaluate("arg=>{addAssistant(10,arg,false);finishAssistant(10);}",COMMAND)
    page.wait_for_timeout(1000)
    assert page.evaluate("calls.length") == 3


def test_ten_step_auto_chain_remains_scoped_and_serial(bridge_page):
    page=bridge_page
    page.evaluate("arg=>{settings.auto_enter=true;addUser(2,'old');addAssistant(2,arg,true);}",COMMAND)
    install(page)
    enable(page)
    page.locator("textarea").fill("count to ten")
    page.locator("#send").click()
    page.evaluate("addUser(5,'count to ten')")
    for n in range(1,11):
        key=2*n+2
        # Real observed DeepSeek user keys differ from preceding assistant id.
        user_key=key+3
        command='{"target":"hub","tool":"ro","args":{"code":"return '+str(n)+'"}}'
        page.evaluate("a=>{nextUserKey=a[0];addAssistant(a[1],a[2],false);}",[user_key,key,command])
        page.wait_for_timeout(180)
        assert page.evaluate("calls.length") == n-1
        page.evaluate("key=>finishAssistant(key)",key)
        page.wait_for_function("n=>calls.length===n && submitted.length===n+1",arg=n)
        assert page.evaluate("calls.at(-1).request.params.arguments.code") == "return "+str(n)
    assert page.locator("#mcp-auto-status").inner_text() == "AUTO 10 left"
    assert page.evaluate("submitted.length") == 11
    assert all("fixture-result" in value for value in page.evaluate("submitted.slice(1)"))
    page.locator("#mcp-auto-status").click()
    assert page.locator("#mcp-auto-status").is_hidden()


def test_auto_pauses_on_mismatched_jsonrpc_receipt(bridge_page):
    page=bridge_page
    page.evaluate("arg=>{addUser(2,'old');addAssistant(2,arg,true);wrongId=true;}",COMMAND)
    install(page)
    enable(page)
    turn(page,5,4,"read fixture",COMMAND)
    page.wait_for_function("calls.length===1 && document.querySelector('textarea').value.includes('Unverified MCP JSON-RPC receipt')")
    assert "paused" in page.locator("#mcp-auto-status").inner_text()
    page.wait_for_timeout(1000)
    assert page.evaluate("calls.length") == 1


def test_auto_pauses_on_mcp_error_result(bridge_page):
    page=bridge_page
    page.evaluate("arg=>{addUser(2,'old');addAssistant(2,arg,true);mcpError=true;}",COMMAND)
    install(page)
    enable(page)
    turn(page,5,4,"read fixture",COMMAND)
    page.wait_for_function("calls.length===1 && document.querySelector('textarea').value.includes('MCP Error')")
    assert "paused" in page.locator("#mcp-auto-status").inner_text()
    assert page.evaluate("calls.length") == 1


def live_positive_user(page, key, text):
    page.evaluate("""a=>{const item=document.createElement('div');
       item.setAttribute('data-virtual-list-item-key',String(a[0]));
       const msg=document.createElement('div');
       msg.className='d29f3d7d ds-message _63c77b1';
       msg.textContent=a[1];item.append(msg);
       document.querySelector('#turns').append(item);}""", [key,text])


def add_empty_live_list(page):
    page.evaluate("""()=>{const list=document.createElement('div');
       list.id='secondary-list';list.className='ds-virtual-list-visible-items';
       list.style.minHeight='1px';document.body.append(list);}""")


def test_live_two_lists_positive_roles_complete_only_once(bridge_page):
    page=bridge_page
    add_empty_live_list(page)
    page.evaluate("arg=>{addAssistant(2,arg,true);}",COMMAND)
    live_positive_user(page,3,"old user")
    page.evaluate("arg=>{addAssistant(4,arg,true);}",COMMAND)
    install(page)
    enable(page)
    assert page.locator("#mcp-auto-status").inner_text() == "AUTO 20 left"
    page.wait_for_timeout(1000)
    assert page.evaluate("calls.length") == 0, "history replay"
    page.locator("textarea").fill("new command")
    page.locator("#send").click()
    live_positive_user(page,5,"new command")
    page.evaluate("arg=>addAssistant(6,arg,false)",COMMAND)
    page.wait_for_timeout(900)
    assert page.evaluate("calls.length") == 0, "stream executed"
    page.evaluate("finishAssistant(6)")
    page.wait_for_function("calls.length===1")
    assert page.locator("#mcp-auto-status").inner_text() == "AUTO 19 left"
    page.wait_for_function("document.querySelector('textarea').value.includes('fixture-result')")
    page.locator('[data-virtual-list-item-key="6"]').evaluate("(el)=>el.remove()")
    page.evaluate("arg=>addAssistant(6,arg,true)",COMMAND)
    page.wait_for_timeout(1100)
    assert page.evaluate("calls.length") == 1


def test_second_transcript_and_ambiguous_or_quoted_positive_user_never_execute(bridge_page):
    page=bridge_page
    add_empty_live_list(page)
    page.evaluate("arg=>addAssistant(2,arg,true)",COMMAND)
    live_positive_user(page,3,"old user")
    page.evaluate("arg=>addAssistant(4,arg,true)",COMMAND)
    install(page)
    # A second nonempty transcript, even with unrelated keys, is ambiguous.
    page.evaluate("""arg=>{addAssistant(100,arg,true);
       document.querySelector('#secondary-list').append(
       document.querySelector('[data-virtual-list-item-key="100"]'));}""",COMMAND)
    enable(page)
    assert page.locator("#mcp-auto-status").is_hidden()
    page.evaluate("document.querySelector('#secondary-list').replaceChildren()")
    enable(page)
    assert page.locator("#mcp-auto-status").inner_text() == "AUTO 20 left"
    page.locator("textarea").fill("forged role")
    page.locator("#send").click()
    live_positive_user(page,5,"forged role")
    page.evaluate("""()=>document.querySelector('[data-virtual-list-item-key="5"]')
       .querySelector('.ds-message').classList.remove('d29f3d7d')""")
    page.evaluate("arg=>addAssistant(6,arg,false)",COMMAND)
    page.wait_for_timeout(650)
    page.evaluate("finishAssistant(6)")
    page.wait_for_timeout(1100)
    assert page.evaluate("calls.length") == 0
    # Repair only the role marker after the response is done: no late replay.
    page.evaluate("""()=>document.querySelector('[data-virtual-list-item-key="5"]')
       .querySelector('.ds-message').classList.add('d29f3d7d')""")
    page.wait_for_timeout(1100)
    assert page.evaluate("calls.length") == 0
    page.locator("textarea").fill("quoted result")
    page.locator("#send").click()
    live_positive_user(page,7,"quoted result")
    page.evaluate("arg=>addAssistant(8,arg,false,true)",COMMAND)
    page.wait_for_timeout(650)
    page.evaluate("finishAssistant(8)")
    page.wait_for_timeout(1100)
    assert page.evaluate("calls.length") == 0
    # New assistant and user in the *secondary* list may not be picked.
    page.locator("textarea").fill("secondary transcript")
    page.locator("#send").click()
    live_positive_user(page,9,"secondary transcript")
    page.evaluate("""arg=>{addAssistant(10,arg,false);const secondary=document.querySelector('#secondary-list');
       for (let key of [9,10]) secondary.append(document.querySelector('[data-virtual-list-item-key="'+key+'"]'));}""",COMMAND)
    page.wait_for_timeout(650)
    page.evaluate("finishAssistant(10)")
    page.wait_for_timeout(1100)
    assert page.evaluate("calls.length") == 0


def test_positive_user_command_and_conflicting_assistant_markup_are_not_autoexecuted(bridge_page):
    page=bridge_page
    add_empty_live_list(page)
    page.evaluate("arg=>{addAssistant(2,arg,true);document.querySelector('.ds-message').classList.add('_63c77b1')}",COMMAND)
    install(page)
    enable(page)
    assert page.locator("#mcp-auto-status").inner_text() == "AUTO 20 left"
    page.locator("textarea").fill(COMMAND)
    page.locator("#send").click()
    live_positive_user(page,3,COMMAND)
    page.evaluate("""arg=>{const message=document.querySelector('[data-virtual-list-item-key="3"] .ds-message');
      const block=document.createElement('div');block.className='md-code-block md-code-block-dark';
      block.innerHTML='<div class="md-code-block-banner-wrap"><span class="d813de27">mcp</span></div><pre></pre>';
      block.querySelector('pre').textContent=arg;message.replaceChildren(block);}""",COMMAND)
    page.wait_for_timeout(1000)
    assert page.evaluate("calls.length") == 0, "user's own fence was executed"
    # Contradictory assistant markup in that same user-role row is not proof.
    page.evaluate("""()=>{const message=document.querySelector('[data-virtual-list-item-key="3"] .ds-message');
      const fake=document.createElement('div');fake.className='ds-assistant-message-main-content';
      fake.append(message.firstChild);message.append(fake);finishAssistant(3);}""")
    page.wait_for_timeout(1100)
    assert page.evaluate("calls.length") == 0, "conflicting user/assistant role was executed"


def test_positive_user_result_send_confirms_and_chains(bridge_page):
    page=bridge_page
    add_empty_live_list(page)
    page.evaluate("arg=>{settings.auto_enter=true;positiveUserKeys=true;addAssistant(2,arg,true);addPositiveUser(3,'old');addAssistant(4,arg,true);}",COMMAND)
    install(page);enable(page)
    page.locator("textarea").fill("positive user command")
    page.evaluate("nextUserKey=5")
    page.locator("#send").click()
    page.evaluate("arg=>addAssistant(6,arg,false)",COMMAND)
    page.wait_for_timeout(650)
    page.evaluate("nextUserKey=7;finishAssistant(6)")
    page.wait_for_function("submitted.length===2")
    page.evaluate("arg=>addAssistant(8,arg,false)",COMMAND)
    page.wait_for_timeout(650)
    page.evaluate("nextUserKey=9;finishAssistant(8)")
    page.wait_for_function("calls.length===2 || document.querySelector('#mcp-auto-status').textContent.includes('paused')")
    assert page.evaluate("calls.length") == 2, page.evaluate("({calls:calls.length,submitted:submitted.length,status:document.querySelector('#mcp-auto-status').textContent,toast:document.querySelector('#mcp-toast')?.textContent})")
    page.wait_for_function("submitted.length===3")
    assert page.evaluate("submitted.slice(1).every(text=>text.includes('fixture-result'))")
    assert page.locator("#mcp-auto-status").inner_text() == "AUTO 18 left"


def test_automatic_result_stays_with_origin_after_newer_same_chat_turn(bridge_page):
    page=bridge_page
    page.evaluate("arg=>{settings.auto_enter=true;addUser(2,'old');addAssistant(2,arg,true);holdNext=true;}",COMMAND)
    install(page);enable(page)
    turn(page,5,4,"first command",COMMAND)
    page.wait_for_function("calls.length===1 && pendingMcp!==null")
    # The user sent another real local message before the first MCP returned.
    page.locator("textarea").fill("newer unrelated message")
    page.evaluate("nextUserKey=7")
    page.locator("#send").click()
    page.evaluate("arg=>{addAssistant(6,arg,true);document.querySelector('[data-virtual-list-item-key=\"6\"] .ds-assistant-message-main-content').textContent='newer unrelated answer';}",COMMAND)
    page.evaluate("releaseMcp()")
    page.wait_for_function("document.querySelector('#mcp-auto-status').textContent.includes('paused') || submitted.length>2")
    assert page.evaluate("submitted") == ["first command","newer unrelated message"], page.evaluate("({submitted,calls:calls.length,toast:document.querySelector('#mcp-toast')?.textContent})")
    assert page.locator("textarea").input_value() == ""
    assert page.evaluate("calls.length") == 1
    assert "paused" in page.locator("#mcp-auto-status").inner_text()
    assert page.locator("#mcp-auto-held-result").is_visible(), "held result is inspectable without replay"
    page.locator("#mcp-auto-held-result").click()
    assert "fixture-result" in page.locator("#mcp-held-result-dialog pre").inner_text()
    assert page.evaluate("calls.length") == 1
    assert page.locator("textarea").input_value() == ""
    page.locator("#mcp-held-result-dialog button").click()
    page.locator("#mcp-auto-status").click()
    assert page.locator("#mcp-auto-held-result").is_hidden()


def test_observed_newer_turn_virtualized_out_keeps_result_held(bridge_page):
    page=bridge_page
    page.evaluate("arg=>{settings.auto_enter=true;positiveUserKeys=true;addAssistant(2,arg,true);addPositiveUser(3,'old');addAssistant(4,arg,true);holdNext=true;}",COMMAND)
    install(page);enable(page)
    page.locator("textarea").fill("first command")
    page.evaluate("nextUserKey=5")
    page.locator("#send").click()
    page.evaluate("arg=>addAssistant(6,arg,false)",COMMAND)
    page.wait_for_timeout(650);page.evaluate("finishAssistant(6)")
    page.wait_for_function("calls.length===1 && pendingMcp!==null")
    page.evaluate("arg=>{addPositiveUser(7,'synchronized elsewhere');addAssistant(8,arg,true);}",COMMAND)
    page.wait_for_timeout(750)
    page.evaluate("()=>{for(const el of document.querySelectorAll('[data-virtual-list-item-key]'))if([7,8].includes(Number(el.dataset.virtualListItemKey)))el.remove();releaseMcp();}")
    page.wait_for_function("submitted.length>1 || document.querySelector('#mcp-auto-status').textContent.includes('paused')")
    assert page.evaluate("submitted") == ["first command"], page.evaluate("submitted")
    assert page.locator("textarea").input_value() == ""
    assert page.locator("#mcp-auto-held-result").is_visible()


def test_malformed_terminal_receipts_are_held(bridge_page):
    page=bridge_page
    page.evaluate("arg=>{settings.auto_enter=true;addUser(2,'old');addAssistant(2,arg,true);replyOverride=null;}",COMMAND)
    install(page);enable(page)
    turn(page,5,4,"malformed receipt",COMMAND)
    page.wait_for_function("submitted.length>1 || document.querySelector('#mcp-auto-status').textContent.includes('paused')")
    assert page.evaluate("submitted") == ["malformed receipt"], page.evaluate("submitted")
    assert page.locator("#mcp-auto-held-result").is_visible()


def test_empty_terminal_receipt_is_held(bridge_page):
    page=bridge_page
    page.evaluate("arg=>{settings.auto_enter=true;addUser(2,'old');addAssistant(2,arg,true);replyOverride={};}",COMMAND)
    install(page);enable(page)
    turn(page,5,4,"empty receipt",COMMAND)
    page.wait_for_function("submitted.length>1 || document.querySelector('#mcp-auto-status').textContent.includes('paused')")
    assert page.evaluate("submitted") == ["empty receipt"], page.evaluate("submitted")
    assert page.locator("#mcp-auto-held-result").is_visible()


def test_relay_empty_receipt_is_held(bridge_page):
    page=bridge_page
    page.evaluate("arg=>{settings.auto_enter=true;addUser(2,'old');addAssistant(2,arg,true);replyOverride={};}",COMMAND)
    install(page);enable(page,"granted-tools")
    turn(page,5,4,"empty relay",'{"target":"fixture","tool":"read","args":{}}')
    page.wait_for_function("submitted.length>1 || document.querySelector('#mcp-auto-status').textContent.includes('paused')")
    assert page.evaluate("submitted") == ["empty relay"], page.evaluate("submitted")
    assert page.locator("#mcp-auto-held-result").is_visible()


def test_trusted_ordinary_save_cannot_enable_or_escalate_synthetic_settings(bridge_page):
    page=bridge_page
    page.evaluate("arg=>{addUser(2,'old');addAssistant(2,arg,true);}",COMMAND)
    install(page)
    page.keyboard.press("Alt+k")
    page.evaluate("()=>{document.querySelector('#mcp-cfg-autoexecute').checked=true;document.querySelector('#mcp-cfg-autoscope').value='granted-tools';}")
    page.locator("#mcp-cfg-save").click()
    assert page.locator("#mcp-auto-status").is_hidden(), "ordinary save enabled synthetic grant"
    enable(page)
    page.keyboard.press("Alt+k")
    page.evaluate("document.querySelector('#mcp-cfg-autoscope').value='granted-tools'")
    page.locator("#mcp-cfg-save").click()
    turn(page,5,4,"no write",'{"target":"hub","tool":"exec","args":{"code":"return 1"}}')
    page.wait_for_timeout(1500)
    assert page.evaluate("calls.length") == 0, "ordinary save escalated readonly grant"


def select_mode_without_checkbox(page, key):
    page.keyboard.press("Alt+k")
    assert page.locator("#mcp-cfg-autoexecute").is_checked()
    page.locator("#mcp-cfg-autoscope").focus()
    page.keyboard.press(key)
    page.keyboard.press("Tab")
    page.locator("#mcp-cfg-save").click()


def test_trusted_save_reduces_granted_mode_without_new_checkbox_consent(bridge_page):
    page=bridge_page
    page.evaluate("arg=>{addUser(2,'old');addAssistant(2,arg,true);}",COMMAND)
    install(page);enable(page,"granted-tools")
    select_mode_without_checkbox(page,"Home")
    page.keyboard.press("Alt+k")
    assert page.locator("#mcp-cfg-autoexecute").is_checked(), "downgrade must not disable an idle readonly scope"
    assert page.locator("#mcp-cfg-autoscope").input_value() == "hub-ro", "trusted readonly choice was ignored"
    page.locator("#mcp-cfg-save").click()
    select_mode_without_checkbox(page,"End") # increasing still requires affirmation
    page.keyboard.press("Alt+k")
    assert page.locator("#mcp-cfg-autoscope").input_value() == "hub-ro"
    page.locator("#mcp-cfg-save").click()
    turn(page,5,4,"synthetic readonly",COMMAND)
    page.wait_for_function("calls.length===1 && document.querySelector('textarea').value.includes('fixture-result')")
    turn(page,7,6,"synthetic write denied",'{"target":"hub","tool":"exec","args":{"code":"return 1"}}')
    page.wait_for_function("calls.length>1 || document.querySelector('#mcp-auto-status').textContent.includes('paused')")
    assert page.evaluate("calls.map(c=>c.request.params.name)") == ["ro"], "write dispatched after readonly downgrade"


def test_trusted_downgrade_is_effective_during_streaming_turn(bridge_page):
    page=bridge_page
    page.evaluate("arg=>{addUser(2,'old');addAssistant(2,arg,true);}",COMMAND)
    install(page);enable(page,"granted-tools")
    page.locator("textarea").fill("synthetic streaming write")
    page.locator("#send").click()
    page.evaluate("arg=>{addUser(5,'synthetic streaming write');addAssistant(4,arg,false);}",'{"target":"hub","tool":"exec","args":{"code":"return 1"}}')
    select_mode_without_checkbox(page,"Home")
    page.keyboard.press("Alt+k")
    assert page.locator("#mcp-cfg-autoscope").input_value() == "hub-ro", "busy chat retained the broader grant"
    page.locator("#mcp-cfg-save").click()
    page.evaluate("finishAssistant(4)")
    page.wait_for_timeout(1500)
    assert page.evaluate("calls.length") == 0
    turn(page,7,6,"next readonly",COMMAND)
    page.wait_for_function("calls.length===1 && document.querySelector('textarea').value.includes('fixture-result')")
    assert page.evaluate("calls.map(c=>c.request.params.name)") == ["ro"]


def test_readonly_downgrade_holds_already_admitted_result_without_replay(bridge_page):
    page=bridge_page
    page.evaluate("arg=>{settings.auto_enter=true;addUser(2,'old');addAssistant(2,arg,true);holdNext=true;}",COMMAND)
    install(page);enable(page,"granted-tools")
    turn(page,5,4,"synthetic already admitted",'{"target":"hub","tool":"exec","args":{"code":"return 1"}}')
    page.wait_for_function("calls.length===1 && pendingMcp!==null")
    select_mode_without_checkbox(page,"Home")
    page.evaluate("releaseMcp()")
    page.locator("#mcp-auto-held-result").wait_for(state="visible")
    assert page.evaluate("submitted") == ["synthetic already admitted"]
    assert page.evaluate("calls.length") == 1
    page.locator("#mcp-auto-held-result").click()
    assert "fixture-result" in page.locator("#mcp-held-result-dialog pre").inner_text()
    page.locator("#mcp-held-result-dialog button").click()
    assert page.evaluate("calls.length") == 1


def test_opening_settings_does_not_take_focus_from_a_control_in_use(bridge_page):
    page=bridge_page
    install(page)
    page.keyboard.press("Alt+k")
    page.wait_for_function("document.activeElement.id==='mcp-connect'")
    page.evaluate("document.activeElement.blur();document.dispatchEvent(new KeyboardEvent('keydown',{key:'k',altKey:true}));document.querySelector('#mcp-cfg-autoscope').focus()")
    page.wait_for_timeout(200)
    assert page.evaluate("document.activeElement.id") == "mcp-cfg-autoscope"


def test_legitimate_granted_relay_terminal_receipt_can_be_inserted(bridge_page):
    page=bridge_page
    page.evaluate("arg=>{addUser(2,'old');addAssistant(2,arg,true);replyOverride={status:'completed',server_id:'fixture',response:{content:[{type:'text',text:'valid relay'}]}};}",COMMAND)
    install(page);enable(page,"granted-tools")
    turn(page,5,4,"valid relay",'{"target":"fixture","tool":"read","args":{}}')
    page.wait_for_function("calls.length===1 && document.querySelector('textarea').value.includes('valid relay')")
    assert page.evaluate("submitted") == ["valid relay"]
    assert page.locator("#mcp-auto-status").inner_text() == "AUTO 19 left"


def test_script_checkbox_click_does_not_count_as_affirmative_user_choice(bridge_page):
    page=bridge_page
    page.evaluate("arg=>{addUser(2,'old');addAssistant(2,arg,true);}",COMMAND)
    install(page)
    page.keyboard.press("Alt+k")
    page.evaluate("document.querySelector('#mcp-cfg-autoexecute').click()")
    page.locator("#mcp-cfg-save").click()
    assert page.locator("#mcp-auto-status").is_hidden(), "synthetic click produced a trusted change but no trusted activation"


def test_relay_nested_running_receipt_is_not_terminal(bridge_page):
    page=bridge_page
    page.evaluate("arg=>{settings.auto_enter=true;addUser(2,'old');addAssistant(2,arg,true);replyOverride={status:'completed',server_id:'fixture',response:{structuredContent:{status:'running',job_id:'fixture-job'}}};}",COMMAND)
    install(page);enable(page,"granted-tools")
    turn(page,5,4,"running relay",'{"target":"fixture","tool":"read","args":{}}')
    page.wait_for_function("submitted.length>1 || document.querySelector('#mcp-auto-status').textContent.includes('paused')")
    assert page.evaluate("submitted") == ["running relay"], page.evaluate("submitted")
    assert page.locator("#mcp-auto-held-result").is_visible()
