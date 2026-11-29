// Runs in MAIN world on https://gemini.google.com/* to intercept triggered file downloads
// only while content.js has armed __webaiCaptureDownloads.
(() => {
  if (window.__webaiPageHookInstalled) return;
  window.__webaiPageHookInstalled = true;
  window.__webaiCaptureDownloads = false;

  const blobMap = new Map();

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

  const CAPTURE_MIME_RE = /application\/(?:pdf|vnd\.openxmlformats|vnd\.ms-|zip|x-zip)/i;

  const origCreateObjectURL = URL.createObjectURL.bind(URL);
  URL.createObjectURL = function (obj) {
    const u = origCreateObjectURL(obj);
    if (obj instanceof Blob) {
      blobMap.set(u, obj);
      setTimeout(() => blobMap.delete(u), 60000);
      if (window.__webaiCaptureDownloads && obj.size > 0 && obj.size <= 25 * 1024 * 1024) {
        const mime = String(obj.type || "");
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
  window.fetch = function (...args) {
    const p = origFetch(...args);
    if (window.__webaiCaptureDownloads) {
      p.then((res) => {
        try {
          if (!res || !res.ok) return;
          const ct = String(res.headers.get("content-type") || "");
          const cd = String(res.headers.get("content-disposition") || "");
          if (!CAPTURE_MIME_RE.test(ct) && !/attachment/i.test(cd)) return;
          const cloned = res.clone();
          cloned.blob().then((blob) => {
            if (!blob || blob.size <= 0 || blob.size > 25 * 1024 * 1024) return;
            return blobToBase64(blob).then((b64) => {
              emitCaptured(res.url || "", parseContentDispositionName(cd), b64);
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

  window.addEventListener("message", (ev) => {
    if (ev.source !== window || !ev.data || !ev.data.__webaiSetCapture) return;
    window.__webaiCaptureDownloads = Boolean(ev.data.active);
  });
})();
