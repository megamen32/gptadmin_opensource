"""Temporary probe: repeat the two failing browser scenarios and print the page state."""
import json
import os
import sys
import time
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
import test_userscript_autoplay_browser as t

STATE = """()=>({calls:calls.map(c=>c.request),submitted,area:document.querySelector('textarea').value,
 status:document.querySelector('#mcp-auto-status')?.textContent,hidden:document.querySelector('#mcp-auto-status')?.hidden,
 toast:document.getElementById('mcp-toast')?.textContent,held:!document.querySelector('#mcp-auto-held-result')?.hidden,
 rows:[...document.querySelectorAll('[data-virtual-list-item-key]')].map(e=>e.getAttribute('data-virtual-list-item-key')),
 focus:document.activeElement?.id||document.activeElement?.tagName})"""
ok = bad = 0
end = time.monotonic() + float(sys.argv[1])
while time.monotonic() < end:
    gen = t.bridge_page.__wrapped__() if hasattr(t.bridge_page, "__wrapped__") else t.bridge_page._get_wrapped_function()()
    page = next(gen)
    begin = time.monotonic()
    page.evaluate("arg=>{addUser(2,'old');addAssistant(2,arg,true);replyOverride={status:'completed',server_id:'fixture',response:{content:[{type:'text',text:'valid relay'}]}};}", t.COMMAND)
    t.install(page); t.enable(page, "granted-tools")
    after = page.evaluate(STATE)["status"]
    t.turn(page, 5, 4, "valid relay", '{"target":"fixture","tool":"read","args":{}}')
    try:
        page.wait_for_function("calls.length===1 && document.querySelector('textarea').value.includes('valid relay')", timeout=8000)
        ok += 1
    except Exception:
        bad += 1
        print("BAD", round(time.monotonic() - begin, 1), "after-enable", after, json.dumps(page.evaluate(STATE), ensure_ascii=False)[:900], flush=True)
    try:
        next(gen)
    except StopIteration:
        pass
print("worker", os.getpid(), "ok", ok, "bad", bad, flush=True)
