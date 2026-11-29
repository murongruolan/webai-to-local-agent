"use strict";

const DEFAULT_BRIDGE_HTTP = "http://127.0.0.1:8765";
let bridgeHttpBase = DEFAULT_BRIDGE_HTTP;

function normalizeBridgeHttp(raw) {
  let s = String(raw || "").trim().replace(/\/+$/, "");
  if (!s) return DEFAULT_BRIDGE_HTTP;
  s = s.replace(/^wss:\/\//i, "https://").replace(/^ws:\/\//i, "http://");
  if (!/^https?:\/\//i.test(s)) {
    s = "http://" + s;
  }
  try {
    const u = new URL(s);
    if (!u.port && u.protocol === "http:") {
      u.port = "8765";
    }
    return `${u.protocol}//${u.host}`;
  } catch (_) {
    return DEFAULT_BRIDGE_HTTP;
  }
}

function getBridgeHttp() {
  return bridgeHttpBase || DEFAULT_BRIDGE_HTTP;
}

function getBridgeWs() {
  const base = getBridgeHttp();
  const wsBase = base.replace(/^https:/i, "wss:").replace(/^http:/i, "ws:");
  return `${wsBase}/ws/extension`;
}

let ws = null;
let wsConnected = false;
let reconnectTimer = null;
let pingTimer = null;
let pokeTimer = null;
let reconnectDelayMs = 1000;
let clientId = null;
let boundTabId = null;
let boundTabUrl = "";
let lockedSessionId = "";
let hubState = {
  bridging: true,
  circuit_broken: false,
  circuit_reason: "",
  active_target: "",
  locked_session_id: "",
  locked_agent_session_id: "",
  waiting_locked_session: false,
  inbox_pending: 0,
  outbox_pending: 0,
  outbox_dead: 0,
  active_client_id: "",
  adapters: [],
};
let logs = [];
let dispatchInProgress = false;
let cancelAllEpoch = 0;
let wakingTabForImages = false;
const cancelledOutboundIds = new Set();

const SUPPORTED_URL_PATTERNS = [
  "https://gemini.google.com/*",
  "https://chatgpt.com/*",
  "https://chat.openai.com/*",
];

function isSupportedWebAIUrl(urlStr) {
  try {
    const u = new URL(urlStr || "");
    const h = u.hostname.toLowerCase();
    return h === "gemini.google.com" || h === "chatgpt.com" || h === "chat.openai.com";
  } catch (_) {
    return false;
  }
}

function siteLabel(urlStr) {
  try {
    const h = new URL(urlStr || "").hostname.toLowerCase();
    if (h === "chatgpt.com" || h === "chat.openai.com") return "ChatGPT";
    if (h === "gemini.google.com") return "Gemini";
  } catch (_) {}
  return "WebAI";
}

function extractSessionId(urlStr) {
  try {
    const u = new URL(urlStr || "");
    const host = u.hostname.toLowerCase();
    const parts = u.pathname.split("/").filter(Boolean);
    if (host === "chatgpt.com" || host === "chat.openai.com") {
      const cIdx = parts.indexOf("c");
      if (cIdx >= 0 && parts[cIdx + 1]) return parts[cIdx + 1];
      return "";
    }
    const idx = parts[0] === "u" && /^\d+$/.test(parts[1] || "") ? 2 : 0;
    const rest = parts.slice(idx);
    if (rest[0] === "app" && rest[1]) return rest[1];
    if (rest[0] === "gem" && rest[2]) return rest[2];
    return "";
  } catch (_) {
    return "";
  }
}

function detectBrowser() {
  const ua = navigator.userAgent || "";
  if (ua.includes("Edg/")) return "Edge";
  if (ua.includes("Firefox/")) return "Firefox";
  if (ua.includes("OPR/") || ua.includes("Opera")) return "Opera";
  if (ua.includes("Chrome/")) return "Chrome";
  return "Browser";
}

function nowStr() {
  return new Date().toLocaleTimeString("zh-CN", { hour12: false });
}

async function addLog(msg) {
  const line = `[${nowStr()}] ${msg}`;
  logs.push(line);
  if (logs.length > 40) logs = logs.slice(-40);
  await chrome.storage.local.set({ extLogs: logs }).catch(() => {});
}

async function initIdentityAndTab() {
  const data = await chrome.storage.local.get(["clientId", "boundTabId", "lockedSessionId", "extLogs", "bridgeHttpBase"]);
  if (typeof data.bridgeHttpBase === "string" && data.bridgeHttpBase.trim()) {
    bridgeHttpBase = normalizeBridgeHttp(data.bridgeHttpBase);
  }
  if (data.clientId) {
    clientId = data.clientId;
  } else {
    clientId = "ext-" + (crypto.randomUUID ? crypto.randomUUID().slice(0, 8) : Math.random().toString(36).slice(2, 10));
    await chrome.storage.local.set({ clientId });
  }
  if (typeof data.lockedSessionId === "string") lockedSessionId = data.lockedSessionId;
  if (Array.isArray(data.extLogs)) logs = data.extLogs;

  if (typeof data.boundTabId === "number") {
    try {
      const tab = await chrome.tabs.get(data.boundTabId);
      if (tab && tab.url && isSupportedWebAIUrl(tab.url)) {
        await bindTab(tab.id, tab.url, false);
        return;
      }
    } catch (_) {}
  }
  await autoFindWebAITab();
}

async function autoFindWebAITab() {
  try {
    const tabs = await chrome.tabs.query({ url: SUPPORTED_URL_PATTERNS });
    if (tabs.length > 0) {
      const active = tabs.find((t) => t.active) || tabs[0];
      await bindTab(active.id, active.url || "", false);
    } else {
      boundTabId = null;
      await chrome.storage.local.remove("boundTabId");
    }
  } catch (_) {}
}

async function ensureContentScript(tabId) {
  try {
    const pong = await chrome.tabs.sendMessage(tabId, { type: "ping_content" });
    if (pong && pong.ok) return true;
  } catch (_) {}
  try {
    await chrome.scripting.executeScript({
      target: { tabId },
      files: ["page_hook.js"],
      world: "MAIN",
    }).catch(() => {});
    await chrome.scripting.executeScript({
      target: { tabId },
      files: ["content.js"],
    });
    await addLog(`已自动向现有标签页 tab=${tabId} 注入脚本`);
    return true;
  } catch (e) {
    await addLog(`注入 content.js 失败 (tab=${tabId}): ${e?.message || e}`);
    return false;
  }
}

async function sendMessageWithInject(tabId, payload) {
  try {
    return await chrome.tabs.sendMessage(tabId, payload);
  } catch (e) {
    const msg = e?.message || "";
    if (msg.includes("Receiving end does not exist") || msg.includes("Could not establish connection")) {
      const injected = await ensureContentScript(tabId);
      if (injected) {
        return await chrome.tabs.sendMessage(tabId, payload);
      }
    }
    throw e;
  }
}

async function bindTab(tabId, pageURL, notifyHub = true) {
  const prevTabId = boundTabId;
  boundTabId = tabId;
  if (pageURL) boundTabUrl = pageURL;
  await chrome.storage.local.set({ boundTabId: tabId });
  if (prevTabId != null && prevTabId !== tabId) {
    chrome.tabs.sendMessage(prevTabId, {
      type: "bridge_state_sync",
      isBound: false,
      wsConnected,
      bridging: Boolean(hubState.bridging),
      outboxPending: hubState.outbox_pending || 0,
      inboxPending: hubState.inbox_pending || 0,
      circuitBroken: Boolean(hubState.circuit_broken),
      circuitReason: hubState.circuit_reason || "",
      lockedSessionId,
    }).catch(() => {});
  }
  // Prevent Chrome/Edge Memory Saver from freezing the bound WebAI tab.
  try {
    await chrome.tabs.update(tabId, { autoDiscardable: false });
  } catch (_) {}
  await ensureContentScript(tabId);
  await addLog(`已绑定 ${siteLabel(boundTabUrl)} 标签页 tab=${tabId} (防休眠已开启)`);
  if (notifyHub && wsConnected) {
    sendWS({
      type: "bind_active",
      tab_id: tabId,
      page_url: boundTabUrl || "",
      session_id: extractSessionId(boundTabUrl),
      browser: detectBrowser(),
    });
  }
  updateBadge();
  pushStateToContent();
}

function updateBadge() {
  if (!wsConnected) {
    chrome.action.setBadgeText({ text: "..." });
    chrome.action.setBadgeBackgroundColor({ color: "#5f6368" });
    return;
  }
  if (hubState.circuit_broken) {
    chrome.action.setBadgeText({ text: "!" });
    chrome.action.setBadgeBackgroundColor({ color: "#d93025" });
    return;
  }
  if (!hubState.bridging) {
    chrome.action.setBadgeText({ text: "OFF" });
    chrome.action.setBadgeBackgroundColor({ color: "#5f6368" });
    return;
  }
  const curSid = extractSessionId(boundTabUrl);
  if (lockedSessionId && curSid !== lockedSessionId) {
    chrome.action.setBadgeText({ text: "HOLD" });
    chrome.action.setBadgeBackgroundColor({ color: "#e37400" });
    return;
  }
  chrome.action.setBadgeText({ text: "ON" });
  chrome.action.setBadgeBackgroundColor({ color: "#1e8e3e" });
}

function sendWS(obj) {
  if (ws && ws.readyState === WebSocket.OPEN) {
    ws.send(JSON.stringify(obj));
    return true;
  }
  return false;
}

async function connectWS() {
  if (ws && (ws.readyState === WebSocket.OPEN || ws.readyState === WebSocket.CONNECTING)) {
    return;
  }
  if (!clientId) await initIdentityAndTab();

  let pageURL = "";
  if (boundTabId != null) {
    try {
      const t = await chrome.tabs.get(boundTabId);
      pageURL = t?.url || "";
      boundTabUrl = pageURL;
    } catch (_) {
      boundTabId = null;
      boundTabUrl = "";
    }
  }

  const url = `${getBridgeWs()}?client_id=${encodeURIComponent(clientId)}&browser=${encodeURIComponent(detectBrowser())}&tab_id=${boundTabId || 0}&page_url=${encodeURIComponent(pageURL)}`;
  let curWs = null;
  try {
    curWs = new WebSocket(url);
    ws = curWs;
  } catch (e) {
    scheduleReconnect();
    return;
  }

  curWs.onopen = () => {
    if (ws !== curWs) {
      try { curWs.close(); } catch (_) {}
      return;
    }
    wsConnected = true;
    reconnectDelayMs = 1000;
    addLog(`已连接 Go 桥接中枢 (${getBridgeHttp()})`);
    updateBadge();
    sendWS({
      type: "sync",
      tab_id: boundTabId || 0,
      page_url: pageURL,
      session_id: extractSessionId(pageURL),
      browser: detectBrowser(),
    });

    clearInterval(pingTimer);
    // Keepalive every 20s resets Chrome 116+ Service Worker 30s idle timer.
    pingTimer = setInterval(() => {
      if (wsConnected) {
        sendWS({
          type: "ping",
          tab_id: boundTabId || 0,
          page_url: boundTabUrl,
          session_id: extractSessionId(boundTabUrl),
          browser: detectBrowser(),
        });
      }
    }, 20000);

    clearInterval(pokeTimer);
    // Service Worker timer is NOT throttled by occluded Edge/Chrome windows;
    // periodically poke content.js so backgrounded tabs still forward replies promptly.
    pokeTimer = setInterval(() => {
      if (wsConnected && hubState.bridging && boundTabId != null && !dispatchInProgress) {
        chrome.tabs.sendMessage(boundTabId, { type: "check_reply_now" }).catch(() => {});
      }
    }, 3000);
  };

  curWs.onmessage = (ev) => {
    if (ws !== curWs) return;
    try {
      const frame = JSON.parse(ev.data);
      handleServerFrame(frame);
    } catch (_) {}
  };

  curWs.onclose = () => {
    if (ws !== curWs) return;
    wsConnected = false;
    ws = null;
    clearInterval(pingTimer);
    clearInterval(pokeTimer);
    updateBadge();
    pushStateToContent();
    scheduleReconnect();
  };

  curWs.onerror = () => {
    try { curWs?.close(); } catch (_) {}
  };
}

function scheduleReconnect() {
  if (reconnectTimer) return;
  reconnectTimer = setTimeout(() => {
    reconnectTimer = null;
    reconnectDelayMs = Math.min(reconnectDelayMs * 2, 10000);
    connectWS();
  }, reconnectDelayMs);
}

function pushStateToContent() {
  if (boundTabId == null) return;
  chrome.tabs.sendMessage(boundTabId, {
    type: "bridge_state_sync",
    isBound: true,
    wsConnected,
    bridging: Boolean(hubState.bridging),
    outboxPending: hubState.outbox_pending || 0,
    inboxPending: hubState.inbox_pending || 0,
    circuitBroken: Boolean(hubState.circuit_broken),
    circuitReason: hubState.circuit_reason || "",
    lockedSessionId,
  }).catch(() => {});
}

async function handleServerFrame(frame) {
  switch (frame.type) {
    case "state":
      if (frame.payload) {
        hubState = frame.payload;
        if (typeof hubState.locked_session_id === "string" && hubState.locked_session_id !== lockedSessionId) {
          lockedSessionId = hubState.locked_session_id;
          await chrome.storage.local.set({ lockedSessionId });
        }
        updateBadge();
        pushStateToContent();
      }
      break;

    case "inbound_ack":
      if (frame.detail === "stopped") {
        await addLog(`检测到 ${siteLabel(boundTabUrl)} 停止命令，中枢已暂停桥接`);
      } else if (frame.detail === "queued") {
        await addLog(`${siteLabel(boundTabUrl)} 回复已入中枢队列 (id=${frame.id})`);
      }
      break;

    case "dispatch_outbound":
      if (frame.message) {
        await handleDispatchOutbound(frame.message);
      }
      break;

    case "cancel_outbound": {
      const cid = (frame.id || "").trim();
      if (cid) {
        cancelledOutboundIds.add(cid);
        if (cancelledOutboundIds.size > 100) {
          const first = cancelledOutboundIds.values().next().value;
          if (first) cancelledOutboundIds.delete(first);
        }
      } else {
        cancelAllEpoch++;
      }
      if (boundTabId != null) {
        chrome.tabs.sendMessage(boundTabId, { type: "cancel_outbound", id: cid }).catch(() => {});
      }
      await addLog(cid ? `已通知页面中止发送 (id=${cid})` : "已通知页面中止当前在途发送");
      break;
    }
  }
}

async function arrayBufferToBase64(buf) {
  const bytes = new Uint8Array(buf);
  let bin = "";
  const chunk = 0x8000;
  for (let i = 0; i < bytes.length; i += chunk) {
    bin += String.fromCharCode(...bytes.subarray(i, i + chunk));
  }
  return btoa(bin);
}

async function handleDispatchOutbound(msg) {
  if (dispatchInProgress) {
    sendWS({ type: "outbound_ack", id: msg.id, ok: false, hold: true, error: "扩展仍在处理上一条分发，稍后自动续发" });
    return;
  }
  dispatchInProgress = true;
  const myEpoch = cancelAllEpoch;
  const isCancelled = () => myEpoch !== cancelAllEpoch || cancelledOutboundIds.has(msg.id);
  let ackPayload = null;
  let logText = "";
  const finishDispatch = async () => {
    dispatchInProgress = false;
    if (ackPayload) sendWS(ackPayload);
    if (logText) await addLog(logText);
  };
  try {
    if (isCancelled()) {
      logText = `发送前已被中枢取消 (id=${msg.id})`;
      return;
    }
    if (boundTabId == null) {
      await autoFindWebAITab();
    }
    if (boundTabId == null) {
      ackPayload = { type: "outbound_ack", id: msg.id, ok: false, error: "浏览器未打开或未绑定 WebAI (Gemini/ChatGPT) 标签页" };
      logText = `发往 WebAI 失败 (${msg.id}): 无绑定标签页`;
      return;
    }

    // Ensure autoDiscardable stays false, page is loaded, and session matches before fetching attachments.
    let tab = null;
    try {
      tab = await chrome.tabs.get(boundTabId);
      boundTabUrl = tab?.url || boundTabUrl;
      await chrome.tabs.update(boundTabId, { autoDiscardable: false });
    } catch (_) {}

    if (tab && tab.status && tab.status !== "complete") {
      ackPayload = { type: "outbound_ack", id: msg.id, ok: false, hold: true, error: "页面正在刷新加载中，等待加载完成后发送" };
      logText = `页面正在加载 (${tab.status})，暂缓发送 ${msg.id}`;
      return;
    }

    if (lockedSessionId) {
      const curSid = extractSessionId(boundTabUrl);
      if (curSid !== lockedSessionId) {
        ackPayload = { type: "outbound_ack", id: msg.id, ok: false, hold: true, error: "当前会话非锁定会话，待切回发送" };
        logText = `当前在会话 ${curSid || '新对话'}，暂缓发送 ${msg.id} (锁定=${lockedSessionId})`;
        return;
      }
    }

    // Fetch attachments in Service Worker to avoid page Mixed-Content / PNA restrictions.
    const downloadedFiles = [];
    for (const name of msg.files || []) {
      const fileUrl = `${getBridgeHttp()}/bridge/file?id=${encodeURIComponent(msg.id)}&name=${encodeURIComponent(name)}`;
      const resp = await fetch(fileUrl);
      if (!resp.ok) {
        throw new Error(`附件下载失败 ${name}: HTTP ${resp.status}`);
      }
      const buf = await resp.arrayBuffer();
      const b64 = await arrayBufferToBase64(buf);
      downloadedFiles.push({ name, b64, size: buf.byteLength });
      await addLog(`已拉取附件 ${name} (${buf.byteLength} B)`);
    }

    if (isCancelled()) {
      logText = `拉取附件后已被中枢取消 (id=${msg.id})`;
      return;
    }

    const res = await sendMessageWithInject(boundTabId, {
      type: "send_to_gemini",
      message: msg,
      files: downloadedFiles,
    });

    const site = siteLabel(boundTabUrl);
    if (res && res.cancelled) {
      logText = `已中止在途发送 (id=${msg.id})`;
    } else if (res && res.ok) {
      ackPayload = { type: "outbound_ack", id: msg.id, ok: true };
      logText = `已发送到 ${site} 并验证成功 (id=${msg.id})`;
    } else if (res && res.hold) {
      ackPayload = { type: "outbound_ack", id: msg.id, ok: false, hold: true, error: res.error || "等待切回锁定会话" };
      logText = `暂缓发送 (id=${msg.id}): ${res.error || "等待切回"}`;
    } else {
      const err = (res && res.error) || "content script 发送失败";
      ackPayload = { type: "outbound_ack", id: msg.id, ok: false, error: err, fatal: Boolean(res?.fatal) };
      logText = `发送到 ${site} 失败 (id=${msg.id}): ${err}`;
    }
  } catch (e) {
    const err = e?.message || String(e);
    if (/message channel closed before a response was received|Receiving end does not exist/i.test(err)) {
      ackPayload = { type: "outbound_ack", id: msg.id, ok: false, hold: true, error: "页面刷新或切换中，待加载完成后自动续发" };
      logText = `页面刷新中断发送，已暂缓等待自动续发 (id=${msg.id})`;
    } else {
      ackPayload = { type: "outbound_ack", id: msg.id, ok: false, error: err };
      logText = `分发异常 (id=${msg.id}): ${err}`;
    }
  } finally {
    // Always release lock BEFORE sending ACK so early returns inside try never drop ACKs.
    await finishDispatch();
  }
}

// ---------- Alarms & Tab Lifecycle ----------
chrome.alarms.create("bridge_keepalive", { periodInMinutes: 1 });
chrome.alarms.onAlarm.addListener((alarm) => {
  if (alarm.name === "bridge_keepalive") {
    connectWS();
  }
});

chrome.tabs.onRemoved.addListener(async (tabId) => {
  if (tabId === boundTabId) {
    boundTabId = null;
    boundTabUrl = "";
    await chrome.storage.local.remove("boundTabId");
    await addLog(`绑定的标签页 tab=${tabId} 已关闭`);
    await autoFindWebAITab();
  }
});

chrome.tabs.onUpdated.addListener((tabId, changeInfo, tab) => {
  if (tabId !== boundTabId) return;

  if (changeInfo.url) {
    boundTabUrl = changeInfo.url;
    const sid = extractSessionId(changeInfo.url);
    updateBadge();
    chrome.tabs.sendMessage(tabId, { type: "session_state", lockedSessionId, sessionId: sid }).catch(() => {});
    pushStateToContent();
    // Wait briefly for Gemini SPA history swap before triggering held outbound / reply check.
    setTimeout(() => {
      if (boundTabId !== tabId) return;
      sendWS({
        type: "session_changed",
        tab_id: tabId,
        page_url: boundTabUrl,
        session_id: extractSessionId(boundTabUrl),
        browser: detectBrowser(),
      });
      if ((!lockedSessionId || sid === lockedSessionId) && wsConnected && hubState.bridging && !dispatchInProgress) {
        chrome.tabs.sendMessage(tabId, { type: "check_reply_now" }).catch(() => {});
      }
    }, 900);
  }

  if (changeInfo.status === "complete") {
    if (tab?.url) boundTabUrl = tab.url;
    const sid = extractSessionId(boundTabUrl);
    updateBadge();
    setTimeout(async () => {
      if (boundTabId !== tabId) return;
      await ensureContentScript(tabId);
      pushStateToContent();
      sendWS({
        type: "session_changed",
        tab_id: tabId,
        page_url: boundTabUrl,
        session_id: sid,
        browser: detectBrowser(),
      });
    }, 1000);
  }
});

let downloadCapture = { active: false, expectedName: "", expiresAt: 0, resolve: null, pending: null };

if (chrome.downloads && chrome.downloads.onCreated) {
  chrome.downloads.onCreated.addListener((item) => {
    if (!downloadCapture.active) return;
    if (Date.now() > downloadCapture.expiresAt) {
      downloadCapture.active = false;
      downloadCapture.resolve = null;
      downloadCapture.pending = null;
      return;
    }
    const url = item.finalUrl || item.url || "";
    const rawName = (item.filename || "").split(/[\\/]/).pop() || downloadCapture.expectedName || "";
    const normExt = (n) => {
      const m = String(n || "").toLowerCase().match(/\.([a-z0-9]{1,8})$/);
      if (!m) return "";
      const e = m[1];
      if (e === "jpeg") return "jpg";
      if (e === "xls") return "xlsx";
      if (e === "doc") return "docx";
      if (e === "ppt") return "pptx";
      return e;
    };
    const expExt = normExt(downloadCapture.expectedName);
    const gotExt = normExt(rawName) || normExt((url.split("?")[0] || "").split("/").pop());
    if (expExt && gotExt && expExt !== gotExt) {
      return;
    }
    try {
      chrome.downloads.cancel(item.id, () => {
        chrome.downloads.erase({ id: item.id }, () => {});
      });
    } catch (_) {}
    const payload = { url, name: rawName };
    if (downloadCapture.resolve) {
      const done = downloadCapture.resolve;
      downloadCapture.resolve = null;
      downloadCapture.active = false;
      done(payload);
    } else {
      downloadCapture.pending = payload;
    }
  });
}

// ---------- Messages from content.js and popup.js ----------
chrome.runtime.onMessage.addListener((req, sender, sendResponse) => {
  (async () => {
    if (!req || !req.type) return;

    if (req.type === "arm_download_capture") {
      if (!req.active) {
        downloadCapture.active = false;
        downloadCapture.pending = null;
        if (downloadCapture.resolve) {
          const done = downloadCapture.resolve;
          downloadCapture.resolve = null;
          done(null);
        }
        sendResponse({ ok: true });
        return;
      }
      if (downloadCapture.resolve) {
        const prev = downloadCapture.resolve;
        downloadCapture.resolve = null;
        prev(null);
      }
      downloadCapture = {
        active: true,
        expectedName: (req.expectedName || "").trim(),
        expiresAt: Date.now() + 45000,
        resolve: null,
        pending: null,
      };
      sendResponse({ ok: true });
      return;
    }

    if (req.type === "wait_download_capture") {
      if (downloadCapture.pending) {
        const hit = downloadCapture.pending;
        downloadCapture.pending = null;
        downloadCapture.active = false;
        sendResponse({ captured: hit });
        return;
      }
      if (!downloadCapture.active) {
        sendResponse({ captured: null });
        return;
      }
      const captured = await new Promise((resolve) => {
        const t = setTimeout(() => {
          if (downloadCapture.resolve === finish) {
            downloadCapture.resolve = null;
            downloadCapture.active = false;
          }
          resolve(null);
        }, 35000);
        const finish = (val) => {
          clearTimeout(t);
          resolve(val);
        };
        downloadCapture.resolve = finish;
      });
      sendResponse({ captured });
      return;
    }
    if (req.type === "content_ready") {
      if (boundTabId == null && sender.tab?.id) {
        await bindTab(sender.tab.id, sender.tab.url || "", true);
      } else if (sender.tab?.id === boundTabId && sender.tab?.url) {
        boundTabUrl = sender.tab.url;
      }
      sendResponse({
        ok: true,
        isBound: sender.tab?.id === boundTabId,
        lockedSessionId,
        wsConnected,
        bridging: Boolean(hubState.bridging),
        outboxPending: hubState.outbox_pending || 0,
        inboxPending: hubState.inbox_pending || 0,
        circuitBroken: Boolean(hubState.circuit_broken),
        circuitReason: hubState.circuit_reason || "",
      });
      return;
    }

    if (req.type === "content_log" && req.text) {
      await addLog(String(req.text));
      sendResponse({ ok: true });
      return;
    }

    if (req.type === "content_set_bridging") {
      const next = Boolean(req.bridging);
      hubState.bridging = next;
      updateBadge();
      pushStateToContent();
      const sent = sendWS({ type: "set_bridging", bridging: next, discard_pending: false });
      if (!sent) {
        fetch(`${getBridgeHttp()}/api/set_bridging`, {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ bridging: next }),
        }).catch(() => {});
      }
      await addLog(next ? "已在页面点击【开启桥接】恢复" : "已在页面点击【介入会话】暂停桥接");
      sendResponse({ ok: true, bridging: next });
      return;
    }

    if (req.type === "content_resume_circuit") {
      sendWS({ type: "resume_circuit" });
      sendResponse({ ok: true });
      return;
    }

    if (req.type === "tab_url_changed") {
      if (sender.tab?.id === boundTabId && req.url) {
        boundTabUrl = req.url;
        const sid = req.session_id || extractSessionId(req.url);
        updateBadge();
        sendWS({
          type: "session_changed",
          tab_id: boundTabId,
          page_url: req.url,
          session_id: sid,
          browser: detectBrowser(),
        });
      }
      sendResponse({ ok: true });
      return;
    }

    if (req.type === "wake_tab_for_images") {
      const tabId = sender.tab?.id;
      const windowId = sender.tab?.windowId;
      if (!tabId || (boundTabId != null && tabId !== boundTabId)) {
        sendResponse({ ok: false, ignored: "not bound tab" });
        return;
      }
      if (wakingTabForImages) {
        sendResponse({ ok: true, busy: true });
        return;
      }
      wakingTabForImages = true;
      let prevTabId = null;
      try {
        const [activeTab] = await chrome.tabs.query({ active: true, windowId });
        if (activeTab && activeTab.id !== tabId) {
          prevTabId = activeTab.id;
          // Switch active tab within the same window (without stealing OS window focus)
          // so ChatGPT's lazy gallery thumbnails mount and fetch their blob URLs.
          await chrome.tabs.update(tabId, { active: true });
          const startAt = Date.now();
          const deadline = startAt + 12000;
          let lastCount = Number(req.imgCount || 0);
          let lastChangeAt = startAt;
          let ready = false;
          while (Date.now() < deadline) {
            await new Promise((r) => setTimeout(r, 400));
            const st = await chrome.tabs.sendMessage(tabId, { type: "check_images_ready" }).catch(() => null);
            if (!st || !st.ok) continue;
            const curCount = Number(st.imgCount || 0);
            if (curCount !== lastCount) {
              lastCount = curCount;
              lastChangeAt = Date.now();
            }
            const elapsed = Date.now() - startAt;
            const quietMs = Date.now() - lastChangeAt;
            if (!st.generating && !st.hasLoadingImg && elapsed >= 2000 && quietMs >= 1800) {
              ready = true;
              break;
            }
          }
          // Let content.js read all hydrated image URLs and start blob fetches before switching back.
          await chrome.tabs.sendMessage(tabId, { type: "flush_woken_reply" }).catch(() => null);
          await new Promise((r) => setTimeout(r, 350));
          await addLog(
            ready
              ? `多图后台唤醒完成 (共 ${lastCount} 张)，已切回原标签页`
              : `多图后台唤醒超时 (当前 ${lastCount} 张)，已切回原标签页`
          );
        }
        sendResponse({ ok: true, woke: prevTabId != null });
      } catch (e) {
        sendResponse({ ok: false, error: e?.message || String(e) });
      } finally {
        if (prevTabId != null) {
          try {
            await chrome.tabs.update(prevTabId, { active: true });
          } catch (_) {}
        }
        wakingTabForImages = false;
      }
      return;
    }

    if (req.type === "inbound_reply") {
      if (sender.tab?.id && boundTabId != null && sender.tab.id !== boundTabId) {
        sendResponse({ ok: false, ignored: "not bound tab" });
        return;
      }
      if (!hubState.bridging) {
        sendResponse({ ok: false, ignored: "bridging paused" });
        return;
      }
      const pageUrl = req.page_url || sender.tab?.url || boundTabUrl || "";
      const sid = extractSessionId(pageUrl);
      if (lockedSessionId && sid !== lockedSessionId) {
        sendResponse({ ok: false, ignored: "session_mismatch" });
        return;
      }

      const site = siteLabel(pageUrl);
      const sitePrefix = site.toLowerCase();
      // Download any remote generated images/files inside Service Worker (with browser cookies & host_permissions).
      const allFiles = Array.isArray(req.inline_files) ? [...req.inline_files] : [];
      const remoteUrls = Array.isArray(req.image_urls) ? req.image_urls : [];
      const remoteFiles = Array.isArray(req.file_items) ? req.file_items : [];
      let imgIdx = allFiles.length + 1;
      for (const u of remoteUrls) {
        try {
          const r = await fetch(u, { credentials: "include" });
          if (!r.ok) {
            await addLog(`拉取 ${site} 图片失败 (HTTP ${r.status}): ${u.slice(0, 60)}`);
            continue;
          }
          const ct = r.headers.get("content-type") || "";
          const ext = ct.includes("jpeg") || ct.includes("jpg") ? "jpg" : ct.includes("webp") ? "webp" : ct.includes("gif") ? "gif" : "png";
          const buf = await r.arrayBuffer();
          if (buf.byteLength > 0) {
            allFiles.push({
              name: `${sitePrefix}-image-${imgIdx++}.${ext}`,
              data_b64: await arrayBufferToBase64(buf),
            });
          }
        } catch (e) {
          await addLog(`拉取 ${site} 图片异常: ${e?.message || e}`);
        }
      }
      let fileIdx = 1;
      for (const fi of remoteFiles) {
        const u = fi?.url || "";
        if (!u) continue;
        try {
          let r = await fetch(u, { credentials: "include" });
          if (!r.ok && /oaiusercontent\.com/i.test(u)) {
            r = await fetch(u, { credentials: "omit" });
          }
          if (!r.ok) {
            await addLog(`拉取 ${site} 附件失败 (HTTP ${r.status}): ${u.slice(0, 60)}`);
            continue;
          }
          const ct = (r.headers.get("content-type") || "").toLowerCase();
          const cd = r.headers.get("content-disposition") || "";
          let cdName = "";
          const mStar = cd.match(/filename\*\s*=\s*(?:UTF-8'')?([^;\r\n]+)/i);
          const mPlain = cd.match(/filename\s*=\s*"?([^";\r\n]+)"?/i);
          if (mStar) {
            try { cdName = decodeURIComponent(mStar[1].trim().replace(/^["']|["']$/g, "")); } catch (_) {}
          } else if (mPlain) {
            cdName = mPlain[1].trim();
          }
          const resolvedName = cdName || fi.name || `${sitePrefix}-file-${fileIdx++}`;
          const isExplicitHtml = /\.html?$/i.test(resolvedName);
          if (ct.includes("text/html") && !isExplicitHtml && !/attachment/i.test(cd) && !fi.explicitDownload) {
            continue;
          }
          const buf = await r.arrayBuffer();
          if (buf.byteLength > 0 && buf.byteLength <= 25 * 1024 * 1024) {
            allFiles.push({
              name: resolvedName,
              data_b64: await arrayBufferToBase64(buf),
            });
          }
        } catch (e) {
          await addLog(`拉取 ${site} 附件异常: ${e?.message || e}`);
        }
      }

      // When images/files are attached, upload via HTTP POST /bridge/inbox (keep large binaries off WS).
      if (allFiles.length > 0) {
        try {
          const r = await fetch(`${getBridgeHttp()}/bridge/inbox`, {
            method: "POST",
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify({
              source: `extension:${clientId || "ext"}`,
              text: req.text,
              reply_count: req.reply_count || 0,
              links: req.links || [],
              page_url: pageUrl,
              idempotency_key: req.idempotency_key || "",
              files: allFiles,
            }),
          });
          const d = await r.json();
          if (d.id) await addLog(`已转发 ${site} 回复+附件 (${allFiles.length}个, id=${d.id})`);
          sendResponse({ ok: Boolean(d.ok), id: d.id, files: allFiles.length });
        } catch (e) {
          sendResponse({ ok: false, error: e.message });
        }
        return;
      }

      const sent = sendWS({
        type: "inbound_reply",
        text: req.text,
        reply_count: req.reply_count || 0,
        links: req.links || [],
        page_url: pageUrl,
        session_id: sid,
        idempotency_key: req.idempotency_key || "",
      });
      if (!sent) {
        // Fallback HTTP POST if WS momentarily reconnecting.
        try {
          const r = await fetch(`${getBridgeHttp()}/bridge/inbox`, {
            method: "POST",
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify({
              text: req.text,
              reply_count: req.reply_count || 0,
              links: req.links || [],
              page_url: req.page_url || sender.tab?.url || "",
              idempotency_key: req.idempotency_key || "",
              files: [],
            }),
          });
          const d = await r.json();
          if (d.id) await addLog(`HTTP 兜底转发成功 (id=${d.id})`);
          sendResponse({ ok: true, fallback: true });
        } catch (e) {
          sendResponse({ ok: false, error: e.message });
        }
        return;
      }
      sendResponse({ ok: true });
      return;
    }

    if (req.type === "popup_get_status") {
      if (boundTabId != null) {
        try {
          const t = await chrome.tabs.get(boundTabId);
          if (t?.url) boundTabUrl = t.url;
        } catch (_) {}
      }
      sendResponse({
        wsConnected,
        clientId,
        boundTabId,
        boundTabUrl,
        siteName: siteLabel(boundTabUrl),
        bridgeHttpBase: getBridgeHttp(),
        currentSessionId: extractSessionId(boundTabUrl),
        lockedSessionId,
        browser: detectBrowser(),
        hubState,
        logs,
      });
      return;
    }

    if (req.type === "popup_set_bridge_url") {
      const next = normalizeBridgeHttp(req.url);
      bridgeHttpBase = next;
      await chrome.storage.local.set({ bridgeHttpBase: next });
      await addLog(`中枢地址已更新 -> ${next}`);
      if (reconnectTimer) {
        clearTimeout(reconnectTimer);
        reconnectTimer = null;
      }
      reconnectDelayMs = 1000;
      try { ws?.close(); } catch (_) {}
      ws = null;
      wsConnected = false;
      connectWS();
      sendResponse({ ok: true, bridgeHttpBase: next });
      return;
    }

    if (req.type === "popup_set_locked_session") {
      const sid = (req.sessionId || "").trim();
      lockedSessionId = sid;
      await chrome.storage.local.set({ lockedSessionId: sid });
      updateBadge();
      if (boundTabId != null) {
        chrome.tabs.sendMessage(boundTabId, { type: "session_state", lockedSessionId: sid }).catch(() => {});
      }
      const sent = sendWS({ type: "set_locked_session", session_id: sid });
      if (!sent) {
        fetch(`${getBridgeHttp()}/api/lock_session`, {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ session_id: sid }),
        }).catch(() => {});
      }
      await addLog(sid ? `已锁定会话 ID: ${sid}` : "已解除会话 ID 锁定");
      sendResponse({ ok: true, lockedSessionId: sid });
      return;
    }

    if (req.type === "popup_bind_current") {
      const [tab] = await chrome.tabs.query({ active: true, currentWindow: true });
      if (!tab || !tab.url || !isSupportedWebAIUrl(tab.url)) {
        sendResponse({ ok: false, error: "当前标签页不是已支持的 WebAI 站点（gemini.google.com / chatgpt.com）" });
        return;
      }
      await bindTab(tab.id, tab.url, true);
      sendResponse({ ok: true, boundTabId: tab.id });
      return;
    }

    if (req.type === "popup_toggle_bridging") {
      const next = !hubState.bridging;
      sendWS({ type: "set_bridging", bridging: next, discard_pending: Boolean(req.discardPending) });
      sendResponse({ ok: true, bridging: next });
      return;
    }

    if (req.type === "popup_set_master") {
      if (!wsConnected) {
        sendResponse({ ok: false, error: "未连接桥接中枢" });
        return;
      }
      sendWS({
        type: "bind_active",
        tab_id: boundTabId || 0,
        page_url: boundTabUrl || "",
        session_id: extractSessionId(boundTabUrl),
        browser: detectBrowser(),
      });
      await addLog("已请求切换本浏览器为主控");
      sendResponse({ ok: true });
      return;
    }

    if (req.type === "popup_resume_circuit") {
      sendWS({ type: "resume_circuit" });
      sendResponse({ ok: true });
      return;
    }

    if (req.type === "popup_manual_forward") {
      if (boundTabId == null) {
        sendResponse({ ok: false, error: "请先绑定一个 Gemini 或 ChatGPT 标签页" });
        return;
      }
      const res = await sendMessageWithInject(boundTabId, { type: "manual_forward_latest" });
      sendResponse(res || { ok: false, error: "无响应" });
      return;
    }
  })().catch((e) => {
    sendResponse({ ok: false, error: e?.message || String(e) });
  });
  return true; // keep async message channel open
});

initIdentityAndTab().then(() => connectWS());
