"use strict";

function formatTargetLabel(hs) {
  const name = hs.active_target || "";
  if (!name) return "-";
  const list = Array.isArray(hs.adapters) ? hs.adapters : [];
  const ad = list.find((a) => a.name === name);
  const shortName = name === "doubao_work" ? "豆包" : (name === "trae_cn" ? "Trae CN" : (name === "file_queue" ? "文件队列" : name));
  const locked = hs.locked_agent_session_id ? " [锁]" : "";
  if (!ad) return shortName + locked;
  const st = ad.connected ? "在线" : "未连";
  return `${shortName} · ${st}${locked}`;
}

async function refresh() {
  const s = await chrome.runtime.sendMessage({ type: "popup_get_status" });
  if (!s) return;

  const pill = document.getElementById("ws-pill");
  if (s.wsConnected) {
    pill.textContent = `${s.browser || "Ext"} 已连接`;
    pill.className = "pill on";
  } else {
    pill.textContent = "中枢未连接";
    pill.className = "pill err";
  }

  const hs = s.hubState || {};
  const br = document.getElementById("st-bridge");
  br.textContent = hs.bridging ? "运行中" : "已暂停";
  br.style.color = hs.bridging ? "#34d399" : "#f87171";

  const roleEl = document.getElementById("st-role");
  const masterBtn = document.getElementById("btn-master");
  const isMaster = Boolean(s.wsConnected && s.clientId && hs.active_client_id === s.clientId);
  if (!s.wsConnected) {
    roleEl.textContent = "-";
    roleEl.style.color = "#9ba5b7";
    masterBtn.style.display = "none";
  } else if (isMaster) {
    roleEl.textContent = "当前主控";
    roleEl.style.color = "#34d399";
    masterBtn.style.display = "none";
  } else {
    roleEl.textContent = "备选待机";
    roleEl.style.color = "#fbbf24";
    masterBtn.style.display = "block";
  }

  const tgtEl = document.getElementById("st-target");
  tgtEl.textContent = s.wsConnected ? formatTargetLabel(hs) : "-";
  const ad = (Array.isArray(hs.adapters) ? hs.adapters : []).find((a) => a.name === hs.active_target);
  tgtEl.style.color = !s.wsConnected ? "#9ba5b7" : (ad && ad.connected ? "#34d399" : "#fbbf24");

  document.getElementById("st-tab").textContent = s.boundTabId ? `${s.siteName || "WebAI"} #${s.boundTabId}` : "未绑定";
  document.getElementById("st-in").textContent = String(hs.inbox_pending ?? 0);
  document.getElementById("st-out").textContent = `${hs.outbox_pending ?? 0} / ${hs.outbox_dead ?? 0}`;

  const toggleBtn = document.getElementById("btn-toggle");
  toggleBtn.textContent = hs.bridging ? "暂停桥接" : "开启桥接";

  const cb = document.getElementById("btn-circuit");
  cb.style.display = hs.circuit_broken ? "block" : "none";
  if (hs.circuit_broken) {
    cb.textContent = `解除熔断 (${hs.circuit_reason || "频率保护"})`;
  }

  const curSidEl = document.getElementById("cur-sid");
  const lockSidEl = document.getElementById("lock-sid");
  const lockInput = document.getElementById("lock-input");
  const curSid = s.currentSessionId || "";
  const lockedSid = s.lockedSessionId || hs.locked_session_id || "";
  curSidEl.textContent = curSid || "未进入会话";
  if (lockedSid) {
    const matched = curSid === lockedSid;
    lockSidEl.textContent = matched ? `${lockedSid} (匹配)` : `${lockedSid} (暂缓中)`;
    lockSidEl.style.color = matched ? "#34d399" : "#fbbf24";
  } else {
    lockSidEl.textContent = "未锁定";
    lockSidEl.style.color = "#9ba5b7";
  }
  if (document.activeElement !== lockInput && !lockInput.dataset.dirty) {
    lockInput.value = lockedSid;
  }

  const curHub = s.bridgeHttpBase || "http://127.0.0.1:8765";
  const curHubEl = document.getElementById("cur-hub");
  const hubInput = document.getElementById("hub-input");
  if (curHubEl) curHubEl.textContent = curHub;
  if (hubInput && document.activeElement !== hubInput && !hubInput.dataset.dirty) {
    hubInput.value = curHub;
  }

  const logsEl = document.getElementById("logs");
  logsEl.textContent = (s.logs || []).slice(-10).join("\n") || "暂无事件日志";
  logsEl.scrollTop = logsEl.scrollHeight;
}

