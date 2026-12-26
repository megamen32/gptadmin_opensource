// ==UserScript==
// @name         MCP Bridge
// @namespace    mcp-bridge
// @version      2.3.20
// @description  Universal MCP bridge for any chat LLM — ChatGPT, DeepSeek, Qwen, Yandex Alice, Z.ai
// @author       admin
// @downloadURL  https://raw.githubusercontent.com/megamen32/bezhands/main/public/mcp-bridge.user.js
// @updateURL    https://raw.githubusercontent.com/megamen32/bezhands/main/public/mcp-bridge.user.js
// @match        *://chatgpt.com/*
// @match        *://chat.deepseek.com/*
// @match        *://chat.z.ai/*
// @match        *://tongyi.aliyun.com/*
// @match        *://qwenlm.github.io/*
// @match        *://chat.qwenlm.ai/*
// @match        *://chat.qwen.ai/*
// @match        *://ya.ru/*
// @match        *://yandex.ru/*
// @match        *://alice.yandex.ru/*
// @match        *://chat.yandex.ru/*
// @connect      mcp.bezrabotnyi.com
// @grant        GM_xmlhttpRequest
// @grant        GM_setValue
// @grant        GM_getValue
// @grant        GM_registerMenuCommand
// @run-at       document-idle
// ==/UserScript==

