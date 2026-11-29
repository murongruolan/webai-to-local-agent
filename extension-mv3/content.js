"use strict";

(function () {
  const INSTANCE_ID = Math.random().toString(36).slice(2) + "-" + Date.now();
  document.documentElement.dataset.wbBridgeOwner = INSTANCE_ID;
  document.dispatchEvent(new CustomEvent("wb-bridge-takeover", { detail: { owner: INSTANCE_ID } }));

  if (window.__geminiBridgeV3 && typeof window.__geminiBridgeV3.destroy === "function") {
    try { window.__geminiBridgeV3.destroy(); } catch (_) {}
  }

  function isAlive() {
    try {
      return Boolean(chrome?.runtime?.id) && document.documentElement.dataset.wbBridgeOwner === INSTANCE_ID;
    } catch (_) {
      return false;
    }
  }

  const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
  const IS_CHATGPT = /(?:^|\.)(?:chatgpt\.com|chat\.openai\.com)$/i.test(location.hostname);
  const SITE_NAME = IS_CHATGPT ? "ChatGPT" : "Gemini";
  const SITE_PREFIX = IS_CHATGPT ? "chatgpt" : "gemini";
  const seenKeys = new Set();
  const seenTurnIds = new Set();
  let maxForwardedTurnNum = -1;
  const forwardedEls = new WeakSet();
  const completedAtMap = new WeakMap();
  const replyStableMap = new WeakMap();
  const wokeForTurn = new WeakSet();
  let sending = false;
  let capturingReply = false;
  let wakingTab = false;
  let cancelSendEpoch = 0;
  const cancelledSendIds = new Set();
  let lastChoiceClose = 0;
  let lastCheckAt = 0;
  let microtaskQueued = false;
  let trailingTimer = null;
  let observer = null;
  let fallbackInterval = null;
  let lockedSessionId = "";
  let lastHref = location.href;
  let lastNavAt = Date.now();
  let imgWaitState = null;
  let viewerAutoCloseSince = 0;
  let suppressMutation = false;
  let bridgeState = {
    wsConnected: false,
    isBound: false,
    bridging: false,
    outboxPending: 0,
    inboxPending: 0,
    circuitBroken: false,
    circuitReason: "",
  };
  let statusHost = null;
  let statusShadow = null;
  let uiRefs = {};
  let toastTimer = null;
  let guardedEl = null;

  function isGuardActive() {
    if (!bridgeState.wsConnected || !bridgeState.isBound || !bridgeState.bridging) return false;
    if (!lockedSessionId) return true;
    return extractSessionId(location.href) === lockedSessionId;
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

  function syncUrlChange() {
    if (location.href !== lastHref) {
      const prevSid = extractSessionId(lastHref);
      lastHref = location.href;
      lastNavAt = Date.now();
      const sid = extractSessionId(lastHref);
      if (sid !== prevSid) {
        seenTurnIds.clear();
        maxForwardedTurnNum = -1;
      }
      chrome.runtime.sendMessage({ type: "tab_url_changed", url: lastHref, session_id: sid }).catch(() => {});
      renderStatusUI();
    }
  }

  function isHistoryLoading() {
    if (!IS_CHATGPT) {
      const busy = document.querySelector('main mat-progress-bar, main [role="progressbar"], infinite-scroller mat-spinner');
      if (busy) {
        const r = busy.getBoundingClientRect();
        if (r.width > 0 && r.height > 0) return true;
      }
    }
    const sid = extractSessionId(location.href);
    const turnCount = IS_CHATGPT
      ? document.querySelectorAll("[data-conversation-role], [data-message-author-role]").length
      : document.querySelectorAll("user-query, model-response").length;
    if (sid && turnCount === 0) {
      // Saved conversation URL still fetching history after load/navigation.
      if (Date.now() - lastNavAt < 5000) return true;
    }
    return false;
  }

  async function waitForPageHydrated(timeoutMs = 20000) {
    await waitFor(() => {
      if (document.readyState !== "complete") return false;
      const ed = getEditor();
      if (!ed) return false;
      const r = ed.getBoundingClientRect();
      if (r.width === 0 || r.height === 0) return false;
      if (Date.now() - lastNavAt < 1200) return false;
      return !isHistoryLoading();
    }, timeoutMs, 350);
  }

  const MIME = {
    json: "application/json", txt: "text/plain", md: "text/markdown",
    csv: "text/csv", html: "text/html", htm: "text/html",
    png: "image/png", jpg: "image/jpeg", jpeg: "image/jpeg", gif: "image/gif", webp: "image/webp",
    pdf: "application/pdf",
    docx: "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
    doc: "application/msword",
    xlsx: "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
    xls: "application/vnd.ms-excel",
    zip: "application/zip", yaml: "text/yaml", yml: "text/yaml", xml: "application/xml",
    py: "text/x-python", js: "text/javascript", ts: "text/typescript", go: "text/x-go",
    sh: "application/x-sh", bat: "text/plain",
  };

  function mimeOf(name) {
    const ext = (name.split(".").pop() || "").toLowerCase();
    return MIME[ext] || "application/octet-stream";
  }

  function hashText(s) {
    let h = 5381;
    for (let i = 0; i < s.length; i++) h = ((h << 5) + h + s.charCodeAt(i)) >>> 0;
    return "h" + h.toString(36) + "-" + s.length;
  }

  function base64ToUint8Array(b64) {
    const bin = atob(b64);
    const out = new Uint8Array(bin.length);
    for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
    return out;
  }

  function waitFor(fn, timeout, step = 400) {
    return new Promise((resolve, reject) => {
      const t0 = Date.now();
      const t = setInterval(() => {
        try {
          if (fn()) {
            clearInterval(t);
            resolve(true);
            return;
          }
        } catch (_) {}
        if (Date.now() - t0 > timeout) {
          clearInterval(t);
          reject(new Error("等待超时"));
        }
      }, step);
    });
  }

  // ================= WebAI Site DOM (Gemini & ChatGPT) =================
  function getEditor() {
    if (IS_CHATGPT) {
      return document.querySelector(
        '#prompt-textarea[contenteditable="true"], div.ProseMirror[contenteditable="true"], textarea#prompt-textarea, textarea#mobile-composer-prompt, form textarea'
      );
    }
    return document.querySelector(
      'div.ql-editor[contenteditable="true"], rich-textarea div[contenteditable="true"]'
    );
  }

  function isGenerating() {
    if (IS_CHATGPT) {
      return Boolean(
        document.querySelector(
          'form button[aria-label*="停止"], form button[aria-label*="Stop" i], button[data-testid="stop-button"], button[aria-label*="Stop streaming" i], button[aria-label*="Stop generating" i], button[aria-label*="停止生成"], button[aria-label*="停止响应"], .result-streaming'
        )
      );
    }
    return !!document.querySelector(
      'button[aria-label*="停止"], button[aria-label*="终止"], button[aria-label*="Stop"], button[aria-label*="stop"]'
    );
  }

  function getChatGPTAssistantRoots(el) {
    if (!el) return [];
    const bodies = [...el.querySelectorAll("[data-response-body]")].filter(
      (b) => !b.closest('[data-conversation-role="user"], [data-message-author-role="user"]')
    );
    if (bodies.length > 0) return bodies;
    const single =
      el.querySelector('[data-markdown-text-style="assistant-message"]') ||
      el.querySelector('[data-conversation-role="assistant"]') ||
      el.querySelector('[data-message-author-role="assistant"]') ||
      el;
    return single ? [single] : [];
  }

  function replyCompleted(el) {
    if (IS_CHATGPT) {
      if (el.querySelector(".result-streaming")) return false;
      // If any turn-state node on or inside this turn is still non-complete, the turn is still running.
      const stateNodes = [];
      if (el.hasAttribute("data-talvt-turn-state")) stateNodes.push(el);
      stateNodes.push(...el.querySelectorAll("[data-talvt-turn-state]"));
      for (const sn of stateNodes) {
        const st = (sn.getAttribute("data-talvt-turn-state") || "").toLowerCase();
        if (st && st !== "complete") return false;
      }

      // Inside [data-virtualized-turn], BOTH user and assistant messages share the same turn wrapper
      // and the user message has its own actionRow / copy button BEFORE the assistant message.
      // Only accept action rows/buttons that belong to the assistant (strictly AFTER the assistant content).
      const hasUserInEl = Boolean(
        el.querySelector('[data-conversation-role="user"], [data-message-author-role="user"]')
      );
      const assistantContentNodes = getChatGPTAssistantRoots(el);
      const lastAssistantContent = assistantContentNodes.length
        ? assistantContentNodes[assistantContentNodes.length - 1]
        : null;
      const isAssistantActionEl = (node) => {
        if (!node) return false;
        if (
          node.closest(
            '[data-conversation-role="user"], [data-message-author-role="user"], [class*="user-message"]'
          )
        ) {
          return false;
        }
        if (
          node.closest(
            'pre, code, .markdown, [data-response-body], [data-testid="generated-image-gallery"], [data-testid="generated-image-preview"]'
          )
        ) {
          return false;
        }
        if (hasUserInEl) {
          if (!lastAssistantContent) return false;
          return Boolean(
            lastAssistantContent.compareDocumentPosition(node) & Node.DOCUMENT_POSITION_FOLLOWING
          );
        }
        return true;
      };

      // 2026 ChatGPT actionRow sibling to [data-conversation-role="assistant"] inside [data-virtualized-turn].
      const actionRows = [...el.querySelectorAll('[class*="actionRow-"]')].filter(isAssistantActionEl);
      for (const actionRow of actionRows) {
        const hasAction = [...actionRow.querySelectorAll("button[aria-label]")].some((b) =>
          /复制|Copy|朗读|Read aloud|反馈|Good response|Bad response|答得好|答得不好|分享|Share|重新生成|Regenerate|Try again|More actions|更多操作/i.test(
            b.getAttribute("aria-label") || ""
          )
        );
        if (hasAction) return true;
      }

      const turnActionBtns = [
        ...el.querySelectorAll(
          'button[data-testid="copy-turn-action-button"], button[data-testid="good-response-turn-action-button"], button[data-testid="bad-response-turn-action-button"]'
        ),
      ].filter(isAssistantActionEl);
      if (turnActionBtns.length > 0) {
        return true;
      }

      // Fallback: turn-level action button outside assistant content / user bubble / code blocks.
      return [...el.querySelectorAll("button[aria-label]")].some((b) => {
        if (!isAssistantActionEl(b)) return false;
        if (
          b.closest(
            "[data-conversation-role='assistant'], [data-message-author-role='assistant']"
          )
        ) {
          return false;
        }
        return /Copy|复制|Good response|Bad response|答得好|答得不好|Regenerate|重新生成|Try again|Read aloud|朗读|Share|分享/i.test(
          b.getAttribute("aria-label") || ""
        );
      });
    }
    return [...el.querySelectorAll("button[aria-label]")].some((b) =>
      /答得好|答得不好|重做|复制|Good response|Bad response|Regenerate|Copy/.test(
        b.getAttribute("aria-label") || ""
      )
    );
  }

  function getSendButton() {
    if (IS_CHATGPT) {
      return document.querySelector(
        'button[data-testid="send-button"], button#composer-submit-button:not([data-testid="stop-button"]), form button[aria-label="发送"], form button[aria-label="Send"], form button[aria-label*="发送"], form button[aria-label*="Send"]'
      );
    }
    return document.querySelector('button[aria-label*="发送"], button[aria-label*="Send"]');
  }

  function getFileInput(files) {
    if (IS_CHATGPT) {
      const scope = getComposerScope(getEditor());
      const inputs = [...scope.querySelectorAll('input[type="file"]'), ...document.querySelectorAll('input[type="file"]')];
      const unique = [...new Set(inputs)];
      // Always prefer the unrestricted multiple file input (accept="" && multiple) so both multi-image and PDF/docs work.
      const generalMulti = unique.find((inp) => inp.multiple && !(inp.getAttribute("accept") || "").trim());
      if (generalMulti) return generalMulti;
      const generalAny = unique.find((inp) => !(inp.getAttribute("accept") || "").trim());
      if (generalAny) return generalAny;
      const anyMulti = unique.find((inp) => inp.multiple);
      return anyMulti || unique[0] || null;
    }
    return [...document.querySelectorAll('input[type="file"]')][0] || null;
  }

  function getModelResponses() {
    if (IS_CHATGPT) {
      const vTurns = [...document.querySelectorAll("[data-virtualized-turn]")].filter((t) =>
        t.querySelector('[data-conversation-role="assistant"], [data-response-body]')
      );
      if (vTurns.length > 0) return vTurns;
      const articles = [...document.querySelectorAll("article")].filter((a) =>
        a.querySelector('[data-message-author-role="assistant"], [data-conversation-role="assistant"]')
      );
      if (articles.length > 0) return articles;
      return [...document.querySelectorAll('[data-conversation-role="assistant"], [data-message-author-role="assistant"]')];
    }
    return [...document.querySelectorAll("model-response")];
  }

  function getUserMessageCount() {
    if (IS_CHATGPT) {
      return document.querySelectorAll('[data-conversation-role="user"], [data-message-author-role="user"]').length;
    }
    return document.querySelectorAll("user-query").length;
  }

  function isNonSelectableChip(node) {
    if (!node || node.nodeType !== 1) return false;
    if (node.tagName === "PRE" || node.tagName === "CODE") return false;
    if (node.closest && node.closest("pre, code")) return false;
    if (node.querySelector && node.querySelector("pre, code")) return false;
    try {
      const cs = getComputedStyle(node);
      if (cs.userSelect === "none" || cs.webkitUserSelect === "none") return true;
    } catch (_) {}
    const tag = node.tagName || "";
    return tag === "SOURCE-FOOTNOTE" || tag === "SOURCES-CAROUSEL-INLINE" || tag === "BUTTON";
  }

  const CANVAS_HINT_RE = /^(直接修改或使用\s*Gemini\s*修改|可点击任意位置[，,]?\s*直接输入和修改|Click anywhere to edit|Ask Gemini to edit)/i;
  const CANVAS_FILE_EXT_RE = /\.(md|txt|pdf|json|csv|xlsx?|docx?|pptx?|zip|rtf|ya?ml|xml|py|go|js|ts|html?|sh|bat|sql|css)$/i;
  const MENTIONED_FILE_RE = /[A-Za-z0-9_\-\u4e00-\u9fa5][A-Za-z0-9_.\-\u4e00-\u9fa5]{0,96}\.(?:md|txt|pdf|json|csv|xlsx?|docx?|pptx?|zip|rtf|ya?ml|xml|py|go|js|ts|html?|sh|bat|sql|css)\b/g;

  function findCanvasCards(el) {
    const cards = [];
    const seen = new Set();
    const msgRoot = el.querySelector("message-content") || el;

    const addCard = (card, titleHint) => {
      if (!card || seen.has(card)) return;
      const bodyEl =
        card.querySelector(".ProseMirror, [contenteditable='true']") ||
        card.querySelector(".markdown, message-content > div") ||
        card;

      for (const existing of cards) {
        if (
          existing.card === card ||
          existing.card.contains(card) ||
          card.contains(existing.card) ||
          existing.bodyEl === bodyEl ||
          (existing.bodyEl && bodyEl && (existing.bodyEl.contains(bodyEl) || bodyEl.contains(existing.bodyEl)))
        ) {
          return;
        }
      }
      seen.add(card);

      // Locate Canvas top toolbar containing Export/导出 or Undo/Redo/Close buttons without swallowing bodyEl.
      let headerBar = null;
      const btns = [...card.querySelectorAll("button")];
      for (const b of btns) {
        const lbl = `${b.innerText || ""} ${b.getAttribute("aria-label") || ""}`.trim();
        if (/导出|Export|复制内容|Copy contents|撤销|Undo|重做|Redo/i.test(lbl)) {
          let row = b.parentElement;
          while (row && row !== card && !(bodyEl && bodyEl !== card && row.contains(bodyEl))) {
            headerBar = row;
            if (row.parentElement === card) break;
            row = row.parentElement;
          }
          if (headerBar) break;
        }
      }

      let title = (titleHint || "").trim();
      if (!title && headerBar) {
        const cloned = headerBar.cloneNode(true);
        cloned.querySelectorAll("button, svg, [role='button']").forEach((n) => n.remove());
        title = (cloned.innerText || cloned.textContent || "").trim().split(/\r?\n/)[0].trim();
      }
      if (!title && bodyEl) {
        const h = bodyEl.querySelector("h1, h2, h3");
        if (h) title = (h.textContent || "").trim();
      }
      cards.push({ card, headerBar, bodyEl, title });
    };

    // 1) Explicit Canvas / Immersive containers inside model-response.
    el.querySelectorAll("immersive-editor, code-immersive-panel, deep-research-immersive-panel, artifact-card").forEach((c) => {
      addCard(c, "");
    });

    // 2) Structural detection: editable ProseMirror / contenteditable inside model-response.
    el.querySelectorAll(".ProseMirror, [contenteditable='true']").forEach((ed) => {
      if (ed.closest("rich-textarea, .input-area-container, code-block, .code-block")) return;
      let cur = ed.parentElement;
      let best = ed.parentElement;
      while (cur && cur !== msgRoot && cur !== el) {
        best = cur;
        if (cur.querySelector("button") && /导出|Export/i.test(cur.innerText || "")) {
          break;
        }
        cur = cur.parentElement;
      }
      if (best && !best.closest("code-block, .code-block") && !best.querySelector("code-block")) {
        addCard(best || ed, "");
      }
    });

    // 3) Side-panel Canvas paired with collapsed chip inside model-response.
    if (cards.length === 0) {
      const chip = el.querySelector("immersive-entry-chip, [data-test-id*='immersive'], [class*='immersive-entry']");
      if (chip) {
        const chipTitle = (chip.innerText || "").trim().split(/\r?\n/)[0].trim();
        document.querySelectorAll("immersive-editor, code-immersive-panel, deep-research-immersive-panel").forEach((panel) => {
          if (!el.contains(panel)) addCard(panel, chipTitle);
        });
      }
    }
    return cards;
  }

  function buildSkipSetForResponse(el, cards) {
    const skipSet = new Set();
    for (const c of cards) {
      if (c.headerBar) skipSet.add(c.headerBar);
    }
    el.querySelectorAll("generated-file, generated-file-senna-preview, inline-preview, inline-edit-education-tooltip").forEach((n) => skipSet.add(n));
    el.querySelectorAll("*").forEach((n) => {
      const txt = (n.textContent || "").trim();
      if (!txt || txt.length > 180) return;
      if (CANVAS_HINT_RE.test(txt)) {
        // Skip leaf or immediate hint block so the surrounding editor isn't skipped.
        const hasLargeNonHintChild = [...(n.children || [])].some((ch) => (ch.textContent || "").trim().length > 180);
        if (!hasLargeNonHintChild) skipSet.add(n);
      }
    });
    return skipSet;
  }

  function detectCodeLang(pre) {
    const code = pre.querySelector("code");
    const cls = `${pre.className || ""} ${code?.className || ""}`;
    const m = cls.match(/language-([a-z0-9_+-]+)/i);
    if (m) return m[1].toLowerCase();
    const wrap = pre.closest("code-block, .code-block") || pre.parentElement;
    const hdr = wrap?.querySelector(".code-block-decoration, [class*='header'], [class*='language']");
    if (hdr) {
      const t = (hdr.textContent || "").trim().split(/\s+/)[0].toLowerCase();
      if (/^[a-z0-9_+-]{1,16}$/.test(t) && !/copy|复制/.test(t)) return t;
    }
    return "";
  }

  function domToMarkdown(root, skipSet, ctx = { listDepth: 0 }) {
    if (!root) return "";
    if (root.nodeType === 3) {
      return (root.nodeValue || "").replace(/[\t\r\n ]+/g, " ");
    }
    if (root.nodeType !== 1) return "";
    if (skipSet && skipSet.has(root)) return "";
    try {
      const cs = getComputedStyle(root);
      if (cs.display === "none" || cs.visibility === "hidden") return "";
    } catch (_) {}
    if (isNonSelectableChip(root)) return "";
    const tag = (root.tagName || "").toUpperCase();
    if (tag === "STYLE" || tag === "SCRIPT" || tag === "SVG" || tag === "NOSCRIPT") return "";
    if (root.getAttribute && root.getAttribute("aria-hidden") === "true" && !root.querySelector("pre, code")) return "";

    if (tag === "BR") return "\n";
    if (tag === "HR") return "\n\n---\n\n";
    if (tag === "PRE") {
      const codeEl = root.querySelector("code") || root;
      const raw = (codeEl.textContent || "").replace(/^\n+|\n+$/g, "");
      const lang = detectCodeLang(root);
      return `\n\n\`\`\`${lang}\n${raw}\n\`\`\`\n\n`;
    }
    if (tag === "CODE") {
      const t = (root.textContent || "").trim();
      return t ? `\`${t}\`` : "";
    }

    const renderChildren = (nextCtx = ctx) => {
      let buf = "";
      for (const ch of root.childNodes) {
        buf += domToMarkdown(ch, skipSet, nextCtx);
      }
      return buf;
    };

    if (/^H[1-6]$/.test(tag)) {
      const lvl = parseInt(tag.slice(1), 10);
      const t = renderChildren().trim();
      return t ? `\n\n${"#".repeat(lvl)} ${t}\n\n` : "";
    }
    if (tag === "OL" || tag === "UL") {
      const isOrd = tag === "OL";
      let num = isOrd ? parseInt(root.getAttribute("start") || "1", 10) || 1 : 0;
      const indent = "  ".repeat(ctx.listDepth || 0);
      const lines = [];
      for (const ch of root.children) {
        if ((ch.tagName || "").toUpperCase() !== "LI") continue;
        const inner = domToMarkdown(ch, skipSet, { listDepth: (ctx.listDepth || 0) + 1 }).trim();
        if (!inner) continue;
        const prefix = isOrd ? `${num++}. ` : "- ";
        lines.push(`${indent}${prefix}${inner}`);
      }
      return lines.length ? `\n\n${lines.join("\n")}\n\n` : "";
    }
    if (tag === "LI") {
      return renderChildren(ctx).replace(/^\n+|\n+$/g, "");
    }
    if (tag === "BLOCKQUOTE") {
      const t = renderChildren().trim();
      if (!t) return "";
      return `\n\n${t.split("\n").map((l) => `> ${l}`).join("\n")}\n\n`;
    }
    if (tag === "P" || tag === "DIV" || tag === "SECTION" || tag === "ARTICLE" || tag === "TR") {
      const inner = renderChildren().trim();
      if (!inner) return "";
      return `\n\n${inner}\n\n`;
    }
    if (tag === "TD" || tag === "TH") {
      return renderChildren().trim() + " | ";
    }
    return renderChildren();
  }

  function normalizeMarkdownText(s) {
    return (s || "")
      .replace(/[ \t]+\n/g, "\n")
      .replace(/\n[ \t]+/g, "\n")
      .replace(/\n{3,}/g, "\n\n")
      .trim();
  }

  function responseText(el) {
    if (IS_CHATGPT) {
      const targets = getChatGPTAssistantRoots(el);
      const parts = targets
        .map((node) => {
          const skipSet = new Set();
          node
            .querySelectorAll(
              '[data-testid*="thought"], [class*="thinking"], [data-testid="generated-image-gallery"], [data-testid="generated-image-preview"]'
            )
            .forEach((n) => skipSet.add(n));
          const md = normalizeMarkdownText(domToMarkdown(node, skipSet));
          if (md) return md;
          // Do not fall back to raw innerText on pure image-gallery/button blocks (avoids leaking "编辑").
          if (node.querySelector('[data-testid="generated-image-gallery"], [data-testid="generated-image-preview"]')) {
            return "";
          }
          const clone = node.cloneNode(true);
          clone.querySelectorAll("button, [role='button']").forEach((b) => b.remove());
          return (clone.innerText || "").trim();
        })
        .filter(Boolean);
      return parts.join("\n\n").trim();
    }
    const c = el.querySelector("message-content") || el;
    const cards = findCanvasCards(el);
    const skipSet = buildSkipSetForResponse(el, cards);
    const md = normalizeMarkdownText(domToMarkdown(c, skipSet));
    if (md) return md;
    return (c.innerText || "").trim();
  }

  function utf8ToBase64(str) {
    const bytes = new TextEncoder().encode(str);
    return arrayBufferToBase64(bytes.buffer);
  }

  function guessCanvasFilename(el, cardInfo, idx) {
    // 1) Look for explicit backticked / inline <code> filenames outside the Canvas body.
    const msgRoot = el.querySelector("message-content") || el;
    const candidates = [];
    msgRoot.querySelectorAll("code").forEach((cd) => {
      if (cardInfo.card && cardInfo.card.contains(cd)) return;
      const t = (cd.textContent || "").trim();
      if (CANVAS_FILE_EXT_RE.test(t) && !/\s/.test(t) && t.length <= 100) {
        candidates.push(t);
      }
    });
    if (candidates[idx]) return candidates[idx];
    if (candidates.length === 1) return candidates[0];

    // 2) Scan plain response text for explicit filename mentions.
    const whole = msgRoot.innerText || "";
    const m = whole.match(MENTIONED_FILE_RE);
    if (m && m[idx]) return m[idx];
    if (m && m.length === 1) return m[0];

    // 3) Fallback to Canvas header title + .md (or detected code language ext).
    const safeTitle = (cardInfo.title || `gemini_canvas_${idx + 1}`).replace(/[\\/:*?"<>|]+/g, "_").trim();
    if (CANVAS_FILE_EXT_RE.test(safeTitle)) return safeTitle;
    const pre = cardInfo.bodyEl && cardInfo.bodyEl.querySelector("pre");
    const lang = pre ? detectCodeLang(pre) : "";
    const langExt = { python: "py", py: "py", javascript: "js", js: "js", typescript: "ts", ts: "ts", json: "json", csv: "csv", yaml: "yaml", yml: "yml", xml: "xml", html: "html", go: "go", bash: "sh", sh: "sh", sql: "sql", css: "css" }[lang];
    return `${safeTitle || "gemini_canvas"}.${langExt || "md"}`;
  }

  function extractCanvasAttachments(el) {
    if (IS_CHATGPT) return [];
    const cards = findCanvasCards(el);
    if (!cards.length) return [];
    const skipSet = buildSkipSetForResponse(el, cards);
    const files = [];
    const seenData = new Set();
    cards.forEach((info, idx) => {
      const name = guessCanvasFilename(el, info, idx);
      const ext = (name.split(".").pop() || "md").toLowerCase();
      let content = "";
      const isRawCodeExt = ["json", "csv", "yaml", "yml", "xml", "py", "go", "js", "ts", "html", "htm", "sh", "bat", "sql", "css"].includes(ext);
      if (isRawCodeExt) {
        const pre = info.bodyEl.querySelector("pre code, pre");
        if (pre) {
          content = (pre.textContent || "").replace(/^\n+|\n+$/g, "") + "\n";
        }
      }
      if (!content) {
        content = normalizeMarkdownText(domToMarkdown(info.bodyEl, skipSet));
        if (content) content += "\n";
      }
      if (content.trim()) {
        const b64 = utf8ToBase64(content);
        if (seenData.has(b64)) return;
        seenData.add(b64);
        files.push({
          name,
          data_b64: b64,
        });
      }
    });
    return files;
  }

  function responseLinks(el) {
    const out = new Set();
    const scopeRoots = IS_CHATGPT ? getChatGPTAssistantRoots(el) : [el];
    const walk = (root) => {
      if (!root) return;
      root.querySelectorAll("img").forEach((im) => {
        const src = im.currentSrc || im.src || "";
        if (!src || /sparkle|avatar|favicon|gstatic\.com\/lamda|oaistatic\.com\/assets/i.test(src)) return;
        const w = im.naturalWidth || im.width || 0;
        const inGen = Boolean(
          im.closest('generated-image, single-image, image-generation, .generated-image, [data-testid="generated-image-gallery"], [data-testid="generated-image-preview"]')
        );
        if (inGen || w >= 64) {
          out.add(src);
        }
      });
      root.querySelectorAll("a[href]").forEach((a) => {
        if (/googleusercontent|googleapis|ggpht|google\.com|oaiusercontent\.com|chatgpt\.com\/backend-api/i.test(a.href)) {
          out.add(a.href);
        }
      });
      root.querySelectorAll("*").forEach((node) => {
        if (node.shadowRoot) walk(node.shadowRoot);
      });
    };
    scopeRoots.forEach(walk);
    return [...out];
  }

  const DOWNLOAD_EXT_RE = /\.(md|txt|pdf|docx?|xlsx?|csv|json|ya?ml|xml|py|go|js|ts|html?|sh|bat|zip|tar\.gz|tgz|png|jpe?g|webp|gif|svg)(?:$|[?#])/i;

  function filenameFromUrlOrText(href, text, fallbackName) {
    const cleanText = (text || "").trim().split(/\r?\n/)[0].trim();
    if (cleanText && /\.[a-z0-9]{1,8}$/i.test(cleanText) && cleanText.length <= 120 && !cleanText.includes(" ")) {
      return cleanText;
    }
    try {
      const u = new URL(href, location.href);
      const qn = u.searchParams.get("filename") || u.searchParams.get("name") || "";
      if (qn && /\.[a-z0-9]{1,8}$/i.test(qn)) return qn;
      const seg = decodeURIComponent((u.pathname.split("/").pop() || "").trim());
      if (seg && /\.[a-z0-9]{1,8}$/i.test(seg)) return seg;
    } catch (_) {}
    return fallbackName || "";
  }

  function responseImageInfos(el) {
    const list = [];
    const seen = new Set();
    const fileCandidates = [];
    const seenFiles = new Set();
    let hasLoadingImg = false;
    const scopeRoots = IS_CHATGPT ? getChatGPTAssistantRoots(el) : [el];
    const walk = (root) => {
      if (!root) return;
      root.querySelectorAll("img").forEach((im) => {
        const src = im.currentSrc || im.src || "";
        if (/sparkle|avatar|favicon|gstatic\.com\/lamda|oaistatic\.com\/assets/i.test(src)) return;
        const inGen = Boolean(
          im.closest('generated-image, single-image, image-generation, .generated-image, [data-testid="generated-image-gallery"], [data-testid="generated-image-preview"]')
        );
        if (IS_CHATGPT && inGen && im.loading === "lazy") {
          try { im.loading = "eager"; } catch (_) {}
        }
        const isInlineSrc = /^(blob:|data:)/i.test(src);
        const w = im.naturalWidth || im.width || 0;
        if (inGen && (!src || (!isInlineSrc && (!im.complete || im.naturalWidth === 0)))) {
          hasLoadingImg = true;
          return;
        }
        if (src && (inGen || w >= 64) && !seen.has(src)) {
          seen.add(src);
          list.push(src);
        }
      });
      root.querySelectorAll("a[href]").forEach((a) => {
        const href = a.href || "";
        if (!href || seenFiles.has(href)) return;
        // Skip web search grounding / citation links unless explicitly marked downloadable.
        const isCitation = Boolean(a.closest("sources-list, source-card, .citation, .grounding-attributions"));
        const hasDownloadAttr = a.hasAttribute("download");
        const isLocalBlobOrData = href.startsWith("blob:") || href.startsWith("data:");
        const dlName = (a.getAttribute("download") || "").trim();
        const linkText = (a.innerText || a.getAttribute("aria-label") || "").trim();
        const isAllowedHost = IS_CHATGPT
          ? /oaiusercontent\.com|chatgpt\.com\/backend-api|chat\.openai\.com\/backend-api/i.test(href)
          : /googleusercontent\.com|googleapis\.com|ggpht\.com|gemini\.google\.com/i.test(href);
        const hasExtHint = DOWNLOAD_EXT_RE.test(href) || DOWNLOAD_EXT_RE.test(linkText) || DOWNLOAD_EXT_RE.test(dlName);
        if (hasDownloadAttr || isLocalBlobOrData || (!isCitation && isAllowedHost && (hasExtHint || /estuary|download|files\.oaiusercontent/i.test(href)))) {
          seenFiles.add(href);
          fileCandidates.push({
            url: href,
            name: dlName || filenameFromUrlOrText(href, linkText, ""),
            explicitDownload: hasDownloadAttr || isLocalBlobOrData || /files\.oaiusercontent|\/download/i.test(href),
          });
        }
      });
      root.querySelectorAll("*").forEach((node) => {
        if (node.shadowRoot) walk(node.shadowRoot);
      });
    };
    scopeRoots.forEach(walk);
    const hasReadyImg = (container) =>
      [...container.querySelectorAll("img")].some((im) => {
        const src = im.currentSrc || im.src || "";
        if (!src || /sparkle|avatar|favicon|gstatic\.com\/lamda|oaistatic\.com\/assets/i.test(src)) {
          return false;
        }
        if (/^(blob:|data:)/i.test(src)) return true;
        return Boolean(im.complete && im.naturalWidth > 0);
      });
    // Check EVERY image slot/gallery independently (not just when list.length === 0),
    // so multi-image replies wait until all slots finish rendering.
    for (const root of scopeRoots) {
      if (!root) continue;
      root
        .querySelectorAll(
          'generated-image, single-image, image-generation, .generated-image, [data-testid="generated-image-preview"], [data-testid="generated-image-gallery"]'
        )
        .forEach((slot) => {
          if (!hasReadyImg(slot)) {
            hasLoadingImg = true;
          }
          if (
            IS_CHATGPT &&
            slot.querySelector(
              '[aria-busy="true"], [role="progressbar"], .animate-pulse, .animate-spin, [class*="shimmer"], [class*="skeleton"]'
            )
          ) {
            hasLoadingImg = true;
          }
        });
      if (IS_CHATGPT && root.querySelector('[aria-busy="true"]')) {
        hasLoadingImg = true;
      }
    }
    return { urls: list, fileCandidates, hasLoadingImg };
  }

  function arrayBufferToBase64(buf) {
    const bytes = new Uint8Array(buf);
    let bin = "";
    const chunk = 0x8000;
    for (let i = 0; i < bytes.length; i += chunk) {
      bin += String.fromCharCode(...bytes.subarray(i, i + chunk));
    }
    return btoa(bin);
  }

  function extFromMime(mime) {
    if (!mime) return "png";
    if (mime.includes("jpeg") || mime.includes("jpg")) return "jpg";
    if (mime.includes("webp")) return "webp";
    if (mime.includes("gif")) return "gif";
    if (mime.includes("pdf")) return "pdf";
    if (mime.includes("json")) return "json";
    if (mime.includes("csv")) return "csv";
    if (mime.includes("markdown")) return "md";
    if (mime.includes("zip")) return "zip";
    if (mime.includes("wordprocessingml")) return "docx";
    if (mime.includes("spreadsheetml")) return "xlsx";
    if (mime.includes("xml")) return "xml";
    if (mime.includes("yaml")) return "yaml";
    if (mime.includes("plain")) return "txt";
    return "png";
  }

  function extractNameFromJslog(scope) {
    if (!scope) return "";
    const targets = [];
    if (scope.getAttribute && scope.getAttribute("jslog")) targets.push(scope);
    if (scope.querySelectorAll) {
      scope.querySelectorAll("[jslog*='BardVeMetadataKey']").forEach((n) => targets.push(n));
    }
    for (const node of targets) {
      const raw = node.getAttribute("jslog") || "";
      const m = raw.match(/BardVeMetadataKey:([A-Za-z0-9+/=_-]+)/);
      if (!m) continue;
      try {
        const b64 = m[1].replace(/-/g, "+").replace(/_/g, "/");
        const decoded = atob(b64);
        const matches = decoded.match(/"([^"]+)"/g) || [];
        for (const q of matches) {
          const val = q.slice(1, -1).replace(/^c_[0-9a-f]+_/i, "").trim();
          if (CANVAS_FILE_EXT_RE.test(val) && !/\s/.test(val) && val.length <= 120) {
            return val;
          }
        }
      } catch (_) {}
    }
    return "";
  }

  function extractGeneratedFileName(scope, msgRoot, allowStemFallback = false) {
    if (!scope) return "";
    const titleEl = scope.querySelector(".title[title], .file-name-lr[title], [title*='.']");
    let fname = (titleEl?.getAttribute("title") || "").trim();
    if (fname && CANVAS_FILE_EXT_RE.test(fname)) return fname;
    const rawTitle = (titleEl?.innerText || scope.querySelector(".title, .file-name-lr")?.innerText || "").trim();
    const typeText = (scope.querySelector(".file-type-lr")?.innerText || "").trim().toLowerCase();
    const iconAlt = (scope.querySelector("img.file-icon, img.file-icon-lr")?.getAttribute("alt") || "").toLowerCase();
    const extMatch = `${typeText} ${iconAlt}`.match(/\b(xlsx|xls|csv|json|pdf|docx|doc|pptx|ppt|md|txt|zip|rtf|py|go|js|html|yaml|yml|xml)\b/);
    if (rawTitle && extMatch) {
      return `${rawTitle}.${extMatch[1]}`;
    }
    const jslogName = extractNameFromJslog(scope);
    if (jslogName) return jslogName;
    if (msgRoot) {
      const mentioned = (msgRoot.innerText || "").match(MENTIONED_FILE_RE) || [];
      if (mentioned.length === 1) return mentioned[0].trim();
    }
    if (fname) return fname;
    if (allowStemFallback) {
      return rawTitle || "generated_file";
    }
    return "";
  }

  function findDownloadableFileChips(el, skipNamesSet) {
    const chips = [];
    const seen = new Set(skipNamesSet || []);
    const ACTION_SKIP_RE = /^(答得好|答得不好|重做|复制|复制消息|复制代码|朗读|分享|反馈|更多|更多操作|导出|编辑|Good response|Bad response|Regenerate|Copy|Copy code|Listen|Read aloud|Share|More|Export|Edit)/i;
    const rootScopes = IS_CHATGPT ? getChatGPTAssistantRoots(el) : [el];

    // Pass 1 (ChatGPT): Scan ALL assistant response blocks (and turn scope) for [class*="resource-row"]
    // BEFORE scanning generic links/buttons in earlier prose blocks. Otherwise an inline preview link
    // like "bridge_excel_test.xlsx" in body #1 claims `seen` first and skips body #2's real "Download file" button!
    if (IS_CHATGPT) {
      const RESOURCE_FILE_RE = /[A-Za-z0-9_\-\u4e00-\u9fa5][A-Za-z0-9_.\-\u4e00-\u9fa5]{0,140}\.(?:png|jpe?g|webp|gif|svg|bmp|md|txt|pdf|json|csv|xlsx?|docx?|pptx?|zip|tar|gz|7z|rar|rtf|ya?ml|xml|py|go|js|ts|html?|sh|bat|sql|css|mp3|mp4|wav)\b/gi;
      const scannedRows = new Set();
      const scanResourceRows = (scope) => {
        if (!scope) return;
        scope.querySelectorAll('[class*="resource-row"]').forEach((row) => {
          if (scannedRows.has(row)) return;
          if (row.closest('[data-conversation-role="user"], [data-message-author-role="user"]')) return;
          scannedRows.add(row);
          const dlBtn = row.querySelector('button[aria-label*="下载"], button[aria-label*="Download" i], a[download]');
          if (!dlBtn) return;
          const previewBtn = row.querySelector('button[aria-label*="预览"], button[aria-label*="preview" i]');
          const rawHint = `${previewBtn?.getAttribute("aria-label") || ""} ${row.innerText || ""}`;
          // Separate glued UI badges like "foo.xlsxExcel", "bar.pngImage", "baz.pdf文档" so \b matches cleanly.
          const hintText = rawHint
            .replace(
              /\.(png|jpe?g|webp|gif|svg|bmp|pdf|csv|xlsx?|docx?|pptx?|zip|tar|gz|7z|rar|json|txt|md|rtf|ya?ml|xml|py|go|js|ts|html?|sh|bat|sql|css|mp3|mp4|wav)(?=[A-Z\u4e00-\u9fa5])/g,
              ".$1 "
            )
            .replace(
              /\.(PNG|JPE?G|WEBP|GIF|SVG|BMP|PDF|CSV|XLSX?|DOCX?|PPTX?|ZIP|JSON|TXT|MD)(?=[A-Z][a-z]|\u4e00-\u9fa5)/g,
              ".$1 "
            );
          const m = hintText.match(RESOURCE_FILE_RE);
          const fname = m && m[0] ? m[0].trim() : "";
          if (!fname) return;
          const key = fname.toLowerCase();
          if (seen.has(key)) return;
          seen.add(key);
          const msgHolder = row.closest("[data-response-body], [data-dil-message-id], [data-chatgpt-selection-message-id]");
          const msgId =
            (msgHolder?.getAttribute("data-response-body") || "").trim() ||
            (msgHolder?.getAttribute("data-dil-message-id") || "").trim() ||
            (msgHolder?.getAttribute("data-chatgpt-selection-message-id") || "").trim();
          const convHolder = row.closest("[data-chatgpt-selection-conversation-id]");
          const convId =
            (convHolder?.getAttribute("data-chatgpt-selection-conversation-id") || "").trim() ||
            extractSessionId(location.href);
          chips.push({ name: fname, kind: "direct", clickEl: dlBtn, convId, msgId, isChatGPTResource: true });
        });
      };
      rootScopes.forEach(scanResourceRows);
      scanResourceRows(el);
    }

    const walk = (root) => {
      if (!root) return;

      // 1) Gemini Code Interpreter <generated-file> (either expanded senna-preview or compact chip-lr with "打开").
      root.querySelectorAll("generated-file").forEach((gf) => {
        const fname = extractGeneratedFileName(gf, el, true);
        if (!fname) return;
        const key = fname.toLowerCase();
        if (seen.has(key)) return;
        seen.add(key);
        const expanded = Boolean(gf.querySelector('generated-file-senna-preview gem-button[fonticonname="file_export"] button'));
        chips.push({ name: fname, kind: "generated-file", gf, expanded });
      });

      // 1b) Standalone <generated-file-senna-preview> without <generated-file> wrapper.
      root.querySelectorAll("generated-file-senna-preview").forEach((card) => {
        if (card.closest("generated-file")) return;
        const fname = extractGeneratedFileName(card, el, true);
        const exportBtn = card.querySelector('gem-button[fonticonname="file_export"] button, button[aria-haspopup="true"]');
        if (fname && exportBtn) {
          const key = fname.toLowerCase();
          if (!seen.has(key)) {
            seen.add(key);
            chips.push({ name: fname, kind: "senna", exportBtn, expanded: true });
          }
        }
      });

      // 1c) Inline web/PDF/Canvas preview card (<inline-preview> inside <immersive-entry-chip>).
      root.querySelectorAll("inline-preview").forEach((card) => {
        if (card.closest("generated-file, generated-file-senna-preview, immersive-editor, code-immersive-panel, deep-research-immersive-panel")) return;
        const exportBtn = card.querySelector('gem-button[fonticonname="file_export"] button, button[aria-haspopup="true"]');
        if (!exportBtn) return;
        const fname = extractGeneratedFileName(card, el, true);
        if (fname) {
          const key = fname.toLowerCase();
          if (!seen.has(key)) {
            seen.add(key);
            chips.push({ name: fname, kind: "senna", exportBtn, expanded: true });
          }
        }
      });

      // 2) Direct clickable file chips/buttons outside <generated-file>, code blocks & Canvas.
      root.querySelectorAll("button, [role='button'], a").forEach((node) => {
        if (node.closest('[class*="resource-row"], generated-file, generated-file-senna-preview, inline-preview, code-block, .code-block, sources-list, source-card, sources-carousel-inline, .citation, .grounding-attributions, immersive-editor, code-immersive-panel, deep-research-immersive-panel, artifact-card, immersive-entry-chip')) {
          return;
        }
        if (node.tagName === "A" && node.getAttribute("href")) {
          const href = node.href || "";
          if (/^(blob:|data:|https?:)/i.test(href) || node.hasAttribute("download")) return;
        }
        const aria = (node.getAttribute("aria-label") || node.getAttribute("title") || "").trim();
        const ownText = (node.innerText || node.textContent || "").trim();
        if (ACTION_SKIP_RE.test(aria) || ACTION_SKIP_RE.test(ownText)) return;
        if (IS_CHATGPT && /预览|preview/i.test(aria)) return;

        let candidateText = `${aria} ${ownText}`.trim();
        let fileMatches = candidateText.match(MENTIONED_FILE_RE) || [];
        let cardScope = node;

        if (fileMatches.length === 0 && /下载|Download/i.test(aria)) {
          let p = node.parentElement;
          for (let i = 0; i < 4 && p && p !== el; i++, p = p.parentElement) {
            const pt = (p.innerText || "").trim();
            if (pt.length > 0 && pt.length <= 160) {
              const m = pt.match(MENTIONED_FILE_RE);
              if (m && m.length === 1) {
                fileMatches = m;
                cardScope = p;
                candidateText = pt;
                break;
              }
            }
          }
        }

        if (fileMatches.length !== 1 || candidateText.length > 160) return;
        const fname = fileMatches[0].trim();
        const key = fname.toLowerCase();
        if (seen.has(key)) return;
        seen.add(key);

        const innerDl = cardScope.querySelector("button[aria-label*='下载'], button[aria-label*='Download'], a[download]");
        chips.push({ name: fname, kind: "direct", clickEl: innerDl || node });
      });

      // 3) ChatGPT 2026 inline Pressable file links (e.g. non-previewable .zip / .tar / .bin links rendered as
      // <span class="Box-... Pressable-..."> without a bottom resource-row). Pass 1 already recorded any
      // previewable files that have a resource-row Download button, so those are skipped via `seen`.
      if (IS_CHATGPT) {
        const INLINE_FILE_RE = /[A-Za-z0-9_\-\u4e00-\u9fa5][A-Za-z0-9_.\-\u4e00-\u9fa5]{0,140}\.(?:zip|tar|gz|tgz|7z|rar|png|jpe?g|webp|gif|svg|bmp|md|txt|pdf|json|csv|xlsx?|docx?|pptx?|rtf|ya?ml|xml|py|go|js|ts|html?|sh|bat|sql|css|mp3|mp4|wav|bin)\b/gi;
        root.querySelectorAll('[class*="Pressable-"]').forEach((node) => {
          if (node.querySelector('[class*="Pressable-"]')) return;
          if (node.closest('[class*="resource-row"], pre, code, .code-block, sources-list, source-card, .citation, [data-conversation-role="user"], [data-message-author-role="user"]')) {
            return;
          }
          const aria = (node.getAttribute("aria-label") || "").trim();
          const txt = (node.innerText || node.textContent || "").trim();
          const combined = `${aria} ${txt}`.trim();
          if (!combined || combined.length > 220) return;
          const matches = (aria.match(INLINE_FILE_RE) || txt.match(INLINE_FILE_RE) || []);
          if (matches.length !== 1) return;
          const fname = matches[0].trim();
          const key = fname.toLowerCase();
          if (seen.has(key)) return;
          seen.add(key);
          const msgHolder = node.closest("[data-response-body], [data-dil-message-id], [data-chatgpt-selection-message-id]");
          const msgId =
            (msgHolder?.getAttribute("data-response-body") || "").trim() ||
            (msgHolder?.getAttribute("data-dil-message-id") || "").trim() ||
            (msgHolder?.getAttribute("data-chatgpt-selection-message-id") || "").trim();
          const convHolder = node.closest("[data-chatgpt-selection-conversation-id]");
          const convId =
            (convHolder?.getAttribute("data-chatgpt-selection-conversation-id") || "").trim() ||
            extractSessionId(location.href);
          chips.push({ name: fname, kind: "chatgpt-pressable", clickEl: node, convId, msgId });
        });
      }

      root.querySelectorAll("*").forEach((n) => {
        if (n.shadowRoot) walk(n.shadowRoot);
      });
    };
    rootScopes.forEach(walk);
    // Process already-expanded previews before compact chips that require clicking "打开".
    chips.sort((a, b) => (b.expanded ? 1 : 0) - (a.expanded ? 1 : 0));
    return chips;
  }

  function createPageDownloadCollector() {
    const queue = [];
    let waiter = null;
    function onMsg(ev) {
      if (ev.source !== window || !ev.data || !ev.data.__webaiDownload) return;
      if (waiter) {
        const w = waiter;
        waiter = null;
        w(ev.data);
      } else {
        queue.push(ev.data);
      }
    }
    window.addEventListener("message", onMsg);
    return {
      peek() {
        return queue.length ? queue[0] : null;
      },
      waitNext(timeoutMs = 7000) {
        if (queue.length) return Promise.resolve(queue.shift());
        return new Promise((resolve) => {
          const timer = setTimeout(() => {
            if (waiter === finish) waiter = null;
            resolve(null);
          }, timeoutMs);
          function finish(val) {
            clearTimeout(timer);
            resolve(val);
          }
          waiter = finish;
        });
      },
      dispose() {
        if (waiter) {
          const w = waiter;
          waiter = null;
          w(null);
        }
        window.removeEventListener("message", onMsg);
      },
    };
  }

  function isVisibleControl(el) {
    if (!el || !el.isConnected) return false;
    try {
      const cs = getComputedStyle(el);
      if (cs.display === "none" || cs.visibility === "hidden" || cs.pointerEvents === "none") return false;
      const r = el.getBoundingClientRect();
      if (r.width <= 0 || r.height <= 0) return false;
    } catch (_) {}
    if (el.disabled || el.getAttribute("aria-disabled") === "true") return false;
    return true;
  }

  function triggerClick(el) {
    if (!el) return;
    if (
      el.tagName === "DIV" ||
      el.tagName === "SPAN" ||
      el.classList?.contains("goog-inline-block") ||
      el.getAttribute?.("role") === "button" ||
      el.getAttribute?.("role") === "link"
    ) {
      try { el.scrollIntoView({ block: "center", inline: "nearest" }); } catch (_) {}
      const r = el.getBoundingClientRect();
      const cx = Math.round(r.left + Math.max(1, r.width) / 2);
      const cy = Math.round(r.top + Math.max(1, r.height) / 2);
      const base = {
        bubbles: true,
        cancelable: true,
        composed: true,
        view: window,
        clientX: cx,
        clientY: cy,
        button: 0,
      };
      const ptrDown = { ...base, pointerId: 1, pointerType: "mouse", isPrimary: true, buttons: 1 };
      const ptrUp = { ...base, pointerId: 1, pointerType: "mouse", isPrimary: true, buttons: 0 };
      const mouseDown = { ...base, buttons: 1, detail: 1 };
      const mouseUp = { ...base, buttons: 0, detail: 1 };
      try { el.dispatchEvent(new PointerEvent("pointerover", ptrUp)); } catch (_) {}
      try { el.dispatchEvent(new PointerEvent("pointerenter", { ...ptrUp, bubbles: false })); } catch (_) {}
      try { el.dispatchEvent(new PointerEvent("pointerdown", ptrDown)); } catch (_) {}
      try { el.dispatchEvent(new MouseEvent("mousedown", mouseDown)); } catch (_) {}
      try { el.dispatchEvent(new PointerEvent("pointerup", ptrUp)); } catch (_) {}
      try { el.dispatchEvent(new MouseEvent("mouseup", mouseUp)); } catch (_) {}
      try { el.dispatchEvent(new MouseEvent("click", mouseUp)); } catch (_) {}
      return;
    }
    el.click();
  }

  function getChatGPTViewerCloseBtn() {
    if (!IS_CHATGPT) return null;
    const btns = document.querySelectorAll(
      'header[data-testid="viewer-header"] button[aria-label*="Close" i], header[data-testid="viewer-header"] button[aria-label*="关闭"]'
    );
    for (const b of btns) {
      if (isVisibleControl(b)) return b;
    }
    return null;
  }

  function getChatGPTViewerDownloadBtn() {
    if (!IS_CHATGPT) return null;
    const btns = document.querySelectorAll(
      'header[data-testid="viewer-header"] button[aria-label*="Download" i], header[data-testid="viewer-header"] button[aria-label*="下载"]'
    );
    for (const b of btns) {
      if (isVisibleControl(b)) return b;
    }
    return null;
  }

  function closeChatGPTViewer() {
    const btn = getChatGPTViewerCloseBtn();
    if (!btn) return false;
    try { btn.click(); } catch (_) {}
    return true;
  }

  function countOpenOverlays() {
    let n = 0;
    document
      .querySelectorAll(
        ".drive-viewer, .cdk-overlay-container [role='dialog'], [role='dialog'], [class*='file-preview'], [class*='preview-modal'], header[data-testid='viewer-header']"
      )
      .forEach((el) => {
        if (el.closest("#wb-footer-status-host")) return;
        if (!isVisibleControl(el)) return;
        try {
          const r = el.getBoundingClientRect();
          if (r.width >= 120 && r.height >= 30) n++;
        } catch (_) {}
      });
    return n;
  }

  function isChatGPTModalOpen() {
    if (!IS_CHATGPT) return false;
    const vw = window.innerWidth || 1200;
    const vh = window.innerHeight || 800;
    for (const dlg of document.querySelectorAll("[role='dialog']")) {
      if (dlg.closest("#wb-footer-status-host")) continue;
      if (!isVisibleControl(dlg)) continue;
      try {
        const r = dlg.getBoundingClientRect();
        if (r.width >= vw * 0.35 && r.height >= vh * 0.35) {
          return true;
        }
      } catch (_) {}
    }
    return false;
  }

  function closeActiveOverlays() {
    // 1) Google Drive Viewer (<div class="drive-viewer" role="dialog">).
    document.querySelectorAll(".drive-viewer").forEach((dv) => {
      if (!isVisibleControl(dv)) return;
      const btns = dv.querySelectorAll(".drive-viewer-close-button, [role='button'][aria-label='关闭'], [role='button'][aria-label='Close'], [role='button'][data-tooltip='关闭'], [role='button'][data-tooltip='Close']");
      for (const b of btns) {
        const lbl = (b.getAttribute("aria-label") || b.getAttribute("data-tooltip") || "").trim();
        if (!/^(关闭|Close)$/i.test(lbl)) continue;
        if (!isVisibleControl(b)) continue;
        try { triggerClick(b); } catch (_) {}
      }
    });
    // 2) ChatGPT file viewer panel (header[data-testid="viewer-header"] -> "Close viewer").
    closeChatGPTViewer();
    // 3) Angular CDK / standard dialogs & ChatGPT file preview modals/drawers.
    const closeBtns = document.querySelectorAll(
      ".cdk-overlay-container button[aria-label*='关闭'], .cdk-overlay-container button[aria-label*='Close' i], " +
      "[role='dialog'] button[aria-label*='关闭'], [role='dialog'] button[aria-label*='Close' i], " +
      "[role='dialog'] button[data-testid*='close' i], " +
      "[class*='file-preview'] button[aria-label*='关闭'], [class*='file-preview'] button[aria-label*='Close' i], " +
      ".cdk-overlay-container gem-icon-button[fonticonname='close'] button, [role='dialog'] gem-icon-button[fonticonname='close'] button"
    );
    closeBtns.forEach((btn) => {
      const lbl = `${btn.getAttribute("aria-label") || ""} ${btn.getAttribute("title") || ""}`;
      if (/sidebar|侧边栏/i.test(lbl)) return;
      if (!isVisibleControl(btn)) return;
      try { btn.click(); } catch (_) {}
    });
    document.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", code: "Escape", keyCode: 27, bubbles: true, cancelable: true }));
  }

  function findOverlayDownloadControl() {
    const roots = [...document.querySelectorAll(".drive-viewer, .cdk-overlay-container, [role='dialog'], [class*='pdf-viewer'], [class*='file-preview']")];
    for (const r of roots) {
      if (r.closest("model-response")) continue;
      if (!isVisibleControl(r)) continue;
      const exportBtn = r.querySelector('gem-button[fonticonname="file_export"] button, button[aria-haspopup="true"][aria-label*="导出"], button[aria-haspopup="true"][aria-label*="Export"]');
      if (exportBtn && isVisibleControl(exportBtn)) return { type: "senna", btn: exportBtn };
      const candidates = r.querySelectorAll(
        "a[download], button[aria-label*='下载'], button[aria-label*='Download'], a[aria-label*='下载'], a[aria-label*='Download'], " +
        "[role='button'][aria-label='下载'], [role='button'][aria-label='Download'], " +
        "[role='button'][data-tooltip='下载'], [role='button'][data-tooltip='Download'], " +
        "[role='button'][aria-label*='下载'], [role='button'][aria-label*='Download'], " +
        "gem-button[fonticonname='download'] button, gem-button[fonticonname='file_download'] button, " +
        "gem-icon-button[fonticonname='download'] button, gem-icon-button[fonticonname='file_download'] button, " +
        "gem-icon-button[fonticonname='save_alt'] button"
      );
      for (const btn of candidates) {
        if (isVisibleControl(btn)) {
          return { type: "direct", btn, isDriveViewer: r.classList.contains("drive-viewer") };
        }
      }
    }
    return null;
  }

  function findOverlayBinaryUrl() {
    const roots = [...document.querySelectorAll(".cdk-overlay-container, [role='dialog'], [class*='pdf-viewer'], [class*='file-preview']")];
    for (const r of roots) {
      if (r.closest("model-response")) continue;
      for (const el of r.querySelectorAll("embed[src], object[data], iframe[src]")) {
        const u = (el.getAttribute("src") || el.getAttribute("data") || "").trim();
        if (!u || /gemini-code-immersive\/shim\.html/i.test(u)) continue;
        if (/^(blob:|data:|https?:\/\/)/i.test(u)) return u;
      }
    }
    return "";
  }

  async function findSennaDownloadMenuItem(exportBtn) {
    const deadline = Date.now() + 1500;
    while (Date.now() < deadline) {
      const menuId = exportBtn.getAttribute("aria-controls");
      const menu = (menuId && document.getElementById(menuId)) || document.querySelector(".cdk-overlay-container [role='menu']");
      if (menu) {
        const items = [...menu.querySelectorAll("button, a, [role='menuitem']")];
        const dl = items.find((it) => /^(下载|Download)/i.test((it.innerText || it.getAttribute("aria-label") || "").trim()));
        if (dl) return { menu, dl };
      }
      await sleep(60);
    }
    return null;
  }

  function findSennaExportBtnFor(gf, expectedName) {
    if (gf) {
      const localBtn = gf.querySelector('generated-file-senna-preview gem-button[fonticonname="file_export"] button, generated-file-senna-preview button[aria-haspopup="true"]');
      if (localBtn) return localBtn;
    }
    const want = (expectedName || "").trim().toLowerCase();
    for (const preview of document.querySelectorAll("generated-file-senna-preview")) {
      const pname = extractGeneratedFileName(preview).toLowerCase();
      if (want && pname === want) {
        const btn = preview.querySelector('gem-button[fonticonname="file_export"] button, button[aria-haspopup="true"]');
        if (btn) return btn;
      }
    }
    return null;
  }

  function pageHookRpc(payload, timeoutMs = 8000) {
    return new Promise((resolve) => {
      const reqId = `rpc-${Date.now()}-${Math.random().toString(36).slice(2, 8)}`;
      const timer = setTimeout(() => {
        window.removeEventListener("message", onResp);
        resolve(null);
      }, timeoutMs);
      function onResp(ev) {
        if (ev.source !== window || !ev.data || !ev.data.__webaiPageRpcResp || ev.data.reqId !== reqId) return;
        clearTimeout(timer);
        window.removeEventListener("message", onResp);
        resolve(ev.data);
      }
      window.addEventListener("message", onResp);
      window.postMessage({ ...payload, reqId }, "*");
    });
  }

  function collectChatGPTTurnMeta(el) {
    const convHolder = el?.querySelector?.("[data-chatgpt-selection-conversation-id]");
    const convId =
      (convHolder?.getAttribute("data-chatgpt-selection-conversation-id") || "").trim() ||
      extractSessionId(location.href);
    const idSet = new Set();
    if (el) {
      el.querySelectorAll("[data-response-body], [data-dil-message-id], [data-chatgpt-selection-message-id]").forEach((n) => {
        if (n.closest('[data-conversation-role="user"], [data-message-author-role="user"]')) return;
        for (const attr of ["data-response-body", "data-dil-message-id", "data-chatgpt-selection-message-id"]) {
          const v = (n.getAttribute(attr) || "").trim();
          if (v && v.length >= 8) idSet.add(v);
        }
      });
    }
    return { convId, msgIds: [...idSet] };
  }

  async function resolveChatGPTSandboxAttachments(el, chips, knownNames) {
    const resolvedRemote = [];
    const resolvedNames = new Set();
    if (!IS_CHATGPT || !el) return { resolvedRemote, resolvedNames };
    const hasPressableLinks = Boolean(
      el.querySelector('[class*="Pressable-"][role="link"], [class*="resource-row"]')
    );
    if (!hasPressableLinks && (!chips || chips.length === 0)) {
      return { resolvedRemote, resolvedNames };
    }
    const { convId, msgIds } = collectChatGPTTurnMeta(el);
    if (!convId || !msgIds.length) return { resolvedRemote, resolvedNames };

    // 1) Ask page_hook.js to discover ALL sandbox:/mnt/data/... paths in this turn's conversation mapping
    //    (covers custom-text Pressable links like "ZIP 压缩包" and late-mounting resource-rows like PDF/DOCX).
    const candidates = [];
    const seenPathOrName = new Set();
    const disc = await pageHookRpc({
      __webaiDiscoverChatGPTSandboxFiles: true,
      convId,
      msgIds,
    }, 6000);
    if (!disc) {
      // page_hook.js did not answer RPC (e.g. tab not refreshed after reload); fall back immediately.
      return { resolvedRemote, resolvedNames };
    }
    if (Array.isArray(disc.files)) {
      for (const f of disc.files) {
        const key = (f.name || "").toLowerCase();
        if (!key || seenPathOrName.has(key) || (knownNames && knownNames.has(key))) continue;
        seenPathOrName.add(key);
        candidates.push({ sandboxPath: f.sandboxPath, name: f.name, msgId: f.msgId || msgIds[0] });
      }
    }
    // Also include any DOM-detected chips not yet in candidates.
    for (const c of chips || []) {
      const key = (c.name || "").toLowerCase();
      if (!key || seenPathOrName.has(key) || (knownNames && knownNames.has(key))) continue;
      if (!c.isChatGPTResource && c.kind !== "chatgpt-pressable") continue;
      seenPathOrName.add(key);
      candidates.push({ sandboxPath: `/mnt/data/${c.name}`, name: c.name, msgId: c.msgId || msgIds[0] });
    }

    // 2) Resolve signed download URLs directly via ChatGPT's same-origin /interpreter/download API
    //    (avoids opening Excel/PDF preview panes, detached buttons, and multi-file download races).
    for (const cand of candidates) {
      const resp = await pageHookRpc({
        __webaiResolveChatGPTSandboxUrl: true,
        convId,
        msgId: cand.msgId,
        sandboxPath: cand.sandboxPath,
        filename: cand.name,
      }, 12000);
      const hit = resp?.hit;
      if (hit && hit.url) {
        const outName = (hit.name || cand.name || "").trim();
        resolvedRemote.push({ url: hit.url, name: outName, explicitDownload: true });
        resolvedNames.add(cand.name.toLowerCase());
        if (outName) resolvedNames.add(outName.toLowerCase());
      }
    }
    return { resolvedRemote, resolvedNames };
  }

  async function captureClickDownloads(chips) {
    const capturedInline = [];
    const capturedRemote = [];
    for (const chip of chips) {
      const collector = createPageDownloadCollector();
      let openedOverlay = false;
      try {
        window.postMessage({ __webaiSetCapture: true, active: true, expectedName: chip.name || "" }, "*");
        await chrome.runtime.sendMessage({ type: "arm_download_capture", active: true, expectedName: chip.name }).catch(() => {});
        await sleep(40);

        let earlyHit = null;
        let targetClick = chip.clickEl;
        if (chip.kind === "generated-file" && chip.gf) {
          let exportBtn = findSennaExportBtnFor(chip.gf, chip.name);
          const inlineDl = !exportBtn && chip.gf.querySelector(
            "a[download], button[aria-label*='下载'], button[aria-label*='Download'], " +
            "gem-button[fonticonname*='download'] button, gem-icon-button[fonticonname*='download'] button"
          );
          let overlayCtrl = null;
          if (!exportBtn && inlineDl) {
            targetClick = inlineDl;
          } else if (!exportBtn) {
            const openBtn = chip.gf.querySelector("gem-button.open-button button, button, .chip-lr");
            if (openBtn) {
              openedOverlay = true;
              openBtn.click();
              const openDeadline = Date.now() + 4500;
              while (Date.now() < openDeadline && !exportBtn && !overlayCtrl && !collector.peek()) {
                await sleep(80);
                exportBtn = findSennaExportBtnFor(chip.gf, chip.name);
                if (!exportBtn) overlayCtrl = findOverlayDownloadControl();
              }
            }
          }
          if (collector.peek()) {
            const v = await collector.waitNext(100);
            if (v) earlyHit = { src: "page", ...v };
          } else if (exportBtn) {
            exportBtn.click();
            const found = await findSennaDownloadMenuItem(exportBtn);
            if (!found || !found.dl) {
              if (openedOverlay) closeActiveOverlays();
              continue;
            }
            targetClick = found.dl;
          } else if (overlayCtrl) {
            if (overlayCtrl.type === "senna") {
              overlayCtrl.btn.click();
              const found = await findSennaDownloadMenuItem(overlayCtrl.btn);
              if (!found || !found.dl) {
                if (openedOverlay) closeActiveOverlays();
                continue;
              }
              targetClick = found.dl;
            } else {
              if (overlayCtrl.isDriveViewer) await sleep(250);
              targetClick = overlayCtrl.btn;
            }
          } else if (!targetClick) {
            const embedUrl = findOverlayBinaryUrl();
            if (embedUrl) {
              earlyHit = { src: "overlay", url: embedUrl, name: chip.name };
            } else {
              if (openedOverlay) closeActiveOverlays();
              continue;
            }
          }
        } else if (chip.kind === "senna" && chip.exportBtn) {
          chip.exportBtn.click();
          const found = await findSennaDownloadMenuItem(chip.exportBtn);
          if (!found || !found.dl) {
            closeActiveOverlays();
            continue;
          }
          targetClick = found.dl;
        }

        let finalHit = earlyHit;
        const overlaysBefore = countOpenOverlays();
        if (!finalHit && IS_CHATGPT && getChatGPTViewerCloseBtn()) {
          // ChatGPT auto-opened the file preview viewer (e.g. Excel / PDF / DOCX).
          // If this is a single-file turn and the viewer already has a Download button, use it directly;
          // otherwise close the viewer first so the underlying chat resource-rows become clickable.
          const viewerDl = chips.length === 1 ? getChatGPTViewerDownloadBtn() : null;
          if (viewerDl) {
            targetClick = viewerDl;
            openedOverlay = true;
          } else {
            closeChatGPTViewer();
            await sleep(450);
          }
        }
        if (!finalHit && targetClick) {
          const dlTimeoutMs = 35000;
          const pagePromise = collector.waitNext(dlTimeoutMs);
          const bgPromise = chrome.runtime.sendMessage({ type: "wait_download_capture" }).then((r) => r?.captured || null).catch(() => null);

          triggerClick(targetClick);

          // For ChatGPT DIL Pressable inline file links (e.g. .zip without a resource-row),
          // if synthetic click doesn't start a download within 2s (e.g. DIL user-activation gate),
          // ask page_hook.js to resolve ChatGPT's own same-origin /interpreter/download URL directly.
          let pressableWatchStop = false;
          if (IS_CHATGPT && chip.kind === "chatgpt-pressable" && chip.convId && chip.msgId) {
            (async () => {
              await sleep(2000);
              if (pressableWatchStop || collector.peek()) return;
              window.postMessage(
                {
                  __webaiChatGPTInterpreterDownload: true,
                  convId: chip.convId,
                  msgId: chip.msgId,
                  filename: chip.name,
                },
                "*"
              );
            })();
          }

          // If clicking opened ChatGPT's preview viewer instead of downloading directly,
          // automatically click the viewer header's Download button so it doesn't stall for 35s.
          let viewerWatchStop = false;
          if (IS_CHATGPT && !openedOverlay) {
            (async () => {
              const watchDeadline = Date.now() + 4500;
              while (!viewerWatchStop && Date.now() < watchDeadline) {
                await sleep(250);
                if (viewerWatchStop || collector.peek()) break;
                const vdl = getChatGPTViewerDownloadBtn();
                if (vdl) {
                  openedOverlay = true;
                  triggerClick(vdl);
                  break;
                }
              }
            })();
          }

          const res = await Promise.race([
            pagePromise.then((v) => (v ? { src: "page", ...v } : null)),
            bgPromise.then((v) => (v ? { src: "bg", ...v } : null)),
          ]);
          viewerWatchStop = true;
          pressableWatchStop = true;
          finalHit = res;
          if (!finalHit) {
            const [p2, b2] = await Promise.all([pagePromise, bgPromise]);
            finalHit = p2 ? { src: "page", ...p2 } : (b2 ? { src: "bg", ...b2 } : null);
          }
        }

        if (
          chip.kind === "senna" ||
          chip.kind === "generated-file" ||
          openedOverlay ||
          countOpenOverlays() > overlaysBefore ||
          (IS_CHATGPT && getChatGPTViewerCloseBtn())
        ) {
          closeActiveOverlays();
          await sleep(200);
        }

        if (finalHit) {
          const outName = (finalHit.name || "").trim() || chip.name;
          if (finalHit.b64) {
            capturedInline.push({ name: outName, data_b64: finalHit.b64 });
          } else if (finalHit.url && (finalHit.url.startsWith("blob:") || finalHit.url.startsWith("data:"))) {
            try {
              const r = await fetch(finalHit.url);
              const buf = await r.arrayBuffer();
              if (buf.byteLength > 0 && buf.byteLength <= 25 * 1024 * 1024) {
                capturedInline.push({ name: outName, data_b64: arrayBufferToBase64(buf) });
              }
            } catch (_) {}
          } else if (finalHit.url && /^https?:\/\//i.test(finalHit.url)) {
            capturedRemote.push({ url: finalHit.url, name: outName, explicitDownload: true });
          }
        }
      } catch (_) {
        if (openedOverlay) closeActiveOverlays();
      } finally {
        collector.dispose();
        window.postMessage({ __webaiSetCapture: true, active: false }, "*");
        await chrome.runtime.sendMessage({ type: "arm_download_capture", active: false }).catch(() => {});
      }
      await sleep(350);
    }
    return { capturedInline, capturedRemote };
  }

  async function extractInlineImageFiles(urls, fileCandidates = []) {
    const inlineFiles = [];
    const remoteUrls = [];
    const remoteFileItems = [];
    let idx = 1;
    for (const src of urls) {
      if (src.startsWith("blob:") || src.startsWith("data:")) {
        try {
          const r = await fetch(src);
          const blob = await r.blob();
          const buf = await blob.arrayBuffer();
          inlineFiles.push({
            name: `${SITE_PREFIX}-image-${idx++}.${extFromMime(blob.type)}`,
            data_b64: arrayBufferToBase64(buf),
          });
          continue;
        } catch (_) {}
      }
      if (/^https?:\/\//i.test(src)) {
        remoteUrls.push(src);
      }
    }
    let fileIdx = 1;
    for (const fc of fileCandidates) {
      const src = fc.url || "";
      if (src.startsWith("blob:") || src.startsWith("data:")) {
        try {
          const r = await fetch(src);
          const blob = await r.blob();
          const buf = await blob.arrayBuffer();
          if (buf.byteLength > 0 && buf.byteLength <= 25 * 1024 * 1024) {
            const fallback = `${SITE_PREFIX}-file-${fileIdx++}.${extFromMime(blob.type)}`;
            inlineFiles.push({
              name: fc.name || fallback,
              data_b64: arrayBufferToBase64(buf),
            });
          }
          continue;
        } catch (_) {}
      }
      if (/^https?:\/\//i.test(src)) {
        remoteFileItems.push({
          url: src,
          name: fc.name || "",
          explicitDownload: Boolean(fc.explicitDownload),
        });
      }
    }
    return { inlineFiles, remoteUrls, remoteFileItems };
  }

  function parseCount(text) {
    const m = text.match(/已回复测试[，,]?第\s*(\d+)\s*次/);
    return m ? parseInt(m[1], 10) : 0;
  }

  function handleChoiceUI() {
    if (IS_CHATGPT) return false;
    if (document.querySelectorAll(".select-button").length < 2) return false;
    const closeBtn = [...document.querySelectorAll("button[aria-label]")].find((b) => {
      const lbl = b.getAttribute("aria-label") || "";
      return /关闭/.test(lbl) && !/边栏|侧栏/.test(lbl) && /close/i.test(b.className);
    });
    const now = Date.now();
    if (closeBtn && now - lastChoiceClose > 5000) {
      closeBtn.click();
      lastChoiceClose = now;
    }
    return true;
  }

  const PREVIEW_SELECTOR = IS_CHATGPT
    ? "button[aria-label*='Remove'], button[aria-label*='移除'], button[aria-label*='删除'], [data-testid*='attachment'], [data-testid*='file-thumbnail'], [class*='file-tile'], img[src^='blob:'], img[src^='data:'], img[src*='oaiusercontent.com']"
    : "uploader-file-preview, uploader-image-preview, [data-test-id='file-upload-container'], file-preview, img[src^='blob:'], img[src^='data:']";

  function getComposerScope(editor) {
    const ed = editor || getEditor();
    if (IS_CHATGPT) {
      return ed?.closest("form") || ed?.parentElement?.parentElement || document;
    }
    return ed?.closest("input-area-v2, .input-area-container, form") || ed?.parentElement?.parentElement || document;
  }

  function composerPreviewCount(editor) {
    return getComposerScope(editor).querySelectorAll(PREVIEW_SELECTOR).length;
  }

  async function attachFiles(editor, files) {
    const fileObjs = files.map((f) => new File([base64ToUint8Array(f.b64)], f.name, { type: mimeOf(f.name) }));
    const beforeCount = composerPreviewCount(editor);

    const tryInput = async () => {
      const input = getFileInput(files);
      if (!input) return false;
      try {
        const dt = new DataTransfer();
        fileObjs.forEach((fo) => dt.items.add(fo));
        input.files = dt.files;
        input.dispatchEvent(new Event("change", { bubbles: true }));
        await waitFor(() => composerPreviewCount(editor) > beforeCount, 15000, 400);
        return true;
      } catch (_) {
        return composerPreviewCount(editor) > beforeCount;
      }
    };

    const tryPaste = async () => {
      try {
        editor.focus();
        const dt = new DataTransfer();
        fileObjs.forEach((fo) => dt.items.add(fo));
        const evt = new ClipboardEvent("paste", { bubbles: true, cancelable: true, clipboardData: dt });
        editor.dispatchEvent(evt);
        await waitFor(() => composerPreviewCount(editor) > beforeCount, 12000, 300);
        return true;
      } catch (_) {
        return composerPreviewCount(editor) > beforeCount;
      }
    };

    const tryDrop = async () => {
      const dropTarget = IS_CHATGPT ? (editor.closest("form") || editor) : (document.querySelector("rich-textarea") || editor);
      if (!dropTarget) return false;
      try {
        const dt = new DataTransfer();
        fileObjs.forEach((fo) => dt.items.add(fo));
        const opts = { bubbles: true, cancelable: true, dataTransfer: dt };
        dropTarget.dispatchEvent(new DragEvent("dragenter", opts));
        dropTarget.dispatchEvent(new DragEvent("dragover", opts));
        dropTarget.dispatchEvent(new DragEvent("drop", opts));
        await waitFor(() => composerPreviewCount(editor) > beforeCount, 8000, 300);
        return true;
      } catch (_) {
        return composerPreviewCount(editor) > beforeCount;
      }
    };

    if (IS_CHATGPT) {
      if (await tryInput()) return true;
      if (composerPreviewCount(editor) > beforeCount) return true;
      if (await tryPaste()) return true;
      if (composerPreviewCount(editor) > beforeCount) return true;
      if (await tryDrop()) return true;
      return composerPreviewCount(editor) > beforeCount;
    }

    // Gemini: paste first -> file input -> drag-and-drop.
    if (await tryPaste()) return true;
    if (composerPreviewCount(editor) > beforeCount) return true;
    if (await tryInput()) return true;
    if (composerPreviewCount(editor) > beforeCount) return true;
    if (await tryDrop()) return true;
    return composerPreviewCount(editor) > beforeCount;
  }

  async function insertTextReliable(editor, rawText) {
    const text = (rawText || "").replace(/\r\n?/g, "\n");
    if (editor.tagName === "TEXTAREA") {
      editor.focus();
      const setter = Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, "value")?.set;
      if (setter) setter.call(editor, text);
      else editor.value = text;
      editor.dispatchEvent(new InputEvent("input", { bubbles: true, inputType: "insertText", data: null }));
      editor.dispatchEvent(new Event("change", { bubbles: true }));
      await sleep(200);
      return { ok: true };
    }
    const expectedNonWs = text.replace(/\s+/g, "").length;
    const beforePreview = composerPreviewCount(editor);
    const actualNonWs = () => (editor.innerText || "").replace(/\s+/g, "").length;
    const isEnough = () => {
      if (expectedNonWs === 0) return true;
      if (actualNonWs() >= Math.floor(expectedNonWs * 0.95)) return true;
      // Gemini may convert ultra-long pasted text into a text-file attachment preview.
      if (text.length > 4000 && composerPreviewCount(editor) > beforePreview) return true;
      return false;
    };

    const focusWithSelection = () => {
      editor.focus();
      try {
        const sel = window.getSelection();
        if (sel) {
          const r = document.createRange();
          r.selectNodeContents(editor);
          sel.removeAllRanges();
          sel.addRange(r);
        }
      } catch (_) {}
    };

    const clearEditor = () => {
      focusWithSelection();
      document.execCommand("selectAll", false, null);
      document.execCommand("delete", false, null);
      // Ensure caret stays inside editor for ProseMirror paste/input handlers even when tab is unfocused.
      try {
        const sel = window.getSelection();
        if (sel) {
          const r = document.createRange();
          r.selectNodeContents(editor);
          r.collapse(false);
          sel.removeAllRanges();
          sel.addRange(r);
        }
      } catch (_) {}
    };

    const isSendReady = () => !IS_CHATGPT || Boolean(getSendButton());

    // 1) For short single-line text, execCommand insertText is instant and battle-tested.
    if (!text.includes("\n") && text.length <= 500) {
      clearEditor();
      document.execCommand("insertText", false, text);
      await sleep(220);
      if (isEnough() && isSendReady()) return { ok: true };
    }

    // 2) For multi-line or long text (or ProseMirror in unfocused Chrome), use native ClipboardEvent('paste').
    try {
      clearEditor();
      const dt = new DataTransfer();
      dt.setData("text/plain", text);
      const evt = new ClipboardEvent("paste", { bubbles: true, cancelable: true, clipboardData: dt });
      editor.dispatchEvent(evt);
      await sleep(280);
      if (isEnough() && isSendReady()) return { ok: true };
    } catch (_) {}

    // 3) Direct <p> DOM nodes + InputEvent (O(N) fast, zero \n truncation, Trusted-Types safe).
    try {
      editor.focus();
      const lines = text.split("\n");
      const nodes = lines.map((line) => {
        const p = document.createElement("p");
        if (line === "") {
          p.appendChild(document.createElement("br"));
        } else {
          p.textContent = line;
        }
        return p;
      });
      editor.replaceChildren(...nodes);
      editor.classList.remove("ql-blank");
      editor.dispatchEvent(new InputEvent("input", { bubbles: true, inputType: "insertText", data: null }));
      editor.dispatchEvent(new Event("change", { bubbles: true }));
      await sleep(320);
      if (isEnough() && isSendReady()) return { ok: true };
    } catch (_) {}

    // 4) Last resort fallback
    clearEditor();
    document.execCommand("insertText", false, text);
    await sleep(300);
    if (isEnough()) return { ok: true };

    return {
      ok: false,
      error: `输入框文本被截断，拒绝发送 (预期 ${expectedNonWs} 非空字符，实际 ${actualNonWs()})`,
    };
  }

  async function sendToGemini(msg, files) {
    const myEpoch = cancelSendEpoch;
    const isCancelled = () => myEpoch !== cancelSendEpoch || Boolean(msg?.id && cancelledSendIds.has(msg.id));
    if (isCancelled()) {
      return { ok: false, cancelled: true };
    }
    syncUrlChange();
    if (lockedSessionId) {
      const curSid = extractSessionId(location.href);
      if (curSid !== lockedSessionId) {
        return { ok: false, hold: true, error: `当前会话 (${curSid || '新对话'}) 与锁定会话 (${lockedSessionId}) 不一致，等待切回` };
      }
    }
    if (sending) {
      return { ok: false, error: "当前标签页正在发送另一条消息" };
    }
    if (IS_CHATGPT && getChatGPTViewerCloseBtn()) {
      closeChatGPTViewer();
      await sleep(300);
    }
    try {
      await waitFor(() => {
        if (isCancelled()) return true;
        if (document.readyState !== "complete") return false;
        const ed = getEditor();
        if (!ed) return false;
        const r = ed.getBoundingClientRect();
        if (r.width === 0 || r.height === 0) return false;
        if (Date.now() - lastNavAt < 1200) return false;
        return !isHistoryLoading();
      }, 20000, 350);
    } catch (_) {
      const ed = getEditor();
      const r = ed ? ed.getBoundingClientRect() : null;
      return {
        ok: false,
        hold: true,
        error: `页面或历史记录仍在加载中 (ed=${Boolean(ed)}, size=${r ? `${Math.round(r.width)}x${Math.round(r.height)}` : "0"}, loading=${isHistoryLoading()})`,
      };
    }
    if (isCancelled()) return { ok: false, cancelled: true };

    if (isGenerating() || handleChoiceUI()) {
      try {
        await waitFor(() => isCancelled() || (!isGenerating() && !handleChoiceUI()), 75000, 500);
      } catch (_) {
        return { ok: false, hold: true, error: `${SITE_NAME} 仍在回复上一条，继续排队等待` };
      }
      if (isCancelled()) return { ok: false, cancelled: true };
      // Re-check locked session in case user switched chats while model was generating.
      syncUrlChange();
      if (lockedSessionId && extractSessionId(location.href) !== lockedSessionId) {
        return { ok: false, hold: true, error: "等待期间已切换会话，暂缓发送" };
      }
    }

    // Flush any newly completed reply (e.g. from previous queued message) before sending the next one.
    if (bridgeState.bridging && (!lockedSessionId || extractSessionId(location.href) === lockedSessionId)) {
      const respList = getModelResponses();
      const latestResp = respList[respList.length - 1];
      if (latestResp && !forwardedEls.has(latestResp)) {
        try {
          await waitFor(() => isCancelled() || replyCompleted(latestResp), 4000, 200);
        } catch (_) {}
        if (isCancelled()) return { ok: false, cancelled: true };
        if (replyCompleted(latestResp) && !forwardedEls.has(latestResp)) {
          await sleep(1050);
          if (isCancelled()) return { ok: false, cancelled: true };
          checkNewReply(false, true);
          await sleep(200);
        }
        syncUrlChange();
        if (lockedSessionId && extractSessionId(location.href) !== lockedSessionId) {
          return { ok: false, hold: true, error: "等待期间已切换会话，暂缓发送" };
        }
      }
    }

    if (isCancelled()) return { ok: false, cancelled: true };
    sending = true;
    try {
      const editor = getEditor();
      if (!editor) {
        return { ok: false, error: `找不到 ${SITE_NAME} 输入框 (请确认页面已登录并加载完成)` };
      }

      if (files && files.length > 0) {
        const ok = await attachFiles(editor, files);
        if (!ok) {
          return { ok: false, error: "附件注入失败 (input/paste/drop 均未出现预览)" };
        }
      }
      if (isCancelled()) return { ok: false, cancelled: true };

      if (msg.text) {
        const ins = await insertTextReliable(editor, msg.text);
        if (!ins.ok) {
          return { ok: false, error: ins.error };
        }
      }
      await sleep(500);
      if (isCancelled()) return { ok: false, cancelled: true };

      try {
        await waitFor(() => {
          if (isCancelled()) return true;
          const b = getSendButton();
          if (!b) return false;
          if (b.disabled || b.getAttribute("aria-disabled") === "true") return false;
          if (b.getAttribute("data-testid") === "stop-button") return false;
          return !/停止|终止|Stop/i.test(b.getAttribute("aria-label") || "");
        }, 25000, 400);
      } catch (_) {
        return { ok: false, error: "发送按钮 25 秒内未就绪 (附件可能仍在上传)" };
      }
      if (isCancelled()) return { ok: false, cancelled: true };

      const hasFiles = Boolean((files && files.length > 0) || composerPreviewCount(editor) > 0);
      const userCountBefore = getUserMessageCount();
      getSendButton().click();

      if (hasFiles) {
        try {
          await waitFor(() => {
            const newMsgAppeared = getUserMessageCount() > userCountBefore;
            const ed = getEditor();
            const inputScope = getComposerScope(ed);
            const stillUploading = Boolean(
              inputScope.querySelector(
                IS_CHATGPT
                  ? ".animate-spin, [role='progressbar'], button[aria-label*='Remove file'], button[aria-label*='移除']"
                  : "uploader-file-preview, uploader-image-preview, [data-test-id='file-upload-container'], file-preview, mat-progress-bar, mat-spinner, img[src^='blob:'], img[src^='data:']"
              )
            );
            return (newMsgAppeared && !stillUploading) || isGenerating();
          }, 60000, 500);
        } catch (_) {
          return { ok: false, error: "附件上传或发送确认超时 (60s)" };
        }
      } else {
        try {
          await waitFor(() => {
            const ed = getEditor();
            const editorText = ed ? (ed.tagName === "TEXTAREA" ? ed.value : ed.innerText) : "";
            const editorCleared = Boolean(ed && !String(editorText || "").trim());
            const newMsgAppeared = getUserMessageCount() > userCountBefore;
            return editorCleared || newMsgAppeared || isGenerating();
          }, 25000, 500);
        } catch (_) {
          return { ok: false, error: "点击发送后 25 秒内未检测到清空或新消息气泡" };
        }
      }

      await sleep(500);
      return { ok: true };
    } finally {
      sending = false;
    }
  }

  function buildReplySig(txt, urls, fileCandidates, canvasFiles) {
    if (!txt && urls.length === 0 && fileCandidates.length === 0 && canvasFiles.length === 0) return "";
    return (
      txt +
      (urls.length ? `|imgs=${urls.join(",")}` : "") +
      (fileCandidates.length ? `|files=${fileCandidates.map((f) => f.url).join(",")}` : "") +
      (canvasFiles.length ? `|canvas=${canvasFiles.map((f) => `${f.name}:${f.data_b64.length}`).join(",")}` : "")
    );
  }

  function replySignature(el) {
    const txt = responseText(el);
    const { urls, fileCandidates } = responseImageInfos(el);
    const canvasFiles = extractCanvasAttachments(el);
    return buildReplySig(txt, urls, fileCandidates, canvasFiles);
  }

  function getChatGPTTurnIdentity(el) {
    if (!IS_CHATGPT || !el) return { turnId: "", turnNum: -1 };
    let turnNum = -1;
    const testId = (el.getAttribute("data-testid") || "").trim();
    const numMatch = testId.match(/conversation-turn-(\d+)/i);
    if (numMatch) turnNum = parseInt(numMatch[1], 10);
    if (turnNum < 0) {
      const idxAttr = el.getAttribute("data-index") || el.getAttribute("data-turn-index") || "";
      if (/^\d+$/.test(idxAttr)) turnNum = parseInt(idxAttr, 10);
    }

    const msgNodes = [...el.querySelectorAll("[data-message-id]")].filter(
      (n) => !n.closest('[data-conversation-role="user"], [data-message-author-role="user"]')
    );
    const assistantMsgId = msgNodes.length
      ? (msgNodes[msgNodes.length - 1].getAttribute("data-message-id") || "").trim()
      : "";
    const turnAttr =
      (el.getAttribute("data-turn-id") || "").trim() ||
      (el.getAttribute("data-virtualized-turn") || "").trim() ||
      testId;
    const turnId = assistantMsgId || turnAttr || "";
    return { turnId, turnNum };
  }

  function snapshotExistingReplies() {
    const list = getModelResponses();
    for (const el of list) {
      if (replyCompleted(el)) {
        forwardedEls.add(el);
        const { turnId, turnNum } = getChatGPTTurnIdentity(el);
        if (turnId) seenTurnIds.add(turnId);
        if (turnNum > maxForwardedTurnNum) maxForwardedTurnNum = turnNum;
        const sig = replySignature(el);
        if (sig) seenKeys.add(hashText(sig));
      }
    }
  }

  function checkNewReply(forceManual = false, skipSettle = false) {
    syncUrlChange();
    const list = getModelResponses();
    if (!forceManual && !bridgeState.bridging) {
      // During manual intervention, silently mark completed replies as seen so resuming never replays them.
      if (!isGenerating() && list.length) {
        const last = list[list.length - 1];
        if (replyCompleted(last)) {
          forwardedEls.add(last);
          const { turnId, turnNum } = getChatGPTTurnIdentity(last);
          if (turnId) seenTurnIds.add(turnId);
          if (turnNum > maxForwardedTurnNum) maxForwardedTurnNum = turnNum;
          const sig = replySignature(last);
          if (sig) seenKeys.add(hashText(sig));
        }
      }
      return { ok: false, ignored: "intervened" };
    }
    if (lockedSessionId && !forceManual) {
      const curSid = extractSessionId(location.href);
      if (curSid !== lockedSessionId) {
        return { ok: false, ignored: "session_mismatch" };
      }
    }
    if (sending && !forceManual) return { ok: false, error: "正在发送中" };
    if (capturingReply && !forceManual) return { ok: false, error: "正在抓取回复附件" };
    if (wakingTab && !forceManual) return { ok: false, error: "后台多图唤醒中" };
    if (!forceManual && isChatGPTModalOpen()) return { ok: false, error: "文件预览弹窗打开中" };
    if (isGenerating() && !forceManual) {
      imgWaitState = null;
      viewerAutoCloseSince = 0;
      if (list.length) {
        const last = list[list.length - 1];
        forwardedEls.delete(last);
        completedAtMap.delete(last);
        replyStableMap.delete(last);
      }
      return { ok: false, error: `${SITE_NAME} 仍在生成中` };
    }
    // When ChatGPT auto-opens a full-width file viewer (e.g. Excel / PDF preview) in a narrow window,
    // the chat thread behind it can be hidden/unmounted so new replies stall forever.
    // While bridging is active and generation is idle, automatically close the viewer so the chat reappears.
    if (IS_CHATGPT && !forceManual && bridgeState.bridging && getChatGPTViewerCloseBtn()) {
      const now = Date.now();
      if (!viewerAutoCloseSince) {
        viewerAutoCloseSince = now;
        setTimeout(() => { if (isAlive()) checkNewReply(false); }, 1000);
        return { ok: false, error: "等待关闭自动弹出的预览页" };
      }
      if (now - viewerAutoCloseSince >= 900) {
        viewerAutoCloseSince = 0;
        closeChatGPTViewer();
        setTimeout(() => { if (isAlive()) checkNewReply(false); }, 500);
        return { ok: false, error: "已自动关闭预览页" };
      }
      setTimeout(() => { if (isAlive()) checkNewReply(false); }, 400);
      return { ok: false, error: "等待关闭自动弹出的预览页" };
    }
    viewerAutoCloseSince = 0;
    if (handleChoiceUI() && !forceManual) return { ok: false, error: "双回答选择界面在场" };

    if (!list.length) return { ok: false, error: `页面上暂无 ${SITE_NAME} 回复` };
    const last = list[list.length - 1];
    if (!replyCompleted(last)) {
      imgWaitState = null;
      forwardedEls.delete(last);
      completedAtMap.delete(last);
      replyStableMap.delete(last);
      if (!forceManual) return { ok: false, error: "最新回复尚未完成" };
    }

    const { turnId: lastTurnId, turnNum: lastTurnNum } = getChatGPTTurnIdentity(last);
    if (!forceManual && forwardedEls.has(last)) {
      return { ok: true, duplicate: true };
    }
    if (!forceManual && lastTurnId && seenTurnIds.has(lastTurnId)) {
      forwardedEls.add(last);
      return { ok: true, duplicate: true };
    }
    if (!forceManual && lastTurnNum >= 0 && maxForwardedTurnNum >= 0 && lastTurnNum < maxForwardedTurnNum) {
      forwardedEls.add(last);
      return { ok: true, duplicate: true };
    }

    const text = responseText(last);
    const { urls: imgUrls, fileCandidates, hasLoadingImg } = responseImageInfos(last);
    const canvasFiles = extractCanvasAttachments(last);
    const knownNames = new Set([
      ...canvasFiles.map((f) => f.name.toLowerCase()),
      ...fileCandidates.map((f) => (f.name || "").toLowerCase()).filter(Boolean),
    ]);
    const clickableChips = findDownloadableFileChips(last, knownNames);

    const sig = buildReplySig(text, imgUrls, fileCandidates, [...canvasFiles, ...clickableChips.map((c) => ({ name: c.name, data_b64: "chip" }))]);
    const hasGeneratedImg = Boolean(
      imgUrls.length > 0 ||
      hasLoadingImg ||
      (IS_CHATGPT &&
        last.querySelector(
          '[data-testid="generated-image-gallery"], [data-testid="generated-image-preview"]'
        ))
    );
    // In a background tab (document.hidden === true), ChatGPT's multi-image gallery does not even mount/fetch
    // thumbnails 2..N until the tab becomes visible (so hasLoadingImg may stay false while only 1 image exists).
    // Wake the tab briefly once per image-bearing turn so all gallery thumbnails hydrate before forwarding.
    if (IS_CHATGPT && !forceManual && document.hidden && hasGeneratedImg && !wokeForTurn.has(last)) {
      wokeForTurn.add(last);
      wakingTab = true;
      replyStableMap.delete(last);
      const wakeGuard = setTimeout(() => {
        if (wakingTab) {
          wakingTab = false;
          if (isAlive()) checkNewReply(false);
        }
      }, 15000);
      chrome.runtime.sendMessage({ type: "wake_tab_for_images", imgCount: imgUrls.length }, () => {
        clearTimeout(wakeGuard);
        wakingTab = false;
        if (isAlive()) setTimeout(() => { if (isAlive()) checkNewReply(false); }, 150);
      });
      return { ok: false, error: "后台多图唤醒中" };
    }
    if (!forceManual && hasLoadingImg) {
      const now = Date.now();
      // Reset wait timer whenever a new image completes so multi-image batches don't time out mid-stream.
      if (!imgWaitState || imgWaitState.el !== last || imgUrls.length > imgWaitState.lastCount) {
        imgWaitState = { el: last, since: now, lastCount: imgUrls.length };
      }
      const maxImgWaitMs = IS_CHATGPT ? 45000 : 12000;
      if (now - imgWaitState.since < maxImgWaitMs) {
        setTimeout(() => { if (isAlive()) checkNewReply(false); }, 1000);
        return { ok: false, error: "生成图片仍在加载" };
      }
    }
    imgWaitState = null;

    if (!sig) {
      return { ok: false, error: "回复文本为空" };
    }

    // Require BOTH completion toolbar AND unchanged content signature before forwarding
    // so tail tokens, multi-image galleries, or late-mounting attachment chips are never truncated.
    if (!forceManual && !skipSettle) {
      const hasChatGPTMediaOrFiles =
        IS_CHATGPT &&
        (imgUrls.length > 0 ||
          clickableChips.length > 0 ||
          Boolean(last.querySelector('[class*="resource-row"], [class*="Pressable-"][role="link"]')));
      const settleMs = hasChatGPTMediaOrFiles ? 3200 : 1200;
      const now = Date.now();
      const prev = replyStableMap.get(last);
      if (!prev || prev.sig !== sig) {
        replyStableMap.set(last, { sig, since: now });
        setTimeout(() => { if (isAlive()) checkNewReply(false); }, Math.min(800, Math.ceil(settleMs / 2)));
        return { ok: false, error: "等待回复内容稳定" };
      }
      if (now - prev.since < settleMs) {
        setTimeout(() => { if (isAlive()) checkNewReply(false); }, Math.max(250, settleMs - (now - prev.since) + 50));
        return { ok: false, error: "等待回复内容稳定" };
      }
    }

    const key = hashText(sig);
    if (!forceManual && seenKeys.has(key)) {
      forwardedEls.add(last);
      if (lastTurnId) seenTurnIds.add(lastTurnId);
      if (lastTurnNum > maxForwardedTurnNum) maxForwardedTurnNum = lastTurnNum;
      return { ok: true, duplicate: true };
    }
    forwardedEls.add(last);
    seenKeys.add(key);
    if (lastTurnId) seenTurnIds.add(lastTurnId);
    if (lastTurnNum > maxForwardedTurnNum) maxForwardedTurnNum = lastTurnNum;

    const links = responseLinks(last);
    const replyCount = parseCount(text);
    const pageUrl = location.href;
    const idem = forceManual ? `${key}-m-${Date.now()}` : key;

    capturingReply = true;
    (async () => {
      try {
        const { inlineFiles, remoteUrls, remoteFileItems } = await extractInlineImageFiles(imgUrls, fileCandidates);
        // For ChatGPT turns with resource-rows or Pressable sandbox links, resolve sandbox:/mnt/data/... files
        // directly via same-origin conversation mapping + /interpreter/download first (captures custom-text links
        // like "ZIP 压缩包", late-mounting PDF/DOCX rows, and avoids opening preview modals or 35s click timeouts).
        const { resolvedRemote: sandboxRemote, resolvedNames: sandboxDone } =
          await resolveChatGPTSandboxAttachments(last, clickableChips, knownNames);
        if (IS_CHATGPT && sandboxRemote.length > 0 && getChatGPTViewerCloseBtn()) {
          closeChatGPTViewer();
        }
        // Re-scan DOM chips once in case late resource-rows mounted, skipping any already resolved above.
        const freshChips = IS_CHATGPT
          ? findDownloadableFileChips(last, new Set([...knownNames, ...sandboxDone]))
          : clickableChips;
        const remainingChips = freshChips.filter((c) => !sandboxDone.has((c.name || "").toLowerCase()));
        const { capturedInline, capturedRemote } = remainingChips.length
          ? await captureClickDownloads(remainingChips)
          : { capturedInline: [], capturedRemote: [] };
        const mergedInline = [...canvasFiles, ...inlineFiles, ...capturedInline];
        const mergedRemoteFiles = [...remoteFileItems, ...sandboxRemote, ...capturedRemote];
        chrome.runtime.sendMessage({
          type: "inbound_reply",
          text: text || `（${SITE_NAME} 生成了附件）`,
          reply_count: replyCount,
          links,
          image_urls: remoteUrls,
          file_items: mergedRemoteFiles,
          inline_files: mergedInline,
          page_url: pageUrl,
          idempotency_key: idem,
        }, (res) => {
          if (chrome.runtime.lastError || (res && !res.ok && !res.ignored)) {
            forwardedEls.delete(last);
            seenKeys.delete(key);
            if (lastTurnId) seenTurnIds.delete(lastTurnId);
            const errMsg = chrome.runtime.lastError?.message || res?.error || "inbound_reply failed";
            chrome.runtime.sendMessage({ type: "content_log", text: `转发 ${SITE_NAME} 回复失败: ${errMsg}` }).catch(() => {});
          }
        });
      } catch (e) {
        forwardedEls.delete(last);
        seenKeys.delete(key);
        if (lastTurnId) seenTurnIds.delete(lastTurnId);
        chrome.runtime.sendMessage({ type: "content_log", text: `抓取 ${SITE_NAME} 回复异常: ${e?.message || e}` }).catch(() => {});
      } finally {
        capturingReply = false;
      }
    })();
    return { ok: true };
  }

  // ================= 桥接守护拦截 & 底部状态卡 =================
  function findDisclaimerRect() {
    const scope = document.querySelector("hallucination-disclaimer") || document.body;
    if (!scope) return null;
    const walker = document.createTreeWalker(scope, NodeFilter.SHOW_TEXT);
    let node;
    while ((node = walker.nextNode())) {
      if (node.parentElement && node.parentElement.closest("#wb-footer-status-host")) continue;
      const t = (node.nodeValue || "").trim();
      if (t.length > 4 && t.length < 140 && /Gemini 是一款 AI 工具|回答未必正确无误|Gemini can make mistakes|double-check its responses|ChatGPT can make mistakes|ChatGPT 也可能会犯错|Check important info|请核查重要信息/i.test(t)) {
        const range = document.createRange();
        range.selectNodeContents(node);
        const rect = range.getBoundingClientRect();
        if (rect && rect.width > 0 && rect.height > 0) {
          return rect;
        }
      }
    }
    return null;
  }

  function positionStatusBar() {
    if (!statusHost) return;
    const rect = findDisclaimerRect();
    let nextCss = "position:fixed;bottom:10px;right:16px;display:inline-flex;align-items:center;z-index:2147483647;";
    if (rect) {
      const hostW = statusHost.offsetWidth || 260;
      const top = Math.round(rect.top + rect.height / 2);
      const preferredLeft = Math.round(rect.right + 12);
      if (preferredLeft + hostW <= window.innerWidth - 10) {
        nextCss = `position:fixed;top:${top}px;left:${preferredLeft}px;transform:translateY(-50%);display:inline-flex;align-items:center;z-index:2147483647;`;
      } else {
        nextCss = `position:fixed;top:${top}px;right:12px;transform:translateY(-50%);display:inline-flex;align-items:center;z-index:2147483647;`;
      }
    }
    if (statusHost.dataset.lastCss !== nextCss) {
      statusHost.dataset.lastCss = nextCss;
      statusHost.style.cssText = nextCss;
    }
  }

  function ensureStatusBar() {
    if (statusHost && statusShadow && document.contains(statusHost)) {
      positionStatusBar();
      return;
    }
    if (!document.body) return;

    document.getElementById("wb-footer-status-host")?.remove();
    const host = document.createElement("span");
    host.id = "wb-footer-status-host";
    host.style.cssText = "position:fixed;bottom:10px;right:16px;display:inline-flex;align-items:center;z-index:2147483647;";
    document.body.appendChild(host);

    const shadow = host.attachShadow({ mode: "open" });
    const style = document.createElement("style");
    style.textContent = [
      "* { box-sizing: border-box; font-family: 'Segoe UI','Microsoft YaHei',sans-serif; }",
      ".wrap { position: relative; display: inline-flex; align-items: center; gap: 7px; padding: 3px 8px; border-radius: 999px; background: rgba(28,31,38,.92); border: 1px solid rgba(255,255,255,.15); color: #e8eaed; font-size: 11.5px; line-height: 1.3; box-shadow: 0 2px 8px rgba(0,0,0,.35); white-space: nowrap; }",
      ".dot { width: 7px; height: 7px; border-radius: 50%; flex: none; background: #9aa0a6; }",
      ".txt { color: #d2d6dc; }",
      "button { cursor: pointer; border: none; border-radius: 999px; padding: 2px 9px; font-size: 11px; font-weight: 600; line-height: 1.4; transition: filter .15s; }",
      "button:hover { filter: brightness(1.1); }",
      "button.intervene { background: #1e8e3e; color: #fff; }",
      "button.resume { background: #f29900; color: #16181d; }",
      "button.circuit { background: #d93025; color: #fff; }",
      ".toast { position: absolute; bottom: 130%; right: 0; background: #2d2310; color: #fdd663; border: 1px solid #b26a00; border-radius: 8px; padding: 5px 10px; font-size: 11.5px; box-shadow: 0 4px 14px rgba(0,0,0,.45); white-space: nowrap; display: none; pointer-events: none; }",
    ].join("\n");

    const wrap = document.createElement("div");
    wrap.className = "wrap";
    const dot = document.createElement("span");
    dot.className = "dot";
    const txt = document.createElement("span");
    txt.className = "txt";
    const btnMain = document.createElement("button");
    const btnCircuit = document.createElement("button");
    btnCircuit.className = "circuit";
    btnCircuit.textContent = "解除熔断";
    btnCircuit.style.display = "none";
    const toast = document.createElement("div");
    toast.className = "toast";

    wrap.append(dot, txt, btnCircuit, btnMain, toast);
    shadow.append(style, wrap);

    btnMain.addEventListener("click", (ev) => {
      ev.preventDefault();
      ev.stopPropagation();
      if (bridgeState.bridging) {
        bridgeState.bridging = false;
        renderStatusUI();
        chrome.runtime.sendMessage({ type: "content_set_bridging", bridging: false }).catch(() => {});
      } else {
        snapshotExistingReplies();
        bridgeState.bridging = true;
        renderStatusUI();
        chrome.runtime.sendMessage({ type: "content_set_bridging", bridging: true }).catch(() => {});
      }
    });

    btnCircuit.addEventListener("click", (ev) => {
      ev.preventDefault();
      ev.stopPropagation();
      chrome.runtime.sendMessage({ type: "content_resume_circuit" }).catch(() => {});
    });

    statusHost = host;
    statusShadow = shadow;
    uiRefs = { dot, txt, btnMain, btnCircuit, toast };
    positionStatusBar();
  }

  function showGuardToast(msg) {
    ensureStatusBar();
    if (!uiRefs.toast) return;
    uiRefs.toast.textContent = msg;
    uiRefs.toast.style.display = "block";
    if (toastTimer) clearTimeout(toastTimer);
    toastTimer = setTimeout(() => {
      if (uiRefs.toast) uiRefs.toast.style.display = "none";
    }, 2600);
  }

  function findOuterInputPill(editor) {
    if (!editor) return null;
    if (IS_CHATGPT) {
      const body = editor.closest('[class*="ComposerLayoutBody-"]');
      if (body) return body;
      const form = editor.closest("form");
      if (form) {
        const pill = form.querySelector('[class*="rounded-"]');
        if (pill && pill.contains(editor)) return pill;
        return form;
      }
    }
    const rt = editor.closest("rich-textarea") || editor;
    const rtRect = rt.getBoundingClientRect();
    let best = null;
    let cur = rt.parentElement;
    for (let i = 0; i < 8 && cur && cur !== document.body; i++) {
      const r = cur.getBoundingClientRect();
      const cs = getComputedStyle(cur);
      const rad = parseFloat(cs.borderTopLeftRadius || cs.borderRadius || "0");
      const bg = cs.backgroundColor || "";
      const hasBg = bg && bg !== "rgba(0, 0, 0, 0)" && bg !== "transparent";
      if (r.width >= rtRect.width + 60 && r.height >= 44 && r.height <= 360 && rad >= 16 && hasBg) {
        best = cur;
        break;
      }
      cur = cur.parentElement;
    }
    return best || rt.parentElement;
  }

  function syncEditorOutline() {
    const active = isGuardActive();
    const editor = getEditor();
    const container = findOuterInputPill(editor);
    if (guardedEl && guardedEl !== container) {
      guardedEl.style.outline = "";
      guardedEl.style.outlineOffset = "";
      guardedEl = null;
    }
    if (container) {
      if (active) {
        container.style.outline = "1.5px solid rgba(242, 153, 0, 0.78)";
        container.style.outlineOffset = "2px";
        guardedEl = container;
      } else {
        container.style.outline = "";
        container.style.outlineOffset = "";
      }
    }
  }

  function renderStatusUI() {
    ensureStatusBar();
    syncEditorOutline();
    if (!uiRefs.txt) return;

    const curSid = extractSessionId(location.href);
    const pending = bridgeState.outboxPending || 0;
    const lockTag = lockedSessionId ? ` · 锁:${lockedSessionId.slice(0, 6)}` : "";

    if (!bridgeState.wsConnected) {
      uiRefs.dot.style.background = "#9aa0a6";
      uiRefs.txt.textContent = "桥接未连中枢";
      uiRefs.btnMain.style.display = "none";
      uiRefs.btnCircuit.style.display = "none";
    } else if (!bridgeState.isBound) {
      uiRefs.dot.style.background = "#8ab4f8";
      uiRefs.txt.textContent = "非绑定标签 · 自由对话";
      uiRefs.btnMain.style.display = "none";
      uiRefs.btnCircuit.style.display = "none";
    } else if (lockedSessionId && curSid !== lockedSessionId) {
      uiRefs.btnMain.style.display = "none";
      uiRefs.btnCircuit.style.display = "none";
      uiRefs.dot.style.background = "#8ab4f8";
      const extras = [
        `锁:${lockedSessionId.slice(0, 6)}`,
        pending ? `待发:${pending} 暂缓` : "",
        !bridgeState.bridging ? "桥接已暂停" : "",
      ].filter(Boolean).join(" · ");
      uiRefs.txt.textContent = `非锁定会话 · 自由对话 (${extras})`;
    } else if (!bridgeState.bridging) {
      uiRefs.btnMain.style.display = "";
      uiRefs.dot.style.background = "#81c995";
      uiRefs.txt.textContent = `人工介入中 (已暂停桥接${pending ? ` · 待发:${pending}` : ""})`;
      uiRefs.btnMain.textContent = "开启桥接";
      uiRefs.btnMain.className = "resume";
      uiRefs.btnCircuit.style.display = "none";
    } else if (bridgeState.circuitBroken) {
      uiRefs.btnMain.style.display = "";
      uiRefs.dot.style.background = "#f28b82";
      uiRefs.txt.textContent = `已熔断 · 待发:${pending}${lockTag}`;
      uiRefs.btnMain.textContent = "介入会话";
      uiRefs.btnMain.className = "intervene";
      uiRefs.btnCircuit.style.display = "";
    } else {
      uiRefs.btnMain.style.display = "";
      uiRefs.dot.style.background = "#fdd663";
      uiRefs.txt.textContent = `桥接中 · 待发:${pending}${lockTag} (已防误发)`;
      uiRefs.btnMain.textContent = "介入会话";
      uiRefs.btnMain.className = "intervene";
      uiRefs.btnCircuit.style.display = "none";
    }
    positionStatusBar();
  }

  function onDocClickCapture(e) {
    if (!isAlive()) { destroy(); return; }
    if (!e.isTrusted || !isGuardActive()) return;
    if (statusHost && e.composedPath && e.composedPath().includes(statusHost)) return;
    const btn = e.target && e.target.closest ? e.target.closest("button") : null;
    if (!btn) return;
    const testId = btn.getAttribute("data-testid") || "";
    const lbl = btn.getAttribute("aria-label") || "";
    const isSendBtn =
      testId === "send-button" ||
      (btn.id === "composer-submit-button" && testId !== "stop-button") ||
      ((!IS_CHATGPT || Boolean(btn.closest("form"))) && /发送|Send/i.test(lbl) && !/停止|终止|Stop/i.test(lbl));
    if (isSendBtn) {
      e.preventDefault();
      e.stopPropagation();
      e.stopImmediatePropagation();
      showGuardToast("桥接中：已拦截点击发送，请先点下方【介入会话】");
      return;
    }
    if (testId === "composer-speech-button" || /语音|麦克风|听写|Microphone|Voice|Dictate/i.test(lbl)) {
      e.preventDefault();
      e.stopPropagation();
      e.stopImmediatePropagation();
      showGuardToast("桥接中：已拦截语音输入，请先点下方【介入会话】");
    }
  }

  function onDocKeydownCapture(e) {
    if (!isAlive()) { destroy(); return; }
    if (!e.isTrusted || !isGuardActive()) return;
    if (e.isComposing || e.keyCode === 229) return;

    // Block Gemini voice input shortcut: ^⇧D (Ctrl+Shift+D / Cmd+Shift+D)
    if (!IS_CHATGPT && (e.ctrlKey || e.metaKey) && e.shiftKey && !e.altKey && (e.code === "KeyD" || e.key === "d" || e.key === "D")) {
      e.preventDefault();
      e.stopPropagation();
      e.stopImmediatePropagation();
      showGuardToast("桥接中：已拦截语音快捷键 (^⇧D)，请先点下方【介入会话】");
      return;
    }

    if (e.key !== "Enter" || e.shiftKey || e.ctrlKey || e.metaKey || e.altKey) return;
    const active = document.activeElement || e.target;
    const editorSel = IS_CHATGPT
      ? '#prompt-textarea, div.ProseMirror[contenteditable="true"], textarea#mobile-composer-prompt, form textarea'
      : 'div.ql-editor[contenteditable="true"], rich-textarea';
    if (active && active.closest && active.closest(editorSel)) {
      e.preventDefault();
      e.stopPropagation();
      e.stopImmediatePropagation();
      showGuardToast("桥接中：已拦截回车发送，请先点下方【介入会话】");
    }
  }

  function scheduleCheck() {
    if (suppressMutation) return;
    if (!isAlive()) { destroy(); return; }
    if (microtaskQueued) return;
    const elapsed = Date.now() - lastCheckAt;
    if (elapsed >= 350) {
      if (trailingTimer) {
        clearTimeout(trailingTimer);
        trailingTimer = null;
      }
      microtaskQueued = true;
      Promise.resolve().then(() => {
        microtaskQueued = false;
        if (!isAlive()) { destroy(); return; }
        lastCheckAt = Date.now();
        renderStatusUI();
        checkNewReply(false);
      });
    } else if (!trailingTimer) {
      trailingTimer = setTimeout(() => {
        trailingTimer = null;
        if (!isAlive()) { destroy(); return; }
        lastCheckAt = Date.now();
        renderStatusUI();
        checkNewReply(false);
      }, 350 - elapsed);
    }
  }

  function onRuntimeMessage(req, _sender, sendResponse) {
    if (req.type === "ping_content") {
      sendResponse({ ok: true });
      return false;
    }
    if (req.type === "check_reply_now") {
      sendResponse(checkNewReply(false));
      return false;
    }
    if (req.type === "check_images_ready") {
      const list = getModelResponses();
      const last = list.length ? list[list.length - 1] : null;
      const generating = isGenerating();
      const completed = last ? replyCompleted(last) : false;
      const info = last ? responseImageInfos(last) : { urls: [], hasLoadingImg: false };
      sendResponse({
        ok: true,
        hasLoadingImg: info.hasLoadingImg,
        imgCount: info.urls.length,
        generating,
        completed,
      });
      return false;
    }
    if (req.type === "flush_woken_reply") {
      wakingTab = false;
      sendResponse(checkNewReply(false, true));
      return false;
    }
    if (req.type === "session_state") {
      if (typeof req.lockedSessionId === "string") {
        lockedSessionId = req.lockedSessionId;
      }
      renderStatusUI();
      sendResponse({ ok: true });
      return false;
    }
    if (req.type === "bridge_state_sync") {
      bridgeState.wsConnected = Boolean(req.wsConnected);
      if (typeof req.isBound === "boolean") bridgeState.isBound = req.isBound;
      bridgeState.bridging = Boolean(req.bridging);
      bridgeState.outboxPending = req.outboxPending || 0;
      bridgeState.inboxPending = req.inboxPending || 0;
      bridgeState.circuitBroken = Boolean(req.circuitBroken);
      bridgeState.circuitReason = req.circuitReason || "";
      if (typeof req.lockedSessionId === "string") {
        lockedSessionId = req.lockedSessionId;
      }
      renderStatusUI();
      sendResponse({ ok: true });
      return false;
    }
    if (req.type === "cancel_outbound") {
      const cid = (req.id || "").trim();
      if (cid) {
        cancelledSendIds.add(cid);
        if (cancelledSendIds.size > 100) {
          const first = cancelledSendIds.values().next().value;
          if (first) cancelledSendIds.delete(first);
        }
      } else {
        cancelSendEpoch++;
      }
      sendResponse({ ok: true });
      return false;
    }
    if (req.type === "send_to_gemini") {
      sendToGemini(req.message, req.files || [])
        .then(sendResponse)
        .catch((e) => sendResponse({ ok: false, error: e?.message || String(e) }));
      return true;
    }
    if (req.type === "manual_forward_latest") {
      sendResponse(checkNewReply(true));
      return false;
    }
  }

  function onVisibilityChange() {
    if (!isAlive()) { destroy(); return; }
    checkNewReply(false);
  }

  function onTakeover(ev) {
    if (ev.detail && ev.detail.owner !== INSTANCE_ID) {
      destroy();
    }
  }

  function destroy() {
    try { observer?.disconnect(); } catch (_) {}
    if (fallbackInterval) clearInterval(fallbackInterval);
    if (trailingTimer) clearTimeout(trailingTimer);
    if (toastTimer) clearTimeout(toastTimer);
    if (guardedEl) {
      guardedEl.style.outline = "";
      guardedEl.style.outlineOffset = "";
    }
    if (document.documentElement.dataset.wbBridgeOwner === INSTANCE_ID) {
      statusHost?.remove();
    }
    try { chrome.runtime.onMessage.removeListener(onRuntimeMessage); } catch (_) {}
    document.removeEventListener("visibilitychange", onVisibilityChange);
    document.removeEventListener("wb-bridge-takeover", onTakeover);
    window.removeEventListener("resize", positionStatusBar);
    document.removeEventListener("click", onDocClickCapture, true);
    document.removeEventListener("keydown", onDocKeydownCapture, true);
  }

  window.__geminiBridgeV3 = { destroy };
  try { chrome.runtime.onMessage.addListener(onRuntimeMessage); } catch (_) {}
  document.addEventListener("wb-bridge-takeover", onTakeover);
  window.addEventListener("resize", positionStatusBar);
  document.addEventListener("click", onDocClickCapture, true);
  document.addEventListener("keydown", onDocKeydownCapture, true);

  function boot() {
    if (!isAlive()) return;
    chrome.storage?.local?.get?.(["lockedSessionId"], (res) => {
      if (res && typeof res.lockedSessionId === "string") {
        lockedSessionId = res.lockedSessionId;
      }
    });
    // Wait until page + conversation history finish hydrating before baselining replies.
    waitFor(() => document.readyState === "complete" && !isHistoryLoading(), 6000, 300)
      .catch(() => {})
      .finally(() => {
        if (!isAlive()) return;
        snapshotExistingReplies();
        renderStatusUI();
        observer = new MutationObserver(() => scheduleCheck());
        observer.observe(document.body, { childList: true, subtree: true, characterData: true });
        // Low-frequency safety check in case an async button attribute flips silently.
        fallbackInterval = setInterval(() => {
          if (!isAlive()) { destroy(); return; }
          renderStatusUI();
          checkNewReply(false);
        }, 5000);
        document.addEventListener("visibilitychange", onVisibilityChange);
        chrome.runtime.sendMessage({ type: "content_ready" }, (res) => {
          if (chrome.runtime.lastError) return;
          if (res) {
            if (typeof res.lockedSessionId === "string") lockedSessionId = res.lockedSessionId;
            if (typeof res.isBound === "boolean") bridgeState.isBound = res.isBound;
            if (typeof res.wsConnected === "boolean") bridgeState.wsConnected = res.wsConnected;
            if (typeof res.bridging === "boolean") bridgeState.bridging = res.bridging;
            bridgeState.outboxPending = res.outboxPending || 0;
            bridgeState.inboxPending = res.inboxPending || 0;
            bridgeState.circuitBroken = Boolean(res.circuitBroken);
            bridgeState.circuitReason = res.circuitReason || "";
            renderStatusUI();
          }
        });
      });
  }

  boot();
})();
