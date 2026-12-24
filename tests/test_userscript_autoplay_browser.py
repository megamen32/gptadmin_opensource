"""Real browser contract for DeepSeek scoped MCP execution; no real MCP calls."""
from pathlib import Path
import shutil

import pytest

from playwright import sync_api as playwright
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
window.GM_xmlhttpRequest=req=>{
  const request=JSON.parse(req.data);
  calls.push({method:req.method,url:req.url,authorization:req.headers.Authorization,request});
  if(failNext){failNext=false;setTimeout(()=>req.ontimeout(),20);return;}
  setTimeout(()=>req.onload({status:200,responseHeaders:"content-type: application/json",
    responseText:JSON.stringify({jsonrpc:"2.0",id:wrongId?request.id+1:request.id,result:{isError:mcpError,structuredContent:{status:"completed",result:"fixture-result"}}})}),20);
};
window.addUser=(key,text)=>{
  let item=document.createElement("div");item.setAttribute("data-virtual-list-item-key",String(-key));
  let msg=document.createElement("div");msg.className="ds-message";msg.textContent=text;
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
  if(nextUserKey!==null){addUser(nextUserKey,text);nextUserKey=null;}
};
</script></body></html>
"""


@pytest.fixture
def bridge_page():
    with playwright.sync_playwright() as pw:
        browser = pw.chromium.launch(headless=True, executable_path=shutil.which("google-chrome") or shutil.which("chromium"))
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
    page.locator("#mcp-cfg-autoscope").select_option(mode)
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
