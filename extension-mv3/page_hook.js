// Runs in MAIN world on Gemini / ChatGPT pages to intercept triggered file downloads
// only while content.js has armed __webaiCaptureDownloads.
(() => {
  if (window.__webaiPageHookInstalled) return;
  window.__webaiPageHookInstalled = true;
  window.__webaiCaptureDownloads = false;
  window.__webaiExpectedName = "";
  window.__webaiExpectedExt = "";

  const blobMap = new Map();

  function extGroup(ext) {
    const e = String(ext || "").toLowerCase().replace(/^\./, "");
    if (e === "jpeg" || e === "jpg") return "jpg";
    if (e === "xls" || e === "xlsx") return "xlsx";
    if (e === "doc" || e === "docx") return "docx";
    if (e === "ppt" || e === "pptx") return "pptx";
    if (e === "yml" || e === "yaml") return "yaml";
    if (e === "htm" || e === "html") return "html";
    return e;
  }

  function extFromName(name) {
    const m = String(name || "").trim().match(/\.([A-Za-z0-9]{1,8})$/);
    return m ? extGroup(m[1]) : "";
  }

  function isMismatchedDownload(name, mime) {
    const exp = window.__webaiExpectedExt;
    if (!exp) return false;
    const isExpImg = /^(png|jpg|webp|gif|svg|bmp)$/.test(exp);
    const ct = String(mime || "").toLowerCase();
    if (!isExpImg && ct.startsWith("image/")) return true;
    const gotExt = extFromName(name);
    if (gotExt && gotExt !== exp) return true;
    return false;
  }

  function parseContentDispositionName(cd) {
    if (!cd) return "";
    const utf8 = cd.match(/filename\*=(?:UTF-8''|utf-8'')([^;\r\n]+)/i);
    if (utf8) {
      try {
        return decodeURIComponent(utf8[1].trim().replace(/^["']|["']$/g, ""));
      } catch (_) {}
    }
    const plain = cd.match(/filename=([^;\r\n]+)/i);
    return plain ? plain[1].trim().replace(/^["']|["']$/g, "") : "";
  }

  function arrayBufferToBase64Local(buf) {
    const bytes = new Uint8Array(buf);
    let bin = "";
    const chunk = 0x8000;
    for (let i = 0; i < bytes.length; i += chunk) {
      bin += String.fromCharCode(...bytes.subarray(i, i + chunk));
    }
    return btoa(bin);
  }

  function blobToBase64(blob) {
    return blob.arrayBuffer().then(arrayBufferToBase64Local);
  }

  // Only auto-capture strict binary document MIME types on generic fetch/XHR;
  // text/json/code files (.json, .py, .csv, .txt) are captured via Content-Disposition: attachment,
  // anchor.click(), window.open(), or chrome.downloads so normal JSON API calls are never mistaken for files.
  const CAPTURE_MIME_RE = /application\/(?:pdf|vnd\.openxmlformats|vnd\.ms-|zip|x-zip)/i;

  const origCreateObjectURL = URL.createObjectURL.bind(URL);
  URL.createObjectURL = function (obj) {
    const u = origCreateObjectURL(obj);
    if (obj instanceof Blob) {
      blobMap.set(u, obj);
      setTimeout(() => blobMap.delete(u), 60000);
      if (window.__webaiCaptureDownloads && obj.size > 0 && obj.size <= 25 * 1024 * 1024) {
        const mime = String(obj.type || "");
        if (isMismatchedDownload("", mime)) return u;
        if (CAPTURE_MIME_RE.test(mime)) {
          blobToBase64(obj).then((b64) => emitCaptured(u, "", b64)).catch(() => {});
        } else if (obj.size >= 5 && (!mime || /octet-stream/i.test(mime))) {
          obj.slice(0, 5).text().then((head) => {
            if (head === "%PDF-") {
              return blobToBase64(obj).then((b64) => emitCaptured(u, "", b64));
            }
          }).catch(() => {});
        }
      }
    }
    return u;
  };

  function emitCaptured(url, name, b64) {
    window.postMessage({ __webaiDownload: true, url: url || "", name: name || "", b64: b64 || "" }, "*");
  }

  const origFetch = window.fetch.bind(window);
  let lastChatGPTAuth = "";
  let lastChatGPTAccount = "";
  function rememberChatGPTHeaders(args) {
    try {
      const url = typeof args[0] === "string" ? args[0] : (args[0]?.url || "");
      if (!/chatgpt\.com\/backend-api|\/backend-api\//i.test(url)) return;
      const hdrs = args[1]?.headers || args[0]?.headers;
      if (!hdrs) return;
      if (typeof hdrs.get === "function") {
        const auth = hdrs.get("authorization") || hdrs.get("Authorization");
        const acct = hdrs.get("chatgpt-account-id") || hdrs.get("ChatGPT-Account-Id");
        if (auth) lastChatGPTAuth = auth;
        if (acct) lastChatGPTAccount = acct;
      } else if (typeof hdrs === "object") {
        for (const [k, v] of Object.entries(hdrs)) {
          const lk = k.toLowerCase();
          if (lk === "authorization" && v) lastChatGPTAuth = String(v);
          if (lk === "chatgpt-account-id" && v) lastChatGPTAccount = String(v);
        }
      }
    } catch (_) {}
  }

  window.fetch = function (...args) {
    rememberChatGPTHeaders(args);
    const p = origFetch(...args);
    if (window.__webaiCaptureDownloads) {
      p.then((res) => {
        try {
          if (!res || !res.ok) return;
          const ct = String(res.headers.get("content-type") || "");
          const cd = String(res.headers.get("content-disposition") || "");
          const resUrl = String(res.url || "");
          // ChatGPT sandbox download API returns JSON { download_url, file_name } instead of raw bytes.
          if (/\/backend-api\/.*\/download\b/i.test(resUrl) && /application\/json/i.test(ct)) {
            res.clone().json().then((data) => {
              const dlUrl = String(data?.download_url || data?.url || "").trim();
              if (!dlUrl) return;
              let fname = String(data?.file_name || data?.filename || "").trim();
              if (!fname) {
                try {
                  const sp = new URL(resUrl, location.href).searchParams.get("sandbox_path") || "";
                  fname = sp.split("/").pop() || "";
                } catch (_) {}
              }
              if (isMismatchedDownload(fname, "")) return;
              emitCaptured(dlUrl, fname, "");
            }).catch(() => {});
            return;
          }
          if (!CAPTURE_MIME_RE.test(ct) && !/attachment/i.test(cd)) return;
          const cdName = parseContentDispositionName(cd);
          if (isMismatchedDownload(cdName, ct)) return;
          const cloned = res.clone();
          cloned.blob().then((blob) => {
            if (!blob || blob.size <= 0 || blob.size > 25 * 1024 * 1024) return;
            if (isMismatchedDownload(cdName, blob.type || ct)) return;
            return blobToBase64(blob).then((b64) => {
              emitCaptured(resUrl, cdName, b64);
            });
          }).catch(() => {});
        } catch (_) {}
      }).catch(() => {});
    }
    return p;
  };

  const origXHRSend = XMLHttpRequest.prototype.send;
  XMLHttpRequest.prototype.send = function (...args) {
    if (window.__webaiCaptureDownloads) {
      this.addEventListener("load", () => {
        try {
          if (!window.__webaiCaptureDownloads || this.status < 200 || this.status >= 300) return;
          const ct = String(this.getResponseHeader("content-type") || "");
          const cd = String(this.getResponseHeader("content-disposition") || "");
          if (!CAPTURE_MIME_RE.test(ct) && !/attachment/i.test(cd)) return;
          const name = parseContentDispositionName(cd);
          if (isMismatchedDownload(name, ct)) return;
          const url = this.responseURL || "";
          if (this.response instanceof Blob && this.response.size > 0 && this.response.size <= 25 * 1024 * 1024) {
            blobToBase64(this.response).then((b64) => emitCaptured(url, name, b64)).catch(() => {});
          } else if (this.response instanceof ArrayBuffer && this.response.byteLength > 0 && this.response.byteLength <= 25 * 1024 * 1024) {
            emitCaptured(url, name, arrayBufferToBase64Local(this.response));
          }
        } catch (_) {}
      }, { once: true });
    }
    return origXHRSend.apply(this, args);
  };

  const origAnchorClick = HTMLAnchorElement.prototype.click;
  HTMLAnchorElement.prototype.click = function (...args) {
    if (window.__webaiCaptureDownloads && this.href) {
      const href = String(this.href || "");
      const dl = String(this.getAttribute("download") || this.download || "");
      const blob = blobMap.get(href);
      if (blob) {
        blobToBase64(blob)
          .then((b64) => emitCaptured(href, dl, b64))
          .catch(() => emitCaptured(href, dl, ""));
        return;
      }
      emitCaptured(href, dl, "");
      return;
    }
    return origAnchorClick.apply(this, args);
  };

  const origOpen = window.open;
  window.open = function (url, ...rest) {
    if (window.__webaiCaptureDownloads && url) {
      emitCaptured(String(url), "", "");
      return null;
    }
    return origOpen.call(this, url, ...rest);
  };

  async function buildChatGPTApiHeaders() {
    const headers = { Accept: "application/json" };
    if (!lastChatGPTAuth) {
      try {
        const sr = await origFetch("/api/auth/session", { credentials: "include" });
        if (sr.ok) {
          const sd = await sr.json();
          if (sd?.accessToken) lastChatGPTAuth = `Bearer ${sd.accessToken}`;
          if (!lastChatGPTAccount && sd?.account?.id) lastChatGPTAccount = String(sd.account.id);
        }
      } catch (_) {}
    }
    if (!lastChatGPTAccount) {
      const cm = document.cookie.match(/(?:^|;\s*)_account=([^;]+)/);
      if (cm && cm[1]) lastChatGPTAccount = decodeURIComponent(cm[1]);
    }
    if (lastChatGPTAuth) headers["Authorization"] = lastChatGPTAuth;
    if (lastChatGPTAccount) headers["ChatGPT-Account-Id"] = lastChatGPTAccount;
    return headers;
  }

  async function fetchChatGPTInterpreterUrl(convId, msgId, pathOrName) {
    if (!convId || !msgId || !pathOrName) return null;
    const headers = await buildChatGPTApiHeaders();
    const sandboxPath = pathOrName.startsWith("/") ? pathOrName : `/mnt/data/${pathOrName}`;
    const apiUrl =
      `/backend-api/conversation/${encodeURIComponent(convId)}/interpreter/download` +
      `?download_intent=true&message_id=${encodeURIComponent(msgId)}&sandbox_path=${encodeURIComponent(sandboxPath)}`;
    const r = await origFetch(apiUrl, { credentials: "include", headers });
    if (!r.ok) return null;
    const data = await r.json();
    const dlUrl = String(data?.download_url || data?.url || "").trim();
    if (!dlUrl) return null;
    const fallbackName = sandboxPath.split("/").pop() || pathOrName;
    const outName = String(data?.file_name || data?.filename || fallbackName).trim() || fallbackName;
    return { url: dlUrl, name: outName };
  }

  async function resolveChatGPTInterpreterDownload(convId, msgId, filename) {
    try {
      const hit = await fetchChatGPTInterpreterUrl(convId, msgId, filename);
      if (!hit) return;
      if (isMismatchedDownload(hit.name, "")) return;
      emitCaptured(hit.url, hit.name, "");
    } catch (_) {}
  }

  async function discoverChatGPTSandboxFiles(convId, msgIds) {
    const out = [];
    const seenPaths = new Set();
    try {
      if (!convId || !Array.isArray(msgIds) || msgIds.length === 0) return out;
      const headers = await buildChatGPTApiHeaders();
      const r = await origFetch(`/backend-api/conversation/${encodeURIComponent(convId)}`, {
        credentials: "include",
        headers,
      });
      if (!r.ok) return out;
      const conv = await r.json();
      const mapping = conv?.mapping || {};
      const addPath = (rawPath, msgId) => {
        let p = String(rawPath || "").trim();
        try { p = decodeURIComponent(p); } catch (_) {}
        p = p.replace(/[),.;]+$/, "");
        if (!p.startsWith("/mnt/data/")) return;
        const name = p.split("/").pop() || "";
        if (!name || !/\.[a-z0-9]{1,8}$/i.test(name)) return;
        const key = p.toLowerCase();
        if (seenPaths.has(key)) return;
        seenPaths.add(key);
        out.push({ sandboxPath: p, name, msgId });
      };

      const scanNode = (nodeId, resolveMsgId) => {
        const node = mapping[nodeId];
        const msg = node?.message;
        if (!msg) return;
        const raw = JSON.stringify(msg);
        // 1) Explicit sandbox:/mnt/data/... URIs (Markdown links, DIL JSON payloads, citations).
        const sandboxRe = /sandbox:(\/mnt\/data\/[^"'\s)\\<>]+)/g;
        let m;
        while ((m = sandboxRe.exec(raw)) !== null) {
          addPath(m[1], resolveMsgId);
        }
        // 2) Explicit "sandbox_path":"/mnt/data/..." metadata fields.
        const fieldRe = /"sandbox_path"\s*:\s*"(\/mnt\/data\/[^"]+)"/g;
        while ((m = fieldRe.exec(raw)) !== null) {
          addPath(m[1], resolveMsgId);
        }
      };

      for (const mid of msgIds) {
        scanNode(mid, mid);
      }
      // Fallback: if a turn's sandbox links live on an immediate child/parent tool message in mapping.
      if (out.length === 0) {
        for (const mid of msgIds) {
          const node = mapping[mid];
          if (!node) continue;
          if (node.parent) scanNode(node.parent, mid);
          if (Array.isArray(node.children)) {
            for (const cid of node.children) scanNode(cid, mid);
          }
        }
      }
    } catch (_) {}
    return out;
  }

  window.addEventListener("message", (ev) => {
    if (ev.source !== window || !ev.data) return;
    if (ev.data.__webaiSetCapture) {
      window.__webaiCaptureDownloads = Boolean(ev.data.active);
      window.__webaiExpectedName = window.__webaiCaptureDownloads ? String(ev.data.expectedName || "") : "";
      window.__webaiExpectedExt = window.__webaiCaptureDownloads ? extFromName(window.__webaiExpectedName) : "";
      return;
    }
    if (ev.data.__webaiChatGPTInterpreterDownload && window.__webaiCaptureDownloads) {
      resolveChatGPTInterpreterDownload(ev.data.convId, ev.data.msgId, ev.data.filename);
      return;
    }
    if (ev.data.__webaiDiscoverChatGPTSandboxFiles && ev.data.reqId) {
      const reqId = ev.data.reqId;
      discoverChatGPTSandboxFiles(ev.data.convId, ev.data.msgIds)
        .then((files) => window.postMessage({ __webaiPageRpcResp: true, reqId, files }, "*"))
        .catch(() => window.postMessage({ __webaiPageRpcResp: true, reqId, files: [] }, "*"));
      return;
    }
    if (ev.data.__webaiResolveChatGPTSandboxUrl && ev.data.reqId) {
      const reqId = ev.data.reqId;
      fetchChatGPTInterpreterUrl(ev.data.convId, ev.data.msgId, ev.data.sandboxPath || ev.data.filename)
        .then((hit) => window.postMessage({ __webaiPageRpcResp: true, reqId, hit }, "*"))
        .catch(() => window.postMessage({ __webaiPageRpcResp: true, reqId, hit: null }, "*"));
    }
  });
})();