document.getElementById("btn-toggle").addEventListener("click", async () => {
  await chrome.runtime.sendMessage({ type: "popup_toggle_bridging", discardPending: false });
  setTimeout(refresh, 150);
});

document.getElementById("btn-master").addEventListener("click", async () => {
  const r = await chrome.runtime.sendMessage({ type: "popup_set_master" });
  if (!r?.ok) alert(r?.error || "切换主控失败");
  setTimeout(refresh, 150);
});

document.getElementById("btn-circuit").addEventListener("click", async () => {
  await chrome.runtime.sendMessage({ type: "popup_resume_circuit" });
  setTimeout(refresh, 150);
});

document.getElementById("btn-bind").addEventListener("click", async () => {
  const r = await chrome.runtime.sendMessage({ type: "popup_bind_current" });
  if (!r?.ok) alert(r?.error || "绑定失败");
  refresh();
});

document.getElementById("btn-forward").addEventListener("click", async () => {
  const r = await chrome.runtime.sendMessage({ type: "popup_manual_forward" });
  if (!r?.ok) alert(r?.error || "转发失败");
  setTimeout(refresh, 200);
});

const lockInputEl = document.getElementById("lock-input");
lockInputEl.addEventListener("input", () => { lockInputEl.dataset.dirty = "1"; });

document.getElementById("btn-lock-cur").addEventListener("click", async () => {
  const s = await chrome.runtime.sendMessage({ type: "popup_get_status" });
  const sid = s?.currentSessionId || "";
  if (!sid) {
    alert("当前标签页 URL 中未检测到会话 ID（请先打开具体的 Web 会话）");
    return;
  }
  delete lockInputEl.dataset.dirty;
  await chrome.runtime.sendMessage({ type: "popup_set_locked_session", sessionId: sid });
  setTimeout(refresh, 150);
});

document.getElementById("btn-lock-apply").addEventListener("click", async () => {
  const sid = lockInputEl.value.trim();
  if (!sid) {
    alert("请先输入会话 ID，或点“解除锁定”");
    return;
  }
  delete lockInputEl.dataset.dirty;
  await chrome.runtime.sendMessage({ type: "popup_set_locked_session", sessionId: sid });
  setTimeout(refresh, 150);
});

document.getElementById("btn-lock-clear").addEventListener("click", async () => {
  delete lockInputEl.dataset.dirty;
  lockInputEl.value = "";
  await chrome.runtime.sendMessage({ type: "popup_set_locked_session", sessionId: "" });
  setTimeout(refresh, 150);
});

const advBox = document.getElementById("adv-box");
const hubInputEl = document.getElementById("hub-input");
hubInputEl.addEventListener("input", () => { hubInputEl.dataset.dirty = "1"; });

document.getElementById("btn-adv").addEventListener("click", () => {
  advBox.classList.toggle("open");
});

async function applyBridgeUrl(url) {
  delete hubInputEl.dataset.dirty;
  const res = await chrome.runtime.sendMessage({ type: "popup_set_bridge_url", url });
  if (res && res.bridgeHttpBase) {
    hubInputEl.value = res.bridgeHttpBase;
  }
  setTimeout(refresh, 400);
}

document.getElementById("btn-hub-ip").addEventListener("click", () => {
  applyBridgeUrl("http://127.0.0.1:8765");
});

document.getElementById("btn-hub-local").addEventListener("click", () => {
  applyBridgeUrl("http://localhost:8765");
});

document.getElementById("btn-hub-save").addEventListener("click", () => {
  applyBridgeUrl(hubInputEl.value.trim() || "http://127.0.0.1:8765");
});

refresh();