(function () {
  'use strict';

  // ═══════════════════════════════════════════════════════════════
  //  CONFIG
  // ═══════════════════════════════════════════════════════════════
  const DEFAULT_HUB = 'https://mcp.bezrabotnyi.com';

  function hubUrl()       { return GM_getValue('hub_url', DEFAULT_HUB); }
  function accessToken()  { return GM_getValue('oauth_access_token', ''); }
  function oauthClientId(){ return GM_getValue('oauth_client_id', ''); }
  function oauthState()   { return GM_getValue('oauth_state', ''); }
  function oauthVerifier(){ return GM_getValue('oauth_verifier', ''); }
  function autoEnter()   { return GM_getValue('auto_enter', true); }
  function compactMode() { return GM_getValue('compact_prompt', true); }
  function toolbarPosition() { return GM_getValue('toolbar_position', 'bottom-right'); }
  let bridgeInstructionContext = '';
  let bridgeInstructionOwner = '';
  let bridgeProfileInstructions = '';

  // ═══════════════════════════════════════════════════════════════
  //  SITE-SPECIFIC INPUT SELECTORS
  // ═══════════════════════════════════════════════════════════════
  const SITE_INPUTS = {
    'chat.qwen.ai':       ['textarea.message-input-textarea', 'textarea[placeholder]', '#prompt-textarea'],
    'chat.deepseek.com':  ['textarea[placeholder="Message DeepSeek"]', 'textarea.ds-scroll-area', 'textarea[placeholder]'],
    'chat.z.ai':          ['textarea[placeholder]', '[contenteditable="true"]', 'textarea'],
    'chatgpt.com':        ['#prompt-textarea', 'textarea[placeholder]', '[contenteditable="true"]'],
    'ya.ru':              ['textarea[placeholder]', '[contenteditable="true"]', 'textarea'],
    'chat.yandex.ru':     ['textarea[placeholder]', '[contenteditable="true"]', 'textarea'],
    'alice.yandex.ru':    ['textarea[placeholder]', '[contenteditable="true"]', 'textarea'],
  };

  const SITE_SEND_BUTTONS = {
    'chat.z.ai':         ['button.sendMessageButton'],
    'chat.qwen.ai':      ['button.send-button', 'button[aria-label="Отправить"]'],
    'alice.yandex.ru': ['button[data-testid="oknyx"]', 'button[aria-label="Отправить"]'],
  };

  function findInput() {
    const host = location.hostname;
    const sels = SITE_INPUTS[host] || [];
    for (const s of sels) { const el = document.querySelector(s); if (el) return el; }
    const fallbacks = ['#prompt-textarea', 'textarea[placeholder]', '[contenteditable="true"]', 'textarea'];
    for (const s of fallbacks) { const el = document.querySelector(s); if (el) return el; }
    return null;
  }

  function readInputText(el) {
    return el.tagName === 'TEXTAREA' || el.tagName === 'INPUT'
      ? el.value
      : (el.innerText || el.textContent || '');
  }

  const DEEPSEEK_SEND = 'div[role="button"].ds-button--primary.ds-button--filled.ds-button--circle._52c986b';
  const BRIDGE_UI = '#mcp-toolbar, #mcp-settings, #mcp-held-result-dialog, .mcp-inline-play';

  function visibleAndEnabled(button) {
    return !button.closest(BRIDGE_UI) && !button.disabled &&
      button.getAttribute('aria-disabled') !== 'true' &&
      !button.classList.contains('ds-button--disabled') && button.getClientRects().length > 0;
  }

  function deepSeekSendButton(el) {
    const composer = el?.parentElement?.parentElement;
    if (!composer || location.hostname !== 'chat.deepseek.com') return null;
    const matches = [...composer.querySelectorAll(DEEPSEEK_SEND)];
    return matches.length === 1 && visibleAndEnabled(matches[0]) ? matches[0] : null;
  }

  function composerSendButton(el) {
    if (location.hostname === 'chat.deepseek.com') return deepSeekSendButton(el);
    const selectors = [
      ...(SITE_SEND_BUTTONS[location.hostname] || []),
      'button[data-testid*="send" i]',
      'button[aria-label*="send" i]',
      'button[aria-label*="отправить" i]',
      'button[title*="send" i]',
      'button[title*="отправить" i]',
    ];
    // Bridge toolbar actions describe sending too: never search globally.
    const roots = [el.closest('form')];
    let parent = el.parentElement;
    for (let i = 0; i < 5 && parent && parent !== document.body; i++, parent = parent.parentElement) roots.push(parent);
    for (const root of roots.filter(Boolean)) {
      for (const selector of selectors) {
        const matches = [...root.querySelectorAll(selector)].filter(visibleAndEnabled);
        if (matches.length === 1) return matches[0];
        if (matches.length > 1) return null;
      }
    }
    return null;
  }

  function autoSubmitInserted(el, expectedText, onResult, guard = null) {
    if (!autoEnter()) return;
    let attempts = 0;
    const finish = sent => {
      if (typeof onResult === 'function') onResult(sent);
    };
    const submitWhenReady = () => {
      // Never submit into another conversation or after the draft was edited.
      if (!autoEnter() || (guard && !guard()) || findInput() !== el ||
          readInputText(el) !== expectedText) {
        finish(false);
        return;
      }
      const sendButton = composerSendButton(el);
      if (sendButton && (location.hostname !== 'chat.deepseek.com' || deepSeekComposerIdle())) {
        const nativeDeepSeek = location.hostname === 'chat.deepseek.com';
        const before = nativeDeepSeek ? deepSeekTurns() : null;
        const chat = autoChatKey();
        armAutoTurn(expectedText);
        sendButton.click();
        if (nativeDeepSeek && before) {
          // Editor clearing is necessary but not sufficient: prove a new
          // matching user row appeared, never click again on uncertainty.
          const keys = new Set(before.map(row => row.key));
          let checks = 0;
          const confirm = () => {
            if (autoChatKey() !== chat || findInput() !== el) { finish(false); return; }
            const rows = deepSeekTurns();
            if (confirmedDeepSeekSend(keys, rowFacts(rows), expectedText, readInputText(el).trim() === '')) {
              finish(true);
              return;
            }
            if (++checks < 15) setTimeout(confirm, 180);
            else finish(false);
          };
          setTimeout(confirm, 180);
        } else setTimeout(() => finish(readInputText(el).trim() === ''), 400);
        return;
      }
      const form = el.closest('form');
      const submitButton = [...(form?.querySelectorAll('button[type="submit"]') || [])]
        .find(visibleAndEnabled);
      if (location.hostname !== 'chat.deepseek.com' && submitButton) {
        submitButton.click();
        setTimeout(() => finish(readInputText(el).trim() === ''), 400);
        return;
      }
      attempts += 1;
      if (attempts < 10) {
        setTimeout(submitWhenReady, 180);
        return;
      }
      // DeepSeek's native primary circle is not available during generation.
      if (location.hostname === 'chat.deepseek.com') {
        finish(false);
        return;
      }
      if (form?.requestSubmit) {
        form.requestSubmit();
        setTimeout(() => finish(readInputText(el).trim() === ''), 400);
        return;
      }
      el.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', code: 'Enter', keyCode: 13, bubbles: true }));
      el.dispatchEvent(new KeyboardEvent('keypress', { key: 'Enter', code: 'Enter', keyCode: 13, bubbles: true }));
      el.dispatchEvent(new KeyboardEvent('keyup', { key: 'Enter', code: 'Enter', keyCode: 13, bubbles: true }));
      setTimeout(() => finish(readInputText(el).trim() === ''), 400);
    };
    setTimeout(submitWhenReady, 300);
  }

  // ═══════════════════════════════════════════════════════════════
  //  REACT-COMPATIBLE INPUT
  // ═══════════════════════════════════════════════════════════════
  function setInputText(text, onAutoSubmitResult, guard = null) {
    const el = findInput();
    if (!el) return false;

    if (el.tagName === 'TEXTAREA' || el.tagName === 'INPUT') {
      try {
        const proto = el.tagName === 'TEXTAREA'
          ? HTMLTextAreaElement.prototype
          : HTMLInputElement.prototype;
        const setter = Object.getOwnPropertyDescriptor(proto, 'value').set;
        setter.call(el, text);
      } catch { el.value = text; }
      el.dispatchEvent(new Event('input', { bubbles: true }));
      el.dispatchEvent(new Event('change', { bubbles: true }));
      el.focus();

      autoSubmitInserted(el, text, onAutoSubmitResult, guard);
      return true;
    }

    if (el.contentEditable === 'true') {
      el.focus();
      document.execCommand('selectAll', false, null);
      document.execCommand('insertText', false, text);
      el.dispatchEvent(new InputEvent('input', { bubbles: true, inputType: 'insertText', data: text }));
      autoSubmitInserted(el, text, onAutoSubmitResult, guard);
      return true;
    }
    return false;
  }

  // ═══════════════════════════════════════════════════════════════
  //  CLIPBOARD
  // ═══════════════════════════════════════════════════════════════
  async function copyToClipboard(text) {
    try {
      const copied = await Promise.race([
        navigator.clipboard.writeText(text).then(() => true, () => false),
        new Promise(resolve => setTimeout(() => resolve(false), 1200)),
      ]);
      if (copied) return true;
    }
    catch {
    }
    const ta = document.createElement('textarea');
    ta.value = text; ta.style.cssText = 'position:fixed;left:-9999px';
    document.body.appendChild(ta); ta.select();
    try { return document.execCommand('copy'); } catch { return false; }
    finally { ta.remove(); }
  }

  async function readClipboard() {
    try { return await navigator.clipboard.readText(); }
    catch { return null; }
  }

  // ═══════════════════════════════════════════════════════════════
  //  TOAST
  // ═══════════════════════════════════════════════════════════════
  function toast(msg, ms = 2500) {
    let t = document.getElementById('mcp-toast');
    if (!t) {
      t = document.createElement('div');
      t.id = 'mcp-toast';
      document.body.appendChild(t);
    }
    t.textContent = msg;
    t.style.cssText = `
      position:fixed; bottom:80px; left:50%; transform:translateX(-50%);
      z-index:9999999; padding:8px 18px; border-radius:8px;
      background:#313244; color:#cdd6f4; font:13px/1.4 system-ui,sans-serif;
      box-shadow:0 4px 16px rgba(0,0,0,.4); opacity:1; transition:opacity .3s;
    `;
    clearTimeout(t._tm);
    t._tm = setTimeout(() => { t.style.opacity = '0'; }, ms);
  }

  // ═══════════════════════════════════════════════════════════════
  //  BRIDGE API (GM_xmlhttpRequest — no CORS issues)
  // ═══════════════════════════════════════════════════════════════
  let oauthContinuation = null;

  function requireOAuthConnection(action = 'MCP data', resumeAfterOAuth = null) {
    const token = accessToken();
    if (token) return token;
    if (resumeAfterOAuth) {
      oauthContinuation = resumeAfterOAuth;
      try { beginOAuthFromClick(); }
      catch (error) {
        oauthContinuation = null;
        toast(`Could not open Hub authorization: ${error.message}`, 5000);
      }
      return null;
    }
    toast(`${action} is locked: connect this Hub from ⚙ settings`, 5000);
    openSettings();
    return null;
  }

  function api(method, path, body, timeoutMs = 40000, strictHttp = false) {
    return new Promise((resolve, reject) => {
      const url = hubUrl() + path;
      const headers = { 'Content-Type': 'application/json' };
      const token = accessToken();
      if (token) headers.Authorization = `Bearer ${token}`;
      GM_xmlhttpRequest({
        method, url,
        headers,
        data: body ? JSON.stringify(body) : undefined,
        timeout: timeoutMs,
        onload(r) {
          if (strictHttp && !(r.status >= 200 && r.status < 300)) {
            reject(new Error('Unverified MCP HTTP status: ' + r.status));
            return;
          }
          const ct = (r.responseHeaders || '').match(/content-type:\s*([^\r\n]+)/i);
          const isJson = ct && /json/i.test(ct[1]);
          if (isJson) { try { resolve(JSON.parse(r.responseText)); return; } catch {} }
          if (strictHttp) { reject(new Error('Unverified MCP JSON response')); return; }
          resolve(r.responseText);
        },
        onerror(error) { reject(new Error(`Hub request failed: ${error?.error || error?.message || 'network or @connect permission denied'}`)); },
        ontimeout() { reject(new Error('bridge timeout')); },
      });
    });
  }

  function randomBase64Url(bytes = 32) {
    const data = crypto.getRandomValues(new Uint8Array(bytes));
    let binary = '';
    data.forEach(byte => { binary += String.fromCharCode(byte); });
    return btoa(binary).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/g, '');
  }

  async function pkceChallenge(verifier) {
    const digest = await crypto.subtle.digest('SHA-256', new TextEncoder().encode(verifier));
    let binary = '';
    new Uint8Array(digest).forEach(byte => { binary += String.fromCharCode(byte); });
    return btoa(binary).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/g, '');
  }

  function oauthForm(path, fields) {
    return new Promise((resolve, reject) => {
      GM_xmlhttpRequest({
        method: 'POST',
        url: hubUrl() + path,
        headers: { 'Content-Type': 'application/x-www-form-urlencoded' },
        data: new URLSearchParams(fields).toString(),
        timeout: 40000,
        onload(r) {
          try { resolve(JSON.parse(r.responseText)); }
          catch { reject(new Error('Hub returned invalid OAuth data')); }
        },
        onerror(error) { reject(new Error(`Hub OAuth request failed: ${error?.error || error?.message || 'network or @connect permission denied'}`)); },
        ontimeout() { reject(new Error('OAuth connection timeout')); },
      });
    });
  }

  function beginOAuthFromClick() {
    // Open synchronously in the trusted click handler. Chrome blocks window.open
    // after the crypto and network awaits needed to prepare the OAuth request.
    const popup = window.open('about:blank', 'gptadmin-oauth', 'popup,width=560,height=720');
    if (!popup) throw new Error('Allow the OAuth popup and try again');
    connectOAuth(popup).catch(error => {
      try { popup.close(); } catch {}
      oauthContinuation = null;
      toast(`OAuth error: ${error.message}`, 5000);
    });
  }

  async function connectOAuth(popup) {
    const callback = `${hubUrl()}/connect/callback`;
    const pendingClientId = oauthClientId();
    const pendingState = oauthState();
    const pendingVerifier = oauthVerifier();
    const resumePending = Boolean(pendingClientId && pendingState && pendingVerifier);
    const verifier = resumePending ? pendingVerifier : randomBase64Url(48);
    const state = resumePending ? pendingState : randomBase64Url(24);
    const challenge = await pkceChallenge(verifier);
    const registration = resumePending
      ? { client_id: pendingClientId }
      : await api('POST', '/register', { redirect_uris: [callback] });
    if (!registration.client_id) throw new Error(registration.error_description || 'Hub did not register this client');
    if (!resumePending) {
      GM_setValue('oauth_client_id', registration.client_id);
      GM_setValue('oauth_state', state);
      GM_setValue('oauth_verifier', verifier);
    }
    const query = new URLSearchParams({
      response_type: 'code', client_id: registration.client_id, redirect_uri: callback,
      resource: hubUrl(), scope: 'gptadmin.read gptadmin.exec', state,
      code_challenge: challenge, code_challenge_method: 'S256',
    });
    popup.location.href = `${hubUrl()}/oauth/authorize?${query}`;
    toast('Complete authorization in the Hub popup');
  }

  window.addEventListener('message', async (event) => {
    if (event.origin !== new URL(hubUrl()).origin || event.data?.type !== 'gptadmin-oauth-callback') return;
    if (!event.data.state || event.data.state !== oauthState()) { toast('OAuth state mismatch', 5000); return; }
    try {
      const token = await oauthForm('/oauth/token', {
        grant_type: 'authorization_code', code: event.data.code,
        client_id: oauthClientId(), redirect_uri: `${hubUrl()}/connect/callback`,
        resource: hubUrl(), code_verifier: oauthVerifier(),
      });
      if (!token.access_token) throw new Error(token.error_description || 'Hub did not issue a connection');
      GM_setValue('oauth_access_token', token.access_token);
      GM_setValue('oauth_state', '');
      GM_setValue('oauth_verifier', '');
      refreshToolbarVisibility();
      toast('Hub connection ready');
      const resume = oauthContinuation;
      oauthContinuation = null;
      if (resume) await resume();
    } catch (error) { toast(`OAuth error: ${error.message}`, 5000); }
  });

  class UnverifiedToolReceipt extends Error {}

  async function mcpCall(name, argumentsValue = {}, strictHttp = false) {
    const id = Date.now();
    const response = await api('POST', '/mcp', {
      jsonrpc: '2.0', id, method: 'tools/call',
      params: { name, arguments: argumentsValue },
    }, ['discover', 'schema'].includes(name) ? 15000 : 40000, strictHttp);
    if (strictHttp && (!response || response.jsonrpc !== '2.0' || response.id !== id ||
        (!Object.hasOwn(response, 'result') && !Object.hasOwn(response, 'error')))) {
      throw new Error('Unverified MCP JSON-RPC receipt');
    }
    if (strictHttp && (Object.hasOwn(response,'result') === Object.hasOwn(response,'error')))
      throw new UnverifiedToolReceipt('Ambiguous MCP JSON-RPC terminal receipt');
    if (response.error) throw new Error(response.error.message || JSON.stringify(response.error));
    if (strictHttp && !validMcpToolReceipt(response.result))
      throw new UnverifiedToolReceipt('Unverified MCP tool result; inspect the Hub before retrying.');
    const payload = response.result?.structuredContent || response.result || response;
    if (strictHttp && response.result?.isError === true) return {isError:true, result:payload};
    return payload;
  }

  async function promptForTarget(target, compact) {
    const schema = await mcpCall('schema', { target });
    const tools = schema.response?.tools || schema.tools || [];
    const owner = accessToken();
    if (owner !== bridgeInstructionOwner) {
      bridgeInstructionOwner = owner;
      bridgeInstructionContext = '';
      bridgeProfileInstructions = '';
    }
    bridgeInstructionContext = schema.context || schema.response?.context || bridgeInstructionContext;
    bridgeProfileInstructions = schema.instructions || schema.response?.instructions || bridgeProfileInstructions;
    const lines = [`Tools for ${target}:`];
    if (bridgeProfileInstructions) lines.push('Current profile instructions:', bridgeProfileInstructions);
    for (const tool of tools) lines.push(`  ${tool.name || 'tool'}(${compact ? 'args' : JSON.stringify(tool.inputSchema || {})})`);
    return lines.join('\n');
  }

  function MCP_USAGE_PROMPT() { return [
    'Use only the exact target IDs listed below. You cannot run shell, SSH, or other server commands directly. For every requested MCP operation, reply with one fenced `mcp` JSON block using {"target":"...","tool":"...","args":{...}}; never claim a command ran or invent output. Use MCP Tools to load one target’s tool details; in Code Mode, use `mcp.schema` when a tool schema is needed.',
    'For multi-step work or several independent commands, use ONE Bez Hands Code Mode call: target `hub`, tool `exec`, with an async JavaScript body in `args.code`. If needed, load independent schemas together with `await Promise.all([...])`, then start all independent `mcp.call(target, tool, args)` calls together with another `await Promise.all([...])`. Do not wait for one independent command before starting another or split them into separate tool-call rounds. Use sequential `await` only when a later call depends on an earlier result. Separate displayed `mcp` blocks are separate clicks and are not automatically parallel. The Code Mode body must explicitly `return` its final value, for example `return await Promise.all(...)`; bare `await` and `console.log(...)` alone produce no returned result.',
    'Use only exact target IDs present in the current Bez Hands target list or returned by `mcp.discover`; never guess or invent a hostname/target alias. If a requested target is missing, report it as unavailable and do not call it. Run every available requested target once, in the same `Promise.all`, and label any unavailable targets separately.',
    'Before returning, check that there is one distinct call for every available requested target in the same `Promise.all`, and that the returned object is keyed by each exact target ID. Use per-call `.catch(error => ({error:String(error)}))` so one unavailable/failing call does not hide the other parallel results. A one-item `Promise.all` does not satisfy a request for several available targets.',
    "For example, for several available shell hosts, use `const rows = await Promise.all(targets.map(async target => [target, await mcp.call(target, 'shell_exec', {cmd:'uptime'}).catch(error => ({error:String(error)}))])); return rows.reduce((out, [target, result]) => { out[target] = result; return out; }, {});`; set `targets` only to exact IDs from the current target list. Use `hub.ro` for read-only code; `mcp.discover`, `mcp.search`, `mcp.schema`, `mcp.job`, and `mcp.expand` are available in Code Mode.",
    'For shell hosts, use the exact tool `shell_exec` and the argument shape `{cmd:"..."}`. Preserve each result in an object keyed by the exact target ID; do not flatten different hosts into an anonymous array.',
    'Follow the current profile instructions included with the selected target. Code Mode still follows this connection’s access profile and approval rules; it has no direct filesystem, environment, or network access. The bridge attaches the current same-profile instruction context to the call. ' + (activeAutoScope() ? 'Automatic execution is enabled only for new completed replies in this DeepSeek chat. For a call reply with only one exact fenced mcp JSON block, no examples or prose. ' + (activeAutoScope()?.mode === 'hub-ro' ? 'Automatic mode permits only target hub, tool ro.' : 'Current Hub grants and approval rules still apply.') + '' : 'The bridge does not run a call until its inline play button is clicked or `Exec clipboard` is used.') + ' Wait for the actual Bridge result before reporting completion; if it has not arrived, say the operation is pending.'
  ].join('\n'); }
  // ═══════════════════════════════════════════════════════════════
  //  MCP JSON PARSING
  // ═══════════════════════════════════════════════════════════════
  function extractMcpJson(text) {
    if (!text) return null;
    const trimmed = text.trim();
    // Fast path: pure JSON
    if (trimmed.startsWith('{')) {
      try {
        const o = JSON.parse(trimmed);
        if ((o.target || o.agent) && o.tool) return normalizeMcpJson(o);
      } catch {}
    }
    // Bracket-counting extraction: find each '{' and its matching '}'
    // This handles nested JSON like {"args":{"url":"..."}} which regex can't do
    for (let i = 0; i < text.length; i++) {
      if (text[i] !== '{') continue;
      let depth = 0;
      for (let j = i; j < text.length; j++) {
        if (text[j] === '{') depth++;
        else if (text[j] === '}') depth--;
        if (depth === 0) {
          try {
            const o = JSON.parse(text.substring(i, j + 1));
            if ((o.target || o.agent) && o.tool) return normalizeMcpJson(o);
          } catch {}
          break; // Found matching '}', move to next '{'
        }
      }
    }
    return null;
  }

  function normalizeMcpJson(o) {
    return {
      target: o.target || o.agent,
      tool: o.tool,
      args: o.args || o.arguments || o.params || {},
    };
  }

  // ═══════════════════════════════════════════════════════════════
  //  EXECUTE MCP CALL
  // ═══════════════════════════════════════════════════════════════
  // Autoplay is DeepSeek-only until another site's role/completion contract
  // is proven. Authorization remains the existing Hub OAuth.
  // BEGIN pure DeepSeek decisions (explicit observations, time and settings in; decisions out).
  function classifyDeepSeekRows({listCount, populatedCount, messageCount, items}) {
    if (!listCount || populatedCount > 1) return null;
    if (!populatedCount) return [];
    const rows = [], keys = new Set();
    let highestPositive = 0;
    for (const item of items) {
      if (!item.owned || !/^-?[1-9][0-9]*$/.test(item.rawKey)) return null;
      const key = Number(item.rawKey);
      if (!Number.isSafeInteger(key) || keys.has(key) || (key > 0 && key <= highestPositive) ||
          item.messageCount !== 1 || item.contentCount > 1 || !item.messageOwned) return null;
      const assistant = item.contentCount === 1;
      // Live positive user keys require the observed user-only marker; older negative keys remain valid.
      if (assistant && (item.userMarker || key <= 0 || !item.containsContent)) return null;
      if (!assistant && !item.userMarker && key > 0) return null;
      const role = assistant ? 'assistant' : 'user';
      if (item.footerCount > 1 || (role === 'user' && item.footerCount)) return null;
      rows.push({key,role,completed:assistant && item.footerCount === 1});
      keys.add(key);
      if (key > 0) highestPositive = key;
    }
    return rows.length && messageCount === rows.length ? rows : null;
  }
  function userTurnMatchesText(raw, expected) {
    const normalize = text => text.replace(/\s+/g, ' ').trim();
    if (normalize(raw) === normalize(expected)) return true;
    const withoutFences = text => normalize(text.replace(/^\s*[\x60]{3}(?:json|mcp)?\s*$/gm, ''));
    return withoutFences(raw) === withoutFences(expected);
  }
  function confirmedDeepSeekSend(before, rows, expected, editorCleared) {
    const high=Math.max(0,...before);
    return Boolean(editorCleared && rows?.some(row =>
      row.role === 'user' && !before.has(row.key) && (row.key<0 || row.key>high) && userTurnMatchesText(row.text, expected)));
  }
  function parseAutoCommand({oneDirectBlock,onlyBlock,quoted,language,raw}) {
    if (!oneDirectBlock || !onlyBlock || quoted || language !== 'mcp' || !raw || raw.length > 65536) return null;
    try {
      const cmd = JSON.parse(raw);
      if (!cmd || Array.isArray(cmd) || typeof cmd !== 'object' ||
          Object.keys(cmd).sort().join(',') !== 'args,target,tool' ||
          ![cmd.target,cmd.tool].every(value=>typeof value==='string' && value.length<=160 && /^\S+$/.test(value)) ||
          !cmd.args || typeof cmd.args !== 'object' || Array.isArray(cmd.args)) return null;
      return {cmd,raw};
    } catch { return null; }
  }
  function decideAutoExecution(intent, {rows,now,candidate,claimed,busy,editorReady,mode,count,claimedCount,runLimit}) {
    if (!intent || !rows) return {kind:'wait'};
    if (now-intent.opened > 5*60*1000) return {kind:'clear'};
    const latest=rows[rows.length-1], user=rows[rows.length-2];
    if (!latest || !user || latest.role !== 'assistant' || user.role !== 'user' ||
        latest.key<=intent.high || (user.key>0 && (user.key<=intent.high || user.key>=latest.key)) ||
        intent.before.has(latest.key) || intent.before.has(user.key) ||
        !userTurnMatchesText(user.text,intent.expected)) return {kind:'wait'};
    if (!latest.completed) return {kind:'observe',observed:{key:latest.key,user:user.key}};
    if (intent.observed?.key!==latest.key || intent.observed?.user!==user.key) return {kind:'wait'};
    if (!candidate || claimed) return {kind:'clear'};
    if (!intent.confirmation || intent.confirmation.raw!==candidate.raw)
      return {kind:'confirm',confirmation:{raw:candidate.raw,at:now}};
    if (now-intent.confirmation.at<650 || busy) return {kind:'wait'};
    if (!editorReady) return {kind:'pause',reason:'Auto-execute paused: editor or completion is ambiguous.'};
    if (mode === 'hub-ro' && (candidate.cmd.target !== 'hub' || candidate.cmd.tool !== 'ro'))
      return {kind:'pause',reason:'Auto-execute paused: this chat is opted in for Hub ro only. Use manual play or choose current Hub grants.'};
    if (claimedCount>=1024 || count>=runLimit)
      return {kind:'pause',reason:'Auto-execute session limit reached; reload or use manual play.'};
    return {kind:'execute',origin:{userKey:user.key,assistantKey:latest.key,userText:user.text,raw:candidate.raw}};
  }
  function isRecord(value) {
    return Boolean(value && typeof value === 'object' && !Array.isArray(value));
  }
  function validMcpToolReceipt(value) {
    if (!isRecord(value) || (Object.hasOwn(value,'isError') && typeof value.isError!=='boolean') ||
        (Object.hasOwn(value,'resultType') && value.resultType!=='complete')) return false;
    const structured=isRecord(value.structuredContent) && Object.keys(value.structuredContent).length>0;
    const content=Array.isArray(value.content) && value.content.length>0 &&
      value.content.every(item=>isRecord(item) &&
        ((item.type==='text' && typeof item.text==='string') ||
         (['image','audio'].includes(item.type) && typeof item.data==='string' && typeof item.mimeType==='string') ||
         (item.type==='resource' && isRecord(item.resource) && typeof item.resource.uri==='string') ||
         (item.type==='resource_link' && typeof item.uri==='string' && typeof item.name==='string')));
    return Boolean((!Object.hasOwn(value,'content') || Array.isArray(value.content) &&
      (value.content.length===0 || content)) &&
      (!Object.hasOwn(value,'structuredContent') || isRecord(value.structuredContent)) &&
      (structured || content));
  }
  function validRelayReceipt(value) {
    if (!isRecord(value) || value.status!=='completed' || typeof value.server_id!=='string' ||
        !value.server_id.trim() || !isRecord(value.response) || !Object.keys(value.response).length) return false;
    const body=value.response;
    if (Object.hasOwn(body,'content') || Object.hasOwn(body,'structuredContent') || Object.hasOwn(body,'isError')) {
      const payload=body.structuredContent;
      return validMcpToolReceipt(body) && body.isError!==true &&
        !(payload?.error || payload?.executed===false || (isRecord(payload) && Object.hasOwn(payload,'status') && payload.status!=='completed'));
    }
    return !(body.error || body.executed===false || (Object.hasOwn(body,'status') && body.status!=='completed'));
  }
  function observedAutoTail(high, pending, rows) {
    const latest=rows?.[rows.length-1];
    const nextHigh=Math.max(high,0,...(rows || []).map(row=>row.key));
    return {high:nextHigh, invalid:Boolean(pending && (!latest || latest.key!==pending.assistantKey || nextHigh>pending.assistantKey))};
  }
  function trustedAutoMode({requested,existing,affirmed,selected,shown,contextMatches,scopeSelected}) {
    if (!requested || !contextMatches) return null;
    const reduction=scopeSelected && existing==='granted-tools' && selected==='hub-ro';
    if ((affirmed || reduction) && shown===selected && ['hub-ro','granted-tools'].includes(selected)) return selected;
    return existing || null;
  }
  function autoOriginMatches(origin, generation, rows, raw) {
    if (!origin || generation !== origin.generation || !rows) return false;
    const latest=rows[rows.length-1], user=rows[rows.length-2];
    return Boolean(latest && user && latest.role==='assistant' && latest.completed && user.role==='user' &&
      latest.key===origin.assistantKey && user.key===origin.userKey && user.text===origin.userText && raw===origin.raw);
  }
  // END pure DeepSeek decisions.

  let autoScope = null;
  let executionBusy = false;
  let autoConfirmTimer = null;
  const autoClaimed = new Set();
  const AUTO_RUN_LIMIT = 20;

  function autoChatKey() {
    return location.hostname === 'chat.deepseek.com' &&
      /^\/a\/chat\/s\/[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\/?$/.test(location.pathname)
      ? location.origin + location.pathname.replace(/\/$/, '') : '';
  }
  function scopeMatches(scope) {
    return Boolean(scope && autoScope === scope && autoChatKey() === scope.chat &&
      accessToken() === scope.token && hubUrl() === scope.hub);
  }
  function activeAutoScope() {
    if (autoScope && !scopeMatches(autoScope)) { autoScope = null; updateAutoIndicator(); }
    return autoScope && !autoScope.paused ? autoScope : null;
  }

  function deepSeekTurns() {
    const lists = [...document.querySelectorAll('.ds-virtual-list-visible-items')];
    const populated = lists.filter(list => list.querySelector(
      '[data-virtual-list-item-key], .ds-message, .ds-assistant-message-main-content'));
    const list=populated[0], observed=[];
    for (const item of list?.querySelectorAll('[data-virtual-list-item-key]') || []) {
      const messages=item.querySelectorAll('.ds-message'), contents=item.querySelectorAll('.ds-assistant-message-main-content');
      const message=messages[0], content=contents[0] || null;
      const footers=[...item.querySelectorAll('[role="button"][aria-label="Читать вслух"], [role="button"][aria-label="Read aloud"]')]
        .filter(el=>!el.closest(BRIDGE_UI) && (!content || !content.contains(el)));
      observed.push({item,message,content,facts:{
        owned:item.closest('.ds-virtual-list-visible-items')===list && !item.querySelector('[data-virtual-list-item-key]'),
        rawKey:item.getAttribute('data-virtual-list-item-key'),messageCount:messages.length,contentCount:contents.length,
        messageOwned:message?.closest('[data-virtual-list-item-key]')===item,
        containsContent:Boolean(message && content && message.contains(content)),
        userMarker:Boolean(message?.classList.contains('d29f3d7d')),footerCount:footers.length,
      }});
    }
    const rows=classifyDeepSeekRows({listCount:lists.length,populatedCount:populated.length,
      messageCount:list?.querySelectorAll('.ds-message').length || 0,items:observed.map(row=>row.facts)});
    return rows && rows.map((row,i)=>({...row,item:observed[i].item,message:observed[i].message,content:observed[i].content}));
  }
  function rowFacts(rows) {
    return rows && rows.map(({key,role,completed,message})=>({key,role,completed,text:message.innerText || message.textContent || ''}));
  }
  function deepSeekComposerIdle() {
    const rows = deepSeekTurns();
    if (!rows) return !document.querySelector('.ds-message');
    const latest = rows[rows.length - 1];
    return !latest || (latest.role === 'assistant' && latest.completed);
  }
  function updateAutoIndicator() {
    const badge = document.getElementById('mcp-auto-status');
    if (!badge) return;
    const text = !autoScope ? '' : autoScope.paused ? 'AUTO paused' : 'AUTO ' + (AUTO_RUN_LIMIT-autoScope.count) + ' left';
    if (badge.textContent !== text) badge.textContent = text;
    if (badge.hidden !== !autoScope) badge.hidden = !autoScope;
    const held=document.getElementById('mcp-auto-held-result');
    const showHeld=Boolean(scopeMatches(autoScope) && autoScope.heldResult);
    if (held && held.hidden === showHeld) held.hidden=!showHeld;
    if (!showHeld) document.getElementById('mcp-held-result-dialog')?.remove();
  }
  function inspectHeldAutoResult() {
    if (!scopeMatches(autoScope) || !autoScope.heldResult) return;
    document.getElementById('mcp-held-result-dialog')?.remove();
    const dialog=document.createElement('dialog');dialog.id='mcp-held-result-dialog';
    const title=document.createElement('p');title.textContent='Held MCP result — inspect only; no command is executed.';
    const pre=document.createElement('pre');pre.textContent=autoScope.heldResult;
    const close=document.createElement('button');close.type='button';close.textContent='Close';
    close.addEventListener('click',event=>{if(event.isTrusted)dialog.close();});
    dialog.addEventListener('close',()=>dialog.remove());
    dialog.append(title,pre,close);document.body.append(dialog);dialog.showModal();
  }

  function setAutoExecute(enabled, mode = 'hub-ro') {
    if (!enabled) { autoScope = null; updateAutoIndicator(); return false; }
    const active=activeAutoScope();
    if (active?.mode === mode) return true;
    // Reducing an existing grant never depends on an idle chat. Disarm any
    // unadmitted turn and invalidate an in-flight result's automatic follow-up;
    // the already dispatched call is not repeated or represented as cancelled.
    if (active?.mode==='granted-tools' && mode==='hub-ro') {
      active.mode=mode; active.intent=null; active.generation++;
      updateAutoIndicator(); return true;
    }
    if (!['hub-ro','granted-tools'].includes(mode)) return false;
    const chat = autoChatKey(), token = accessToken(), rows = deepSeekTurns();
    if (!chat || !token || !rows || !deepSeekComposerIdle()) {
      toast('Auto-execute requires a connected, idle DeepSeek chat with verified message roles.', 5000);
      return false;
    }
    autoScope = {chat,token,hub:hubUrl(),intent:null,paused:false,mode,count:0,generation:0,heldResult:null,high:Math.max(0,...rows.map(row=>row.key)),pendingOrigin:null,originInvalid:false};
    updateAutoIndicator();
    return true;
  }
  function pauseAuto(scope, reason) {
    if (scopeMatches(scope)) {
      scope.paused = true;
      scope.intent = null;
      updateAutoIndicator();
      toast(reason, 5000);
    }
  }
  function armAutoTurn(text) {
    const scope = activeAutoScope(), rows = deepSeekTurns();
    if (!scope || !rows || !deepSeekComposerIdle() || !text.trim()) return;
    observeAutoTail(scope,rows);
    scope.generation++;
    scope.intent = {before:new Set(rows.map(row=>row.key)),
      high:scope.high,
      expected:text,opened:Date.now(),observed:null,confirmation:null};
  }

  window.addEventListener('pagehide', () => setAutoExecute(false));
  window.addEventListener('popstate', () => activeAutoScope());
  if (window.navigation) {
    window.navigation.addEventListener('navigate', event => {
      const url = new URL(event.destination.url);
      if (autoScope && url.origin + url.pathname.replace(/\/$/, '') !== autoScope.chat) setAutoExecute(false);
    });
  }

  // A trusted local composer action or Bridge's own scoped send starts a
  // turn. Merely mounting old/virtualized messages cannot arm it.
  document.addEventListener('click', event => {
    if (!event.isTrusted || !activeAutoScope()) return;
    const input = findInput(), button = deepSeekSendButton(input);
    if (input && button && button.contains(event.target)) armAutoTurn(readInputText(input));
  }, true);
  document.addEventListener('keydown', event => {
    if (!event.isTrusted || !activeAutoScope() || event.key !== 'Enter' ||
        event.shiftKey || event.altKey || event.ctrlKey || event.metaKey || event.isComposing) return;
    const input = findInput();
    if (input && event.target === input && deepSeekSendButton(input)) armAutoTurn(readInputText(input));
  }, true);

  function exactAutoCommand(content) {
    if (!content) return null;
    const blocks=content.querySelectorAll('.md-code-block'), block=blocks[0];
    const banner=block?.querySelector(':scope > .md-code-block-banner-wrap span.d813de27');
    const pre=block?.querySelector(':scope > pre');
    return parseAutoCommand({oneDirectBlock:blocks.length===1 && block.parentElement===content,
      onlyBlock:![...content.childNodes].some(n=>n!==block && (n.nodeType!==Node.TEXT_NODE || n.textContent.trim())),
      quoted:Boolean(block?.closest('blockquote')),language:banner?.textContent.trim(),raw:pre?.textContent.trim()});
  }

  function observeAutoTail(scope,rows) {
    const observation=observedAutoTail(scope.high,scope.pendingOrigin,rows);
    scope.high=observation.high;
    if (observation.invalid) scope.originInvalid=true;
  }
  function scanAutoExecute() {
    const scope=activeAutoScope(), rows=deepSeekTurns();
    if (scopeMatches(autoScope)) observeAutoTail(autoScope,rows);
    if (!scope?.intent || !rows) return;
    if (rows.at(-1)?.key>0 && rows.at(-1).key<scope.high) { scope.intent=null; return; }
    const latest=rows[rows.length-1], candidate=latest?.completed ? exactAutoCommand(latest.content) : null;
    const claim=scope.chat+'|'+latest?.key, input=findInput();
    const decision=decideAutoExecution(scope.intent,{rows:rowFacts(rows),now:Date.now(),candidate,
      claimed:autoClaimed.has(claim),busy:executionBusy,editorReady:Boolean(input && !readInputText(input).trim() && deepSeekComposerIdle()),
      mode:scope.mode,count:scope.count,claimedCount:autoClaimed.size,runLimit:AUTO_RUN_LIMIT});
    switch(decision.kind) {
      case 'clear': scope.intent=null; return;
      case 'observe': scope.intent.observed=decision.observed; scope.intent.confirmation=null; return;
      case 'confirm': scope.intent.confirmation=decision.confirmation; clearTimeout(autoConfirmTimer); autoConfirmTimer=setTimeout(scanAutoExecute,800); return;
      case 'pause': pauseAuto(scope,decision.reason); return;
      case 'execute': break;
      default: return;
    }
    const origin={...decision.origin,generation:scope.generation};
    scope.pendingOrigin=origin;
    scope.originInvalid=false;
    autoClaimed.add(claim);
    scope.intent=null;
    scope.count++;
    if (scope.count >= AUTO_RUN_LIMIT) pauseAuto(scope,'Auto-execute run limit reached; explicitly re-enable to continue.');
    else updateAutoIndicator();
    void execMcp(candidate.cmd,latest.content.querySelector('.mcp-inline-play'),scope,origin);
  }
  function originStillCurrent(scope, origin) {
    if (!scopeMatches(scope)) return false;
    const rows=deepSeekTurns(), latest=rows?.[rows.length-1];
    observeAutoTail(scope,rows);
    return scope.pendingOrigin===origin && !scope.originInvalid &&
      autoOriginMatches(origin,scope.generation,rowFacts(rows),exactAutoCommand(latest?.content)?.raw);
  }
  function holdAutoResult(scope, text) {
    if (scopeMatches(scope)) { scope.heldResult=text; updateAutoIndicator(); }
  }

  async function execMcp(cmd, inlineBtn, scope = null, origin = null) {
    if (executionBusy || (scope && !scopeMatches(scope))) { toast("MCP execution already busy or chat changed"); return; }
    executionBusy = true;
    try {
    const token = requireOAuthConnection('MCP execution');
    if (!token) {
      if (inlineBtn) { flashBtn(inlineBtn, 'error'); }
      return;
    }

    // A deliberate manual play consumes this assistant turn for autoplay,
    // but remains available for an explicitly requested manual replay.
    if (!scope && inlineBtn && activeAutoScope()) {
      const item = inlineBtn.closest('[data-virtual-list-item-key]');
      const key = Number(item?.getAttribute('data-virtual-list-item-key'));
      if (key > 0) autoClaimed.add(autoChatKey() + '|' + key);
    }

    // Animate inline button if present
    if (inlineBtn) setInlineLoading(inlineBtn, true);

    const label = `${cmd.target}/${cmd.tool}`;
    let resultStr, isError = false, unverifiedReceipt=false;

    try {
      const context = bridgeInstructionOwner === token ? bridgeInstructionContext : '';
      const args = { ...(cmd.args || {}) };
      let result;
      if (cmd.target === 'hub') {
        if (context) args.context = context;
        result = await mcpCall(cmd.tool, args, Boolean(scope));
      } else {
        result = await api('POST', '/mcp-relay/call', {
          target: cmd.target,
          tool: cmd.tool,
          args,
          ...(context ? { context } : {}),
          idempotency_key: "browser-extension-" + randomBase64Url(16),
        }, 40000, Boolean(scope));
      }

      if (scope && cmd.target!=='hub' && !validRelayReceipt(result) &&
          !(isRecord(result) && (result.error || result.status==='failed' || result.executed===false)))
        throw new UnverifiedToolReceipt('Unverified MCP relay terminal receipt; inspect the Hub before retrying.');
      if (scope && (!result || typeof result !== 'object' || Array.isArray(result))) {
        pauseAuto(scope, 'Auto-execute paused: uncertain MCP transport response.');
        isError = true;
        resultStr = 'Unverified transport response; inspect the Hub before retrying.';
      } else if (result && (result.error || result.isError === true || result.status === 'failed' || result.executed === false)) {
        isError = true;
        const error = result.error || result;
        resultStr = typeof error === 'string' ? error : JSON.stringify(error, null, 2);
      } else {
        if (scope && isRecord(result) && Object.hasOwn(result,'status') && result.status !== 'completed') {
          throw new UnverifiedToolReceipt('MCP operation has no terminal receipt; inspect the Hub before retrying.');
        }
        const payload = result?.result ?? result?.response ?? result;
        resultStr = typeof payload === 'string' ? payload : JSON.stringify(payload, null, 2);
      }
    } catch (err) {
      isError = true;
      unverifiedReceipt=err instanceof UnverifiedToolReceipt;
      resultStr = err.message || String(err);
    }

    // Build result text
    const prefix = isError ? `[MCP Error: ${label}]` : `[MCP Result: ${label}]`;
    const bt = '`'.repeat(3);
    const fullText = `${prefix}\n${bt}json\n${resultStr}\n${bt}`;

    let inserted = false;
    if (scope) {
      if (isError) pauseAuto(scope, 'Auto-execute paused after an error; inspect the result before retrying.');
      const guard = () => originStillCurrent(scope, origin);
      const input = findInput();
      if (unverifiedReceipt) holdAutoResult(scope,fullText);
      else if (guard() && input && !readInputText(input).trim()) {
        if (autoEnter()) {
          inserted = await new Promise(resolve => {
            if (!setInputText(fullText, sent => {
              if (!sent) { holdAutoResult(scope,fullText); pauseAuto(scope, 'Auto-execute paused: result send was not confirmed.'); }
              resolve(true);
            }, guard)) resolve(false);
          });
        } else inserted = setInputText(fullText, undefined, guard);
      } else {
        holdAutoResult(scope,fullText);
        pauseAuto(scope, 'Auto-execute paused: result not inserted into a changed or occupied chat.');
      }
      if (!inserted) holdAutoResult(scope,fullText);
      // Unlike manual play, unsolicited automatic execution never copies data
      // outside the chat to the system clipboard.
    } else {
      inserted = setInputText(fullText);
      void copyToClipboard(fullText).catch(() => false);
    }

    // Animate inline button
    if (inlineBtn) {
      setInlineLoading(inlineBtn, false);
      flashBtn(inlineBtn, isError ? 'error' : 'success');
    }

    toast(
      (isError ? 'MCP error' : 'MCP done') + ': ' + label +
      (inserted ? ' — pasted' : scope ? ' — not inserted' : ' — clipboard only'),
      isError ? 4000 : 2500
    );
    } finally {
      executionBusy = false;
      if (scope?.pendingOrigin===origin) scope.pendingOrigin=null;
      if (activeAutoScope()?.intent) scanAutoExecute();
    }
  }

  // ═══════════════════════════════════════════════════════════════
  //  INLINE PLAY BUTTONS (per MCP block)
  // ═══════════════════════════════════════════════════════════════
  const processedBlocks = new WeakSet();

  function scanAndInjectPlayButtons() {
    // Strategy 1: ChatGPT — <code> inside <pre>
    document.querySelectorAll('pre > code').forEach(block => {
      // Skip if inside Alisa CodeBlock (Strategy 5 handles it)
      if (block.closest('div.CodeBlock')) return;
      tryInjectPlay(block, () => block.textContent);
    });

    // Strategy 2: DeepSeek — div.md-code-block > pre
    document.querySelectorAll('.md-code-block').forEach(block => {
      const pre = block.querySelector('pre');
      if (pre) tryInjectPlay(block, () => pre.textContent);
    });

    // Strategy 3: Qwen — pre.qwen-markdown-code with Monaco Editor
    // Structure: pre.qwen-markdown-code > .qwen-markdown-code-header + .qwen-markdown-code-body.mcp
    // The code-body contains a Monaco Editor whose textContent is polluted with
    // line numbers, aria labels, etc. We extract clean text from .view-lines instead.
    document.querySelectorAll('pre.qwen-markdown-code').forEach(pre => {
      if (processedBlocks.has(pre)) return;
      const codeBody = pre.querySelector('.qwen-markdown-code-body');
      if (!codeBody) return;

      // Clean text extractor: use Monaco's .view-lines
      // innerText respects CSS visibility (excludes line-number gutters),
      // while textContent includes everything (line numbers, aria labels, etc.)
      const textExtractor = () => {
        const viewLines = codeBody.querySelector('.view-lines');
        if (viewLines) {
          // Try innerText first (CSS-aware, excludes hidden line numbers)
          const text = viewLines.innerText;
          if (text && text.trim()) return text;
        }
        // Fallback: build text from mtk* spans line by line
        const viewLinesEl = codeBody.querySelector('.view-lines');
        if (viewLinesEl) {
          const lines = [];
          viewLinesEl.querySelectorAll('.view-line').forEach(vl => {
            let lineText = '';
            vl.querySelectorAll('span[class*="mtk"]').forEach(span => {
              lineText += span.textContent;
            });
            if (lineText.trim()) lines.push(lineText);
          });
          if (lines.length > 0) return lines.join('\n');
        }
        // Fallback: try textarea.inputarea (Monaco's hidden accessibility textarea)
        const inputTa = codeBody.querySelector('textarea.inputarea, textarea.ime-text-area');
        if (inputTa && inputTa.value) return inputTa.value;
        // Last resort: full code-body textContent (dirty but bracket-counting parser can handle it)
        return codeBody.textContent;
      };

      const cmd = extractMcpJson(textExtractor());
      if (!cmd) return;

      processedBlocks.add(pre);
      if (pre.querySelector('.mcp-inline-play')) return;

      // Create play button
      const btn = document.createElement('button');
      btn.className = 'mcp-inline-play';
      btn.innerHTML = '▶';
      btn.title = `Execute: ${cmd.target}/${cmd.tool}`;
      btn.addEventListener('click', async (e) => {
        if (!e.isTrusted) return;
        e.stopPropagation();
        e.preventDefault();
        const currentCmd = extractMcpJson(textExtractor()) || cmd;
        await execMcp(currentCmd, btn);
      });

      // Inject into Qwen's code header actions (next to copy/download buttons)
      const headerActions = pre.querySelector('.qwen-markdown-code-header-actions');
      if (headerActions) {
        const actionItem = document.createElement('div');
        actionItem.className = 'qwen-markdown-code-header-action-item';
        actionItem.style.cssText = 'display:flex;align-items:center;justify-content:center;';
        actionItem.appendChild(btn);
        btn.style.width = '22px';
        btn.style.height = '22px';
        btn.style.fontSize = '10px';
        headerActions.insertBefore(actionItem, headerActions.firstChild);
      } else {
        // Fallback: absolute position on the pre
        pre.style.position = 'relative';
        btn.style.position = 'absolute';
        btn.style.top = '6px';
        btn.style.right = '40px';
        btn.style.zIndex = '10';
        pre.appendChild(btn);
      }

      // Subtle highlight
      pre.style.outline = '1px solid rgba(137,180,250,.25)';
      pre.style.borderRadius = '6px';
    });

    // Strategy 4: Generic <pre> fallback
    document.querySelectorAll('pre').forEach(block => {
      if (block.closest('.md-code-block') || block.querySelector('code')) return;
      if (block.classList.contains('qwen-markdown-code')) return;  // already handled
      if (block.querySelector('.qwen-markdown-code-body, [class*="markdown-code-body"]')) return;
      if (block.closest('div.CodeBlock')) return;  // Alisa — Strategy 5
      tryInjectPlay(block, () => block.textContent);
    });

    // Strategy 5: Yandex Alisa — div.CodeBlock with language-mcp header
    // Structure: div.CodeBlock > .CodeBlock-Header > .CodeBlock-HeaderTitle="mcp"
    //            + .CodeBlock-HeaderActions (where we inject the play button)
    //            + .CodeBlock-Content > pre.CodeBlock-ContentPre > code.language-mcp
    document.querySelectorAll('div.CodeBlock').forEach(block => {
      if (processedBlocks.has(block)) return;

      // Check language label
      const headerTitle = block.querySelector('.CodeBlock-HeaderTitle');
      if (!headerTitle) return;
      const lang = headerTitle.textContent.trim().toLowerCase();
      if (lang !== 'mcp' && lang !== 'json') return;

      const code = block.querySelector('code');
      if (!code) return;

      const textExtractor = () => code.textContent;
      const cmd = extractMcpJson(textExtractor());
      if (!cmd) return;

      processedBlocks.add(block);
      if (block.querySelector('.mcp-inline-play')) return;

      // Create play button
      const btn = document.createElement('button');
      btn.className = 'mcp-inline-play';
      btn.innerHTML = '▶';
      btn.title = `Execute: ${cmd.target}/${cmd.tool}`;
      btn.addEventListener('click', async (e) => {
        if (!e.isTrusted) return;
        e.stopPropagation();
        e.preventDefault();
        const currentCmd = extractMcpJson(textExtractor()) || cmd;
        await execMcp(currentCmd, btn);
      });

      // Inject into CodeBlock-HeaderActions (next to existing Copy/Collapse buttons)
      const headerActions = block.querySelector('.CodeBlock-HeaderActions');
      if (headerActions) {
        btn.style.position = 'relative';
        btn.style.marginRight = '6px';
        btn.style.flexShrink = '0';
        headerActions.insertBefore(btn, headerActions.firstChild);
      } else {
        // Fallback: absolute position on the block
        block.style.position = 'relative';
        btn.style.position = 'absolute';
        btn.style.top = '6px';
        btn.style.right = '40px';
        btn.style.zIndex = '10';
        block.appendChild(btn);
      }

      // Subtle highlight on the block
      block.style.outline = '1px solid rgba(137,180,250,.25)';
      block.style.borderRadius = '6px';
    });

    // Strategy 6: Z.ai — custom markdown code cards are divs, not <pre>/<code>.
    // Their first child is the language label and the remaining text contains
    // the serialized MCP JSON. Keep detection narrow so ordinary cards are skipped.
    document.querySelectorAll('.markdown-prose > div.relative.my-2.flex.flex-col').forEach(block => {
      const language = block.firstElementChild?.textContent.trim().toLowerCase();
      if (language !== 'mcp') return;
      tryInjectPlay(block, () => block.innerText);
    });
  }

  function tryInjectPlay(container, textExtractor) {
    if (processedBlocks.has(container) || container.closest(BRIDGE_UI)) return;
    const text = textExtractor();
    const cmd = extractMcpJson(text);
    if (!cmd) return;

    processedBlocks.add(container);

    // Skip if already has a play button
    if (container.querySelector('.mcp-inline-play')) return;

    // Create play button
    const btn = document.createElement('button');
    btn.className = 'mcp-inline-play';
    btn.innerHTML = '▶';
    btn.title = `Execute: ${cmd.target}/${cmd.tool}`;
    btn.addEventListener('click', async (e) => {
      if (!e.isTrusted) return;
      e.stopPropagation();
      e.preventDefault();
      // Re-extract in case DOM changed
      const currentCmd = extractMcpJson(textExtractor()) || cmd;
      await execMcp(currentCmd, btn);
    });

    // Find a good insertion point
    const header = container.querySelector('.flex.items-center, .code-header, [class*="header"], [class*="toolbar"]');
    if (header) {
      header.style.display = 'flex';
      header.style.alignItems = 'center';
      header.style.gap = '6px';
      btn.style.position = 'relative';
      header.appendChild(btn);
    } else {
      // Absolute position top-right of the code block
      container.style.position = 'relative';
      btn.style.position = 'absolute';
      btn.style.top = '6px';
      btn.style.right = '40px'; // leave room for copy button
      btn.style.zIndex = '10';
      container.appendChild(btn);
    }

    // Subtle highlight on the block
    container.style.outline = '1px solid rgba(137,180,250,.25)';
    container.style.borderRadius = '6px';
  }

  function setInlineLoading(btn, loading) {
    if (loading) {
      btn.classList.add('loading');
      btn.innerHTML = '';
    } else {
      btn.classList.remove('loading');
      btn.innerHTML = '▶';
    }
  }

  function flashBtn(btn, type) {
    btn.classList.add(type);
    setTimeout(() => btn.classList.remove(type), 1500);
  }

  // ═══════════════════════════════════════════════════════════════
  //  STYLES
  // ═══════════════════════════════════════════════════════════════
  const CSS = `
    /* ── floating toolbar ── */
    #mcp-toolbar {
      position: fixed; z-index: 2147483647;
      display: flex; flex-direction: row; gap: 6px; align-items: center;
    }
    #mcp-toolbar.mcp-pos-top-center {
      top: 16px; left: 50%; right: auto; bottom: auto;
      transform: translateX(-50%); align-items: center;
    }
    #mcp-toolbar.mcp-pos-top-left {
      top: 16px; left: 16px; right: auto; bottom: auto;
      transform: none; align-items: flex-start;
    }
    #mcp-toolbar.mcp-pos-top-right {
      top: 16px; right: 16px; left: auto; bottom: auto;
      transform: none; align-items: flex-end;
    }
    #mcp-toolbar.mcp-pos-bottom-left {
      bottom: 16px; left: 16px; right: auto; top: auto;
      transform: none; align-items: flex-start;
    }
    #mcp-toolbar.mcp-pos-bottom-right {
      bottom: 16px; right: 16px; left: auto; top: auto;
      transform: none; align-items: flex-end;
    }
    #mcp-toolbar.mcp-pos-bottom-center {
      bottom: 16px; left: 50%; right: auto; top: auto;
      transform: translateX(-50%); align-items: center;
    }

    .mcp-btn {
      display: inline-flex; align-items: center; gap: 6px;
      padding: 8px 14px; border-radius: 8px; border: 1px solid rgba(255,255,255,.1);
      background: #1e1e2e; color: #cdd6f4;
      font: 600 12px/1 'Inter', system-ui, sans-serif;
      cursor: pointer; white-space: nowrap; transition: background .15s, transform .1s, opacity .15s;
      box-shadow: 0 2px 8px rgba(0,0,0,.35); user-select: none;
    }
    #mcp-toolbar:not(.mcp-open) .mcp-btn-exec,
    #mcp-toolbar:not(.mcp-open) .mcp-btn-gear,
    #mcp-toolbar.mcp-no-key .mcp-btn-exec { display: none; }
    #mcp-auto-status[hidden], #mcp-auto-held-result[hidden] { display: none !important; }
    #mcp-held-result-dialog { max-width:min(90vw,800px); max-height:85vh; padding:16px; color:#cdd6f4; background:#1e1e2e; border:1px solid #585b70; border-radius:8px; }
    #mcp-held-result-dialog pre { max-height:60vh; overflow:auto; white-space:pre-wrap; overflow-wrap:anywhere; }
    .mcp-btn-main { border-color: rgba(137,180,250,.4); background: #181825; }
    .mcp-btn-main .chev { color: #89b4fa; font-size: 10px; transition: transform .15s; }
    #mcp-toolbar.mcp-open .mcp-btn-main .chev { transform: rotate(180deg); }
    .mcp-btn:hover { background: #313244; }
    .mcp-btn:active { transform: scale(.96); }
    .mcp-btn .icon { font-size: 14px; line-height: 1; }

    /* MCP All — indigo */
    .mcp-btn-all { border-color: rgba(99,102,241,.3); }
    .mcp-btn-all:hover { background: #2a2a40; }

    /* MCP — purple */
    .mcp-btn-agent { border-color: rgba(139,92,246,.3); }
    .mcp-btn-agent:hover { background: #2a2a40; }

    /* Exec clipboard — green, prominent */
    .mcp-btn-exec {
      border-color: rgba(16,185,129,.35); padding: 9px 16px;
    }
    .mcp-btn-exec:hover { background: #2a2a40; }

    /* Settings gear */
    .mcp-btn-gear {
      padding: 6px 10px; border-radius: 6px; font-size: 14px;
      border-color: rgba(255,255,255,.08);
    }

    /* key indicator dot on gear */
    .mcp-btn-gear .key-dot {
      width: 6px; height: 6px; border-radius: 50%;
      display: inline-block; margin-left: 4px;
    }
    .key-dot.set { background: #a6e3a1; }
    .key-dot.unset { background: #f38ba8; animation: mcp-pulse 1.5s ease-in-out infinite; }

    @keyframes mcp-pulse {
      0%, 100% { opacity: 1; }
      50% { opacity: .4; }
    }

    /* ── inline play button (per MCP block) ── */
    .mcp-inline-play {
      display: inline-flex; align-items: center; justify-content: center;
      width: 26px; height: 26px; border-radius: 50%;
      background: #6366f1; color: #fff; border: none; cursor: pointer;
      font-size: 11px; line-height: 1; vertical-align: middle;
      transition: background .15s, transform .1s; flex-shrink: 0;
      box-shadow: 0 1px 4px rgba(0,0,0,.3);
    }
    .mcp-inline-play:hover { background: #818cf8; transform: scale(1.1); }
    .mcp-inline-play:active { transform: scale(.95); }
    .mcp-inline-play.loading {
      background: #45475a; pointer-events: none;
      animation: mcp-spin .8s linear infinite;
    }
    .mcp-inline-play.loading::after {
      content: ''; display: block; width: 16px; height: 16px;
      border: 2px solid rgba(255,255,255,.2); border-top-color: #89b4fa;
      border-radius: 50%;
    }
    .mcp-inline-play.success { background: #10b981; }
    .mcp-inline-play.error { background: #ef4444; }

    @keyframes mcp-spin { to { transform: rotate(360deg); } }

    /* ── settings panel ── */
    #mcp-settings {
      display: none; position: fixed; bottom: 70px; right: 16px; z-index: 2147483646;
      width: 360px; padding: 18px; border-radius: 12px;
      background: #1e1e2e; border: 1px solid rgba(255,255,255,.1);
      box-shadow: 0 8px 32px rgba(0,0,0,.5); color: #cdd6f4;
      font: 13px/1.5 'Inter', system-ui, sans-serif;
    }
    #mcp-settings.open { display: block; }
    #mcp-settings h3 {
      margin: 0 0 14px; font-size: 15px; color: #89b4fa;
      display: flex; align-items: center; gap: 8px;
    }
    .mcp-field { margin-bottom: 12px; }
    .mcp-field label {
      display: block; margin-bottom: 3px; color: #a6adc8; font-size: 11px;
      font-weight: 600; text-transform: uppercase; letter-spacing: .5px;
    }
    .mcp-field input[type=text], .mcp-field input[type=password], .mcp-field select {
      width: 100%; padding: 7px 10px; border-radius: 6px;
      border: 1px solid rgba(255,255,255,.1); background: #181825; color: #cdd6f4;
      font: 13px/1.4 'SF Mono', 'Fira Code', monospace; box-sizing: border-box;
    }
    .mcp-field input:focus, .mcp-field select:focus {
      outline: none; border-color: #89b4fa;
      box-shadow: 0 0 0 2px rgba(137,180,250,.2);
    }
    .mcp-check {
      display: flex; align-items: center; gap: 8px;
      margin-bottom: 10px; cursor: pointer; user-select: none;
    }
    .mcp-check input { margin: 0; accent-color: #89b4fa; }
    .mcp-check span { color: #cdd6f4; font-size: 13px; }
    .mcp-settings-footer {
      margin-top: 14px; padding-top: 12px;
      border-top: 1px solid rgba(255,255,255,.06);
      display: flex; justify-content: space-between; align-items: center;
    }
    .mcp-save-btn {
      padding: 6px 18px; border-radius: 6px; border: none; cursor: pointer;
      font: 600 12px system-ui; color: #1e1e2e; background: #89b4fa;
      transition: background .15s;
    }
    .mcp-save-btn:hover { background: #74c7ec; }
    .mcp-key-status { font-size: 11px; color: #6c7086; }

    /* ── agent dropdown ── */
    .mcp-dropdown {
      display: none; position: fixed; bottom: auto; right: 16px;
      min-width: 280px; max-height: 360px; overflow-y: auto;
      border-radius: 10px; background: #1e1e2e;
      border: 1px solid rgba(255,255,255,.1);
      box-shadow: 0 8px 32px rgba(0,0,0,.5); z-index: 2147483646;
    }
    .mcp-dropdown.open { display: block; }
    .mcp-dropdown-item {
      padding: 10px 14px; cursor: pointer; color: #cdd6f4;
      font: 12px/1.4 system-ui; border-bottom: 1px solid rgba(255,255,255,.04);
      display: flex; align-items: center; gap: 8px;
    }
    .mcp-dropdown-item:hover { background: #313244; }
    .mcp-dropdown-item:last-child { border-bottom: none; }
    .mcp-dropdown-item .agent-id { color: #89b4fa; font-weight: 600; font-family: monospace; }
    .mcp-dropdown-item .agent-arrow { color: #6c7086; margin-left: auto; }
  `;

  // ═══════════════════════════════════════════════════════════════
  //  SETTINGS PANEL
  // ═══════════════════════════════════════════════════════════════
  function createSettingsPanel() {
    const panel = document.createElement('div');
    panel.id = 'mcp-settings';
    renderSettingsContent(panel);
    document.body.appendChild(panel);
    return panel;
  }

  function renderSettingsContent(panel) {
    const connected = Boolean(accessToken());
    panel.innerHTML = `
      <h3>⚙ MCP Bridge Settings</h3>

      <div class="mcp-field">
        <label>Hub URL</label>
        <input type="text" id="mcp-cfg-url" value="${esc(hubUrl())}" placeholder="${DEFAULT_HUB}">
      </div>

      <div class="mcp-field">
        <label>Hub connection <span style="color:${connected ? '#a6e3a1' : '#f38ba8'}">(${connected ? 'ready' : 'not connected'})</span></label>
        <button type="button" id="mcp-connect">${connected ? 'Reconnect with OAuth' : 'Connect with OAuth'}</button>
      </div>

      <label class="mcp-check">
        <input type="checkbox" id="mcp-cfg-autoenter" ${autoEnter() ? 'checked' : ''}>
        <span>Auto-send inserted prompts and MCP results</span>
      </label>

      <label class="mcp-check">
        <input type="checkbox" id="mcp-cfg-autoexecute" ${activeAutoScope() ? 'checked' : ''} ${autoChatKey() ? '' : 'disabled'}>
        <span>Auto-execute new completed MCP commands in this DeepSeek chat (up to 20 calls, until reload/navigation)</span>
      </label>
      <div class="mcp-field">
        <label>Auto-execute scope (Hub approval rules still apply)</label>
        <select id="mcp-cfg-autoscope">
          <option value="hub-ro">Hub ro only (read-only)</option>
          <option value="granted-tools" ${activeAutoScope()?.mode === 'granted-tools' ? 'selected' : ''}>Current Hub grants — may perform writes</option>
        </select>
      </div>

      <label class="mcp-check">
        <input type="checkbox" id="mcp-cfg-compact" ${compactMode() ? 'checked' : ''}>
        <span>Compact prompt (fewer tokens)</span>
      </label>

      <div class="mcp-field">
        <label>Toolbar position</label>
        <select id="mcp-cfg-position">
          <option value="top-center" ${toolbarPosition() === 'top-center' ? 'selected' : ''}>Top center (default)</option>
          <option value="top-left" ${toolbarPosition() === 'top-left' ? 'selected' : ''}>Top left</option>
          <option value="top-right" ${toolbarPosition() === 'top-right' ? 'selected' : ''}>Top right</option>
          <option value="bottom-left" ${toolbarPosition() === 'bottom-left' ? 'selected' : ''}>Bottom left</option>
          <option value="bottom-center" ${toolbarPosition() === 'bottom-center' ? 'selected' : ''}>Bottom center</option>
          <option value="bottom-right" ${toolbarPosition() === 'bottom-right' ? 'selected' : ''}>Bottom right</option>
        </select>
      </div>

      <div class="mcp-settings-footer">
        <div class="mcp-key-status">
          Hotkeys: <kbd style="background:#313244;padding:1px 5px;border-radius:3px;font-size:10px">Alt+K</kbd> settings
          <kbd style="background:#313244;padding:1px 5px;border-radius:3px;font-size:10px;margin-left:4px">Alt+E</kbd> exec
        </div>
        <button class="mcp-save-btn" id="mcp-cfg-save">Save</button>
      </div>
    `;

    // Never treat a page-mutated checkbox or select as user consent. The
    // permission decision uses trusted changes on these exact rendered controls.
    const checkbox=panel.querySelector('#mcp-cfg-autoexecute');
    const selector=panel.querySelector('#mcp-cfg-autoscope');
    const initialChat=autoChatKey(), initialToken=accessToken(), initialHub=hubUrl();
    let affirmed=false, scopeSelected=false, selected=activeAutoScope()?.mode || 'hub-ro';
    // Programmatic checkbox .click() can yield trusted input/change events.
    // Require the trusted pointer/key activation, then the trusted click.
    let checkboxActivation=false, selectorActivation=false;
    checkbox.closest('label').addEventListener('pointerdown',event=>{
      checkboxActivation=event.isTrusted && event.button===0;
    });
    checkbox.addEventListener('keydown',event=>{
      checkboxActivation=event.isTrusted && event.key===' ';
    });
    checkbox.addEventListener('click',event=>{
      affirmed=Boolean(checkboxActivation && event.isTrusted && checkbox.checked);
      checkboxActivation=false;
    });
    checkbox.addEventListener('blur',()=>{checkboxActivation=false;});
    selector.addEventListener('pointerdown',event=>{
      selectorActivation=event.isTrusted && event.button===0;
    });
    selector.addEventListener('keydown',event=>{
      if (event.isTrusted && ['ArrowDown','ArrowUp','Home','End',' ','Enter'].includes(event.key)) selectorActivation=true;
    });
    selector.addEventListener('change',event=>{
      if (selectorActivation && event.isTrusted && ['hub-ro','granted-tools'].includes(selector.value)) { selected=selector.value; scopeSelected=true; }
      selectorActivation=false;
    });
    selector.addEventListener('blur',()=>{selectorActivation=false;});
    panel.querySelector('#mcp-cfg-save').addEventListener('click', (event) => {
      const url = document.getElementById('mcp-cfg-url').value.trim().replace(/\/+$/, '');
      GM_setValue('hub_url', url || DEFAULT_HUB);
      GM_setValue('auto_enter', document.getElementById('mcp-cfg-autoenter').checked);
      GM_setValue('compact_prompt', document.getElementById('mcp-cfg-compact').checked);
      GM_setValue('toolbar_position', document.getElementById('mcp-cfg-position').value);
      const requestedAuto=checkbox.checked;
      if (event.isTrusted) {
        const existing=activeAutoScope()?.mode;
        const mode=trustedAutoMode({requested:requestedAuto,existing,affirmed,selected,shown:selector.value,scopeSelected,
          contextMatches:initialChat===autoChatKey() && initialToken===accessToken() && initialHub===hubUrl()});
        if (!requestedAuto || !mode) setAutoExecute(false);
        else setAutoExecute(true,mode);
      }
      applyToolbarPosition();
      refreshToolbarVisibility();
      panel.classList.remove('open');
      toast('Settings saved');
    });
    panel.querySelector('#mcp-connect').addEventListener('click', () => {
      try { beginOAuthFromClick(); }
      catch (error) { toast(`OAuth error: ${error.message}`, 5000); }
    });
  }

  function updateKeyDot() {
    const dot = document.querySelector('.key-dot');
    if (!dot) return;
    dot.className = 'key-dot ' + (accessToken() ? 'set' : 'unset');
  }

  function refreshToolbarVisibility() {
    const toolbar = document.getElementById('mcp-toolbar');
    if (!toolbar) return;
    toolbar.classList.toggle('mcp-no-key', !accessToken());
    updateKeyDot();
  }

  function applyToolbarPosition() {
    const toolbar = document.getElementById('mcp-toolbar');
    if (!toolbar) return;
    toolbar.classList.remove(
      'mcp-pos-top-left', 'mcp-pos-top-center', 'mcp-pos-top-right',
      'mcp-pos-bottom-left', 'mcp-pos-bottom-center', 'mcp-pos-bottom-right'
    );
    const pos = toolbarPosition();
    const allowed = new Set(['top-left', 'top-center', 'top-right', 'bottom-left', 'bottom-center', 'bottom-right']);
    toolbar.classList.add('mcp-pos-' + (allowed.has(pos) ? pos : 'top-center'));
  }

  // ═══════════════════════════════════════════════════════════════
  //  TOOLBAR
  // ═══════════════════════════════════════════════════════════════
  function buildToolbar() {
    const style = document.createElement('style');
    style.textContent = CSS;
    document.head.appendChild(style);

    const toolbar = document.createElement('div');
    toolbar.id = 'mcp-toolbar';

    // ── Settings panel ──
    createSettingsPanel();

    // ── Bridge menu ──
    const btnMain = document.createElement('button');
    btnMain.className = 'mcp-btn mcp-btn-main';
    btnMain.innerHTML = '<span class="icon">🧩</span> Bez Hands MCP <span class="chev">▾</span>';
    btnMain.title = 'Bez Hands MCP Bridge. Use MCP All to load Hub instructions or MCP Tools to choose a target.';
    btnMain.setAttribute('aria-label', 'Bez Hands MCP Bridge menu. Use MCP All to load Hub instructions or MCP Tools to choose a target.');
    btnMain.addEventListener('click', (e) => {
      e.stopPropagation();
      toolbar.classList.toggle('mcp-open');
    });

    // ── MCP All ──
    const btnAll = document.createElement('button');
    btnAll.className = 'mcp-btn mcp-btn-all mcp-action mcp-secure';
    btnAll.innerHTML = '<span class="icon">📡</span> MCP All';
    btnAll.title = 'Connect to Bez Hands Server, load its instructions and tools for all targets, and auto-send the setup prompt when enabled';
    btnAll.setAttribute('aria-label', 'MCP All: connect to Bez Hands Server, load this profile’s instructions and available targets, and send the setup prompt');
    btnAll.addEventListener('click', injectAll);

    // ── MCP (agent select) ──
    const btnAgent = document.createElement('button');
    btnAgent.className = 'mcp-btn mcp-btn-agent mcp-action mcp-secure';
    btnAgent.innerHTML = '<span class="icon">🔌</span> MCP Tools';
    btnAgent.title = 'Connect to Bez Hands Server, choose one target, and auto-send its tool instructions when enabled';
    btnAgent.setAttribute('aria-label', 'MCP Tools: connect to Bez Hands Server, choose one target, and load its tool instructions');
    btnAgent.addEventListener('click', toggleAgentDropdown);

    // ── Agent dropdown ──
    const dropdown = document.createElement('div');
    dropdown.className = 'mcp-dropdown';
    document.body.appendChild(dropdown);

    // ── Exec from clipboard ──
    const btnExec = document.createElement('button');
    btnExec.className = 'mcp-btn mcp-btn-exec mcp-action mcp-secure';
    btnExec.innerHTML = '<span class="icon">▶</span> Exec clipboard';
    btnExec.title = 'Execute MCP JSON from clipboard (Alt+E)';
    btnExec.addEventListener('click', execFromClipboard);

    // ── Settings gear ──
    const btnGear = document.createElement('button');
    btnGear.className = 'mcp-btn mcp-btn-gear mcp-action';
    const connected = Boolean(accessToken());
    btnGear.innerHTML = `<span class="icon">⚙</span><span class="key-dot ${connected ? 'set' : 'unset'}"></span>`;
    btnGear.title = 'MCP Bridge Settings (Alt+K)';
    btnGear.addEventListener('click', () => {
      const panel = document.getElementById('mcp-settings');
      // Re-render settings each time to show current values
      renderSettingsContent(panel);
      panel.classList.toggle('open');
    });

    const autoBadge = document.createElement('button');
    autoBadge.className = 'mcp-btn';
    autoBadge.id = 'mcp-auto-status';
    autoBadge.hidden = true;
    autoBadge.title = 'Stop automatic MCP execution in this chat';
    autoBadge.addEventListener('click', event => { if (event.isTrusted) setAutoExecute(false); });
    const heldResult=document.createElement('button');
    heldResult.className='mcp-btn';heldResult.id='mcp-auto-held-result';heldResult.hidden=true;
    heldResult.textContent='Inspect held result';
    heldResult.addEventListener('click',event=>{if(event.isTrusted)inspectHeldAutoResult();});
    toolbar.append(btnMain, btnAll, btnAgent, btnExec, btnGear, autoBadge, heldResult);
    document.body.appendChild(toolbar);
    applyToolbarPosition();
    refreshToolbarVisibility();

    // Close dropdown on outside click
    document.addEventListener('click', (e) => {
      if (!dropdown.contains(e.target) && e.target !== btnAgent) {
        dropdown.classList.remove('open');
      }
      if (!toolbar.contains(e.target) && !dropdown.contains(e.target)) {
        toolbar.classList.remove('mcp-open');
      }
      const panel = document.getElementById('mcp-settings');
      if (panel.classList.contains('open') && !panel.contains(e.target) && e.target !== btnGear && !btnGear.contains(e.target)) {
        panel.classList.remove('open');
      }
    });
  }

  // ═══════════════════════════════════════════════════════════════
  //  MCP ALL
  // ═══════════════════════════════════════════════════════════════
async function injectAll() {
    const token = requireOAuthConnection('MCP All', () => injectAll());
    if (!token) return;
    const btn = document.querySelector('.mcp-btn-all');
    const orig = btn.innerHTML;
    btn.innerHTML = '<span class="icon">⏳</span> Loading...';
    btn.disabled = true;
    try {
      const compact = compactMode();
      const [hubPromptResult, discoveryResult] = await Promise.allSettled([
        promptForTarget('hub', compact),
        mcpCall('discover', {}),
      ]);
      const parts = [MCP_USAGE_PROMPT()];
      const warnings = [];
      if (hubPromptResult.status === 'fulfilled') parts.push(hubPromptResult.value);
      else warnings.push('Hub profile instructions unavailable');
      const servers = discoveryResult.status === 'fulfilled'
        ? discoveryResult.value.servers || []
        : [];
      const targets = servers.map(server => server.server_id || server.agent_id || server.name).filter(Boolean);
      if (targets.length) parts.push(`Bez Hands MCP targets:\n${targets.map(target => `  ${target}`).join('\n')}`);
      else warnings.push('target list unavailable');
      parts.push('Use MCP Tools to load detailed tools for a target.');
      const text = parts.join('\n\n');
      const inserted = setInputText(text, autoEnter() ? sent => {
        const message = sent
          ? 'MCP All — setup prompt sent to chat'
          : 'MCP All — prompt is still in the message box; send it manually';
        toast(warnings.length ? `${message}; ${warnings.join('; ')}` : message);
      } : undefined);
      const copied = await copyToClipboard(text);
      const resultMessage = inserted
        ? autoEnter() ? '' : 'MCP All — instructions are in the message box; send them to the chat'
        : copied ? 'MCP All — instructions copied; paste and send them to the chat'
          : 'MCP All — instructions loaded; open a chat and click MCP Tools';
      if (resultMessage) {
        toast(warnings.length ? `${resultMessage}; ${warnings.join('; ')}` : resultMessage);
      }
    } catch (e) {
      toast(`MCP ${agentId}: ${e.message}`, 5000);
    }
    btn.innerHTML = orig;
    btn.disabled = false;
  }

  // ═══════════════════════════════════════════════════════════════
  //  AGENT SELECT
  // ═══════════════════════════════════════════════════════════════
  let dropdownBtn = null;

  function toggleAgentDropdown(e) {
    e.stopPropagation();
    if (!requireOAuthConnection('MCP agent list', () => openAgentDropdown(e.currentTarget))) return;
    openAgentDropdown(e.currentTarget);
  }

  function openAgentDropdown(btn) {
    const dropdown = document.querySelector('.mcp-dropdown');
    if (dropdown.classList.contains('open')) {
      dropdown.classList.remove('open');
      return;
    }

    const rect = btn.getBoundingClientRect();
    const dropdownWidth = 280;
    const left = Math.max(8, Math.min(rect.left, window.innerWidth - dropdownWidth - 8));
    const below = rect.bottom + 6;
    const above = Math.max(8, rect.top - 366);
    dropdown.style.left = left + 'px';
    dropdown.style.right = 'auto';
    dropdown.style.top = (rect.top < window.innerHeight / 2 ? below : above) + 'px';
    dropdown.style.bottom = 'auto';

    dropdown.innerHTML = '<div class="mcp-dropdown-item" style="color:#6c7086">Loading agents...</div>';
    dropdown.classList.add('open');
    loadAgents(dropdown);
  }

  // Parse compact prompt lines — handles agent IDs containing colons
  // Format: "  agent_id: tool1(...), tool2(...)"
  function parseAgentLine(line) {
    const trimmed = line.trim();
    const match = trimmed.match(/^([a-zA-Z0-9_-]+(?::[a-zA-Z0-9_-]+)*?):\s+\S/);
    if (!match) return null;
    return { agent_id: match[1], display: match[1] };
  }

  async function loadAgents(dropdown) {
    try {
      const discovered = await mcpCall('discover', {});
      const agents = (discovered.servers || []).map(server => ({
        agent_id: server.server_id || server.agent_id || server.name,
        display: server.name || server.server_id || server.agent_id,
      })).filter(agent => agent.agent_id);
      if (!agents.length) {
        dropdown.innerHTML = '<div class="mcp-dropdown-item" style="color:#f38ba8">No agents found</div>';
        return;
      }
      dropdown.innerHTML = '';
      for (const agent of agents.sort((a, b) => a.agent_id.localeCompare(b.agent_id))) {
        const item = document.createElement('div');
        item.className = 'mcp-dropdown-item';
        item.innerHTML = `<span class="agent-id">${esc(agent.display)}</span><span class="agent-arrow">→</span>`;
        item.addEventListener('click', () => {
          dropdown.classList.remove('open');
          injectAgent(agent.agent_id);
        });
        dropdown.appendChild(item);
      }
    } catch (e) {
      dropdown.innerHTML = `<div class="mcp-dropdown-item" style="color:#f38a8a">Error: ${esc(e.message)}</div>`;
    }
  }

  async function injectAgent(agentId) {
    if (!requireOAuthConnection(`MCP ${agentId}`)) return;
    toast(`Loading ${agentId}...`);
    try {
      const text = `${MCP_USAGE_PROMPT()}\n\n${await promptForTarget(agentId, compactMode())}`;
      const inserted = setInputText(text, autoEnter() ? sent => {
        toast(sent
          ? `MCP ${agentId} — setup prompt sent to chat`
          : `MCP ${agentId} — prompt is still in the message box; send it manually`);
      } : undefined);
      const copied = await copyToClipboard(text);
      const resultMessage = inserted
        ? autoEnter() ? '' : `MCP ${agentId} — instructions are in the message box; send them to the chat`
        : copied ? `MCP ${agentId} — instructions copied; paste and send them to the chat`
          : `MCP ${agentId} — instructions loaded; open a chat and click MCP Tools`;
      if (resultMessage) toast(resultMessage);
    } catch (e) {
      toast('Error: ' + e.message, 4000);
    }
  }

  // ═══════════════════════════════════════════════════════════════
  //  EXEC FROM CLIPBOARD
  // ═══════════════════════════════════════════════════════════════
  async function execFromClipboard() {
    const btn = document.querySelector('.mcp-btn-exec');
    const origHtml = btn.innerHTML;

    let clipText = await readClipboard();
    if (!clipText) {
      toast('Cannot read clipboard — copy MCP JSON first', 4000);
      return;
    }

    const cmd = extractMcpJson(clipText);
    if (!cmd) {
      toast('No MCP JSON found in clipboard', 4000);
      return;
    }

    // Show loading state on button
    btn.innerHTML = '<span class="icon">⏳</span> Executing...';
    btn.disabled = true;

    await execMcp(cmd, null);

    btn.innerHTML = origHtml;
    btn.disabled = false;
  }

  // ═══════════════════════════════════════════════════════════════
  //  HOTKEYS
  // ═══════════════════════════════════════════════════════════════
  document.addEventListener('keydown', (e) => {
    if (e.altKey && e.key === 'e') { e.preventDefault(); execFromClipboard(); }
    if (e.altKey && e.key === 'k') { e.preventDefault(); openSettings(); }
    if (e.altKey && e.key === 'm') { e.preventDefault(); injectAll(); }
  });

  function openSettings() {
    const panel = document.getElementById('mcp-settings');
    renderSettingsContent(panel);
    panel.classList.add('open');
    setTimeout(() => {
      const connectButton = document.getElementById('mcp-connect');
      // Only a starting point: never take the focus from a control already in use.
      if (connectButton && !panel.contains(document.activeElement)) connectButton.focus();
    }, 50);
  }

  // ═══════════════════════════════════════════════════════════════
  //  UTILS
  // ═══════════════════════════════════════════════════════════════
  function esc(s) {
    const d = document.createElement('div');
    d.textContent = s;
    return d.innerHTML;
  }

  // ═══════════════════════════════════════════════════════════════
  //  OBSERVER
  // ═══════════════════════════════════════════════════════════════
  let _scanTimer = null;
  const observer = new MutationObserver(() => {
    if (autoScope) scanAutoExecute();
    if (_scanTimer) return;
    _scanTimer = setTimeout(() => { scanAndInjectPlayButtons(); _scanTimer = null; }, 500);
  });

  // ═══════════════════════════════════════════════════════════════
  //  MENU COMMANDS
  // ═══════════════════════════════════════════════════════════════
  function setupMenu() {
    try {
      GM_registerMenuCommand('⚙ Settings (Alt+K)', openSettings);
      GM_registerMenuCommand('📡 MCP All (Alt+M)', injectAll);
      GM_registerMenuCommand('▶ Exec Clipboard (Alt+E)', execFromClipboard);
    } catch { /* Safari may not support GM_registerMenuCommand */ }
  }

  // ═══════════════════════════════════════════════════════════════
  //  INIT
  // ═══════════════════════════════════════════════════════════════
  function init() {
    buildToolbar();
    observer.observe(document.body, { childList: true, subtree: true, characterData: true, attributes: true });
    scanAndInjectPlayButtons();
    setupMenu();
    if (!accessToken()) {
      setTimeout(() => toast('MCP Bridge: connect this Hub in ⚙ settings (Alt+K)', 5000), 2000);
    }
  }

  if (document.readyState === 'loading') {
    document.addEventListener('DOMContentLoaded', init);
  } else { init(); }

})();
