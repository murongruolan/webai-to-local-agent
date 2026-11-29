package trae_cn

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"webAi-bridge/internal/adapters/cdp"
	"webAi-bridge/internal/core"
)

const DefaultCDPBase = "http://127.0.0.1:9224"

func buildTraeStateJS(lockedID string) string {
	lockedJSON, _ := json.Marshal(strings.TrimSpace(lockedID))
	return fmt.Sprintf(`(() => {
  const lockedID = %s;
  const sessions = [...document.querySelectorAll('.ai-chat.chat-session[data-session-id]')];
  const isVisible = (el) => {
    if (!el) return false;
    try {
      const cs = getComputedStyle(el);
      if (cs.display === 'none' || cs.visibility === 'hidden') return false;
      const r = el.getBoundingClientRect();
      return r.width > 0 && r.height > 0;
    } catch { return false; }
  };

  let activeSession = sessions.find(isVisible) || null;
  let targetSession = activeSession;
  let lockedMatched = false;
  if (lockedID) {
    const exact = sessions.find(s => (s.getAttribute('data-session-id') || '').trim() === lockedID);
    if (exact) {
      targetSession = exact;
      lockedMatched = true;
    } else {
      targetSession = null;
    }
  }

  const activeSessionID = activeSession ? (activeSession.getAttribute('data-session-id') || '').trim() : '';
  const sessionID = targetSession ? (targetSession.getAttribute('data-session-id') || '').trim() : '';
  const isActiveVisible = !!(targetSession && activeSession && targetSession === activeSession);

  const editor = document.querySelector('.chat-input-v2-input-box-editable');
  const sendBtn = document.querySelector('.chat-input-v2-send-button');
  const stopBtn = document.querySelector('.session-panel-input .chat-input-v2-stop-button, .session-panel-input button[aria-label*="停止"], .session-panel-input button[aria-label*="Stop"], .session-panel-input [data-testid*="stop"]');
  const ctxArea = document.querySelector('.chat-input-v2-input-context');
  const attachCount = ctxArea ? ctxArea.querySelectorAll('[class*="file"], [class*="image"], [class*="chip"], [class*="tag"], [class*="attachment"], img').length : 0;

  // Helper to locate a Trae AskUserQuestion array inside React fiber props/state or planItem params.
  const extractQuestionsFromObj = (root) => {
    const seen = new Set();
    const scan = (obj, depth) => {
      if (!obj || depth > 5) return null;
      if (typeof obj === 'string') {
        const t = obj.trim();
        if (t.startsWith('{') || t.startsWith('[')) {
          try { return scan(JSON.parse(t), depth + 1); } catch { return null; }
        }
        return null;
      }
      if (typeof obj !== 'object' || seen.has(obj)) return null;
      seen.add(obj);
      if (Array.isArray(obj)) {
        if (obj.length >= 1 && obj.length <= 20 && obj[0] && typeof obj[0] === 'object' && Array.isArray(obj[0].options)) {
          return obj.map((q, idx) => ({
            id: String(q.id || ('q-' + idx)),
            type: String(q.type || 'single'),
            title: String(q.title || q.question || ''),
            options: (q.options || []).map(o => ({
              id: String(o.id || ''),
              label: String(o.label || ''),
              description: String(o.description || ''),
              isOther: !!o.isOther || o.id === '__other__'
            }))
          }));
        }
        return null;
      }
      for (const k of Object.keys(obj)) {
        if (k.startsWith('_') || k === 'children' || k === 'stateNode' || k === 'return' || k === 'child' || k === 'sibling') continue;
        try {
          const v = obj[k];
          if (v && (typeof v === 'object' || (typeof v === 'string' && (k === 'params' || k === 'arguments' || k === 'input' || k === 'questions')))) {
            const hit = scan(v, depth + 1);
            if (hit) return hit;
          }
        } catch {}
      }
      return null;
    };
    return scan(root, 0);
  };

  // Detect Trae AskUserQuestion interactive selector panel and extract ALL questions from React fiber.
  const qPanel = isActiveVisible ? document.querySelector('.ask-user-question-bottom-panel') : null;
  let hasQuestionPanel = !!(qPanel && isVisible(qPanel));
  let questions = [];
  if (hasQuestionPanel) {
    try {
      const fkey = Object.keys(qPanel).find(k => k.startsWith('__reactFiber'));
      if (fkey) {
        let cur = qPanel[fkey];
        for (let d = 0; d < 18 && cur && questions.length === 0; d++, cur = cur.return) {
          if (cur.memoizedProps) {
            const h = extractQuestionsFromObj(cur.memoizedProps);
            if (h && h.length) { questions = h; break; }
          }
          let st = cur.memoizedState;
          for (let s = 0; s < 12 && st; s++, st = st.next) {
            if (st.memoizedState && typeof st.memoizedState === 'object') {
              const h = extractQuestionsFromObj(st.memoizedState);
              if (h && h.length) { questions = h; break; }
            }
          }
        }
      }
    } catch {}
    // DOM fallback if React fiber structure ever changes: capture currently visible question.
    if (questions.length === 0) {
      const titleEl = qPanel.querySelector('[class*="title-"]');
      const opts = [...qPanel.querySelectorAll('[class*="optionItem-"]')].map((o, idx) => ({
        id: String(idx + 1),
        label: (o.querySelector('[class*="optionLabel-"]')?.innerText || '').trim(),
        description: (o.querySelector('[class*="optionDescription-"]')?.innerText || '').trim(),
        isOther: /optionItemOther/i.test(String(o.className || ''))
      }));
      if (titleEl || opts.length) {
        questions = [{ id: 'q-0', type: 'single', title: (titleEl?.innerText || '').trim(), options: opts }];
      }
    }
  }

  let sendCount = 0;
  let recvCount = 0;
  let lastMsgID = '';
  let lastText = '';
  let lastHasCopy = false;
  let lastAttachSig = '';
  let areaBusy = false;

  if (targetSession) {
    const cacheItem = targetSession.closest('.message-list-cache-item');
    areaBusy = !!(cacheItem && cacheItem.getAttribute('aria-busy') === 'true');
    sendCount = targetSession.querySelectorAll('.turn__user-message[data-role="user"]').length;
    const recvs = [...targetSession.querySelectorAll('.turn__agent-message[data-role="assistant"]')];
    recvCount = recvs.length;
    const last = recvs[recvs.length - 1];
    if (last) {
      lastMsgID = (last.getAttribute('data-message-id') || '').trim();
      lastHasCopy = !!last.querySelector('[data-assistant-action-id="copy"], [data-item-type="widget:action-bar"] [data-testid="chat-icon-copy"]');

      // Background AskUserQuestion extraction: when the locked session is hidden in cache, the shared bottom
      // selector panel is not mounted for it, but the cached [data-toolcall-type="AskUserQuestion"] node carries
      // PlanItemProvider.planItem.toolCallInfo.params with the full question list while awaiting user input.
      if (questions.length === 0 && !lastHasCopy) {
        try {
          const askNodes = [...last.querySelectorAll('[data-toolcall-type="AskUserQuestion"]')];
          const askEl = askNodes[askNodes.length - 1];
          if (askEl) {
            const fkey = Object.keys(askEl).find(k => k.startsWith('__reactFiber'));
            if (fkey) {
              let cur = askEl[fkey];
              for (let d = 0; d < 12 && cur; d++, cur = cur.return) {
                const pi = cur.memoizedProps && cur.memoizedProps.value && cur.memoizedProps.value.planItem;
                if (pi && pi.toolCallInfo) {
                  const tci = pi.toolCallInfo;
                  const finished = !!(pi.timing && pi.timing.toolCallFinishedAtMs);
                  const res = tci.result;
                  const hasResult = !!(res && (typeof res === 'string' ? res.trim() !== '' : (typeof res === 'object' && Object.keys(res).length > 0)));
                  if (!finished && !hasResult) {
                    const h = extractQuestionsFromObj(tci.params || tci);
                    if (h && h.length) {
                      questions = h;
                      hasQuestionPanel = true;
                    }
                  }
                  break;
                }
              }
            }
          }
        } catch {}
      }

      // Prefer SOLO finish summary card when present so intermediate tool-call noise is excluded.
      let mdNodes = [...last.querySelectorAll('[data-toolcall-type="finish"] .markdown-renderer')];
      if (mdNodes.length === 0) {
        mdNodes = [...last.querySelectorAll('.markdown-renderer')].filter(n => {
          if (isActiveVisible && !isVisible(n)) return false;
          if (n.closest('[class*="thinking"], [class*="reasoning"]')) return false;
          const tc = n.closest('[data-toolcall-type]');
          if (tc) {
            const tt = tc.getAttribute('data-toolcall-type') || '';
            if (tt !== 'finish' && tt !== 'AskUserQuestion') return false;
          }
          return true;
        });
      }
      lastText = mdNodes.map(el => (el.innerText || el.textContent || '').trim()).filter(Boolean).join('\n\n');

      const normalizeLocalPath = (raw) => {
        let s = String(raw || '').trim();
        if (!s) return '';
        s = s.replace(/^(?:computer|file):\/\//i, '');
        const qIdx = s.search(/[?#]/);
        if (qIdx >= 0) s = s.slice(0, qIdx);
        try { s = decodeURIComponent(s); } catch {}
        if (/^\/[A-Za-z]:/.test(s)) s = s.slice(1);
        return s.trim();
      };
      const isAbsFilePath = (p) => /^[A-Za-z]:[\\/]/.test(p) || p.startsWith('/');
      const attachSigs = [];
      const seenSig = new Set();
      const addSig = (sig) => {
        if (!sig || seenSig.has(sig)) return;
        seenSig.add(sig);
        attachSigs.push(sig);
      };
      // 1) Local file links (computer:// / file:// / absolute path) inside visible markdown / finish card.
      for (const aEl of last.querySelectorAll('a[href^="computer://"], a.markdown-file-link[href]')) {
        if (aEl.closest('[class*="thinking"], [class*="reasoning"]')) continue;
        const tc = aEl.closest('[data-toolcall-type]');
        if (tc && tc.getAttribute('data-toolcall-type') !== 'finish') continue;
        const href = (aEl.getAttribute('href') || '').trim();
        if (!/^(?:computer|file):\/\//i.test(href) && !/^[A-Za-z]:[\\/]/.test(href)) continue;
        const lp = normalizeLocalPath(href);
        if (isAbsFilePath(lp)) addSig('f:' + lp.replace(/\\/g, '/').toLowerCase());
      }
      // 2) Finish card artifact file items (PDF, docs, archives, etc.).
      for (const item of last.querySelectorAll('.core-finish-card__artifact-file-item')) {
        const titled = item.querySelector('.core-finish-card__artifact-file-name[title], .core-finish-card__artifact-file-content[title], [title]');
        const rawPath = titled ? (titled.getAttribute('title') || '').trim() : '';
        const lp = normalizeLocalPath(rawPath);
        if (isAbsFilePath(lp)) addSig('f:' + lp.replace(/\\/g, '/').toLowerCase());
      }
      // 3) Rendered images.
      for (const img of last.querySelectorAll('img')) {
        if (img.closest('[data-item-type="turn:assistant-avatar"], [data-item-type="widget:action-bar"], .agent-avatar')) continue;
        const w = img.naturalWidth || img.width || 0;
        const h = img.naturalHeight || img.height || 0;
        if (w >= 48 && h >= 48 && img.src) {
          addSig('i:' + img.src.slice(0, 140));
        }
      }
      lastAttachSig = attachSigs.join('\n');
    }
  }

  const waitingQuestion = hasQuestionPanel && questions.length > 0 && !areaBusy;
  const isStreaming = !waitingQuestion && (areaBusy || (isActiveVisible && !!stopBtn) || (recvCount > 0 && !lastHasCopy));

  return {
    href: location.href || '',
    title: document.title || '',
    sessionID,
    activeSessionID,
    lockedMatched,
    isActiveVisible,
    hasEditor: !!editor,
    editorText: editor ? (editor.innerText || '').trim() : '',
    sendBtnPresent: !!sendBtn,
    sendBtnDisabled: !!(sendBtn && (sendBtn.disabled || sendBtn.classList.contains('disabled') || sendBtn.getAttribute('aria-disabled') === 'true')),
    hasQuestionPanel,
    questions,
    isStreaming,
    sendCount,
    recvCount,
    attachCount,
    lastMsgID,
    lastText,
    lastHasCopy,
    lastAttachSig
  };
})()`, string(lockedJSON))
}

func buildTraeExtractAttachmentsJS(sessionID string) string {
	sidJSON, _ := json.Marshal(strings.TrimSpace(sessionID))
	return fmt.Sprintf(`(async () => {
  const targetSID = %s;
  const sessions = [...document.querySelectorAll('.ai-chat.chat-session[data-session-id]')];
  let scopeSession = sessions.find(s => (s.getAttribute('data-session-id') || '').trim() === targetSID);
  if (!scopeSession) {
    scopeSession = sessions.find(s => {
      try { const cs = getComputedStyle(s); return cs.display !== 'none' && cs.visibility !== 'hidden'; } catch { return false; }
    });
  }
  if (!scopeSession) return [];
  const recvs = [...scopeSession.querySelectorAll('.turn__agent-message[data-role="assistant"]')];
  const last = recvs[recvs.length - 1];
  if (!last) return [];

  const out = [];
  const seen = new Set();
  const seenPaths = new Set();
  const seenNames = new Set();

  function normalizeLocalPath(raw) {
    let s = String(raw || '').trim();
    if (!s) return '';
    s = s.replace(/^(?:computer|file):\/\//i, '');
    const qIdx = s.search(/[?#]/);
    if (qIdx >= 0) s = s.slice(0, qIdx);
    try { s = decodeURIComponent(s); } catch {}
    if (/^\/[A-Za-z]:/.test(s)) s = s.slice(1);
    return s.trim();
  }

  function isAbsFilePath(p) {
    return /^[A-Za-z]:[\\/]/.test(p) || p.startsWith('/');
  }

  function pushLocalFile(lp) {
    if (!isAbsFilePath(lp)) return;
    const normKey = lp.replace(/\\/g, '/').toLowerCase();
    if (seenPaths.has(normKey)) return;
    seenPaths.add(normKey);
    const base = normKey.split('/').pop() || '';
    if (base) seenNames.add(base);
    out.push({ name: '', localPath: lp, b64: '' });
  }

  // 1) Inline local file links (computer:// / file:// / absolute path) inside visible reply / finish card.
  for (const aEl of last.querySelectorAll('a[href^="computer://"], a.markdown-file-link[href]')) {
    if (aEl.closest('[class*="thinking"], [class*="reasoning"]')) continue;
    const tc = aEl.closest('[data-toolcall-type]');
    if (tc && tc.getAttribute('data-toolcall-type') !== 'finish') continue;
    const href = (aEl.getAttribute('href') || '').trim();
    if (!/^(?:computer|file):\/\//i.test(href) && !/^[A-Za-z]:[\\/]/.test(href)) continue;
    pushLocalFile(normalizeLocalPath(href));
  }

  // 2) Finish card artifact file cards (carries exact absolute path in title attribute).
  for (const item of last.querySelectorAll('.core-finish-card__artifact-file-item')) {
    const titled = item.querySelector('.core-finish-card__artifact-file-name[title], .core-finish-card__artifact-file-content[title], [title]');
    const rawPath = titled ? (titled.getAttribute('title') || '').trim() : '';
    pushLocalFile(normalizeLocalPath(rawPath));
  }

  function bytesToB64(buf) {
    const bytes = new Uint8Array(buf);
    const chunk = 0x8000;
    let bin = '';
    for (let i = 0; i < bytes.length; i += chunk) {
      bin += String.fromCharCode.apply(null, bytes.subarray(i, i + chunk));
    }
    return btoa(bin);
  }

  function extFromMime(m) {
    const low = (m || '').toLowerCase();
    if (low.includes('png')) return '.png';
    if (low.includes('jpeg') || low.includes('jpg')) return '.jpg';
    if (low.includes('webp')) return '.webp';
    if (low.includes('gif')) return '.gif';
    if (low.includes('svg')) return '.svg';
    return '.png';
  }

  let imgIdx = 0;
  for (const img of last.querySelectorAll('img')) {
    if (img.closest('[data-item-type="turn:assistant-avatar"], [data-item-type="widget:action-bar"], .agent-avatar')) continue;
    const w = img.naturalWidth || img.width || 0;
    const h = img.naturalHeight || img.height || 0;
    if (w < 48 || h < 48 || !img.src || seen.has(img.src)) continue;
    seen.add(img.src);

    if (img.src.startsWith('file://') || img.src.startsWith('computer://')) {
      try {
        pushLocalFile(normalizeLocalPath(img.src));
      } catch {}
      continue;
    }

    // Avoid duplicating an image already captured directly via computer:// or artifact card.
    try {
      const decSrc = decodeURIComponent(img.src).replace(/\\/g, '/').toLowerCase();
      let dupLocal = false;
      for (const pKey of seenPaths) {
        if (decSrc.includes(pKey)) { dupLocal = true; break; }
      }
      if (!dupLocal && img.alt && seenNames.has(img.alt.trim().toLowerCase())) {
        dupLocal = true;
      }
      if (dupLocal) continue;
    } catch {}

    imgIdx++;
    try {
      const resp = await fetch(img.src);
      if (resp.ok) {
        const buf = await resp.arrayBuffer();
        if (buf.byteLength > 0 && buf.byteLength <= 20 * 1024 * 1024) {
          const ct = resp.headers.get('content-type') || '';
          let name = (img.alt || '').trim();
          if (!name || !/\.[a-z0-9]{2,5}$/i.test(name)) {
            name = 'trae_image_' + imgIdx + extFromMime(ct || img.src.slice(0, 64));
          }
          out.push({ name, localPath: '', b64: bytesToB64(buf) });
          continue;
        }
      }
    } catch {}

    try {
      const c = document.createElement('canvas');
      c.width = img.naturalWidth || w;
      c.height = img.naturalHeight || h;
      const ctx2d = c.getContext('2d');
      if (ctx2d) {
        ctx2d.drawImage(img, 0, 0);
        const dataUrl = c.toDataURL('image/png');
        const idx = dataUrl.indexOf(',');
        if (idx > 0) {
          out.push({ name: 'trae_image_' + imgIdx + '.png', localPath: '', b64: dataUrl.slice(idx + 1) });
        }
      }
    } catch {}
  }

  return out;
})()`, string(sidJSON))
}

type traeQuestionOption struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Description string `json:"description"`
	IsOther     bool   `json:"isOther"`
}

type traeQuestion struct {
	ID      string               `json:"id"`
	Type    string               `json:"type"`
	Title   string               `json:"title"`
	Options []traeQuestionOption `json:"options"`
}

type traeDOMState struct {
	Href             string         `json:"href"`
	Title            string         `json:"title"`
	SessionID        string         `json:"sessionID"`
	ActiveSessionID  string         `json:"activeSessionID"`
	LockedMatched    bool           `json:"lockedMatched"`
	IsActiveVisible  bool           `json:"isActiveVisible"`
	HasEditor        bool           `json:"hasEditor"`
	EditorText       string         `json:"editorText"`
	SendBtnPresent   bool           `json:"sendBtnPresent"`
	SendBtnDisabled  bool           `json:"sendBtnDisabled"`
	HasQuestionPanel bool           `json:"hasQuestionPanel"`
	Questions        []traeQuestion `json:"questions"`
	IsStreaming      bool           `json:"isStreaming"`
	SendCount        int            `json:"sendCount"`
	RecvCount        int            `json:"recvCount"`
	AttachCount      int            `json:"attachCount"`
	LastMsgID        string         `json:"lastMsgID"`
	LastText         string         `json:"lastText"`
	LastHasCopy      bool           `json:"lastHasCopy"`
	LastAttachSig    string         `json:"lastAttachSig"`
}

type traeExtractedAttachment struct {
	Name      string `json:"name"`
	LocalPath string `json:"localPath"`
	B64       string `json:"b64"`
}

// Adapter connects to a running Trae CN (SOLO / IDE) Electron shell over CDP.
type Adapter struct {
	hub      *core.Hub
	dataRoot string
	logger   *core.Logger
	cdpBase  string

	dispatchMu sync.Mutex
	sessionMu  sync.Mutex

	mu                    sync.Mutex
	active                bool
	stopCh                chan struct{}
	doneCh                chan struct{}
	session               *cdp.CDPSession
	connected             bool
	pageTitle             string
	pageURL               string
	currentSessionID      string
	lastActiveVisible     bool
	lastErr               string
	hasBaseline           bool
	baselineSessionID     string
	baselineSendCount     int
	baselineRecvCount     int
	baselineLastMsgID     string
	baselineLastText      string
	baselineLastAttachSig string
	awaitingReply         bool
	awaitingManualLocal   bool
	sawStreaming          bool
	candidateText         string
	candidateAttachSig    string
	stableTicks           int
	lastForwardedHash     string
}

func NewAdapter(hub *core.Hub, dataRoot string, logger *core.Logger, cdpBase string) *Adapter {
	if strings.TrimSpace(cdpBase) == "" {
		cdpBase = DefaultCDPBase
	}
	return &Adapter{
		hub:      hub,
		dataRoot: dataRoot,
		logger:   logger,
		cdpBase:  strings.TrimRight(strings.TrimSpace(cdpBase), "/"),
	}
}

func (a *Adapter) Name() string { return "trae_cn" }
func (a *Adapter) Mode() string { return "active_push" }

// IsTraeTargetURL reports whether a CDP page target URL is a Trae CN SOLO or IDE main window.
func IsTraeTargetURL(rawURL string) bool {
	low := strings.ToLower(strings.TrimSpace(rawURL))
	if low == "" || strings.Contains(low, "floating") {
		return false
	}
	return strings.Contains(low, "/solo/solo-lite.html") || strings.Contains(low, "/workbench/workbench.html")
}

func (a *Adapter) lockedSessionID() string {
	if a.hub == nil {
		return ""
	}
	return strings.TrimSpace(a.hub.LockedAgentSessionID())
}

func (a *Adapter) autoSwitchEnabled() bool {
	if a.hub == nil || a.hub.Store() == nil {
		return false
	}
	return a.hub.Store().State().TraeAutoSwitch
}

func (a *Adapter) Info() core.AdapterInfo {
	a.mu.Lock()
	defer a.mu.Unlock()
	detail := a.lastErr
	if a.connected {
		title := a.pageTitle
		if title == "" {
			title = "已连接 " + a.cdpBase
		}
		if locked := a.lockedSessionID(); locked != "" {
			if a.lastActiveVisible {
				detail = "已锁定 · " + title
			} else if a.autoSwitchEnabled() {
				detail = "已锁定（后台监听 · 发送时瞬切）"
			} else {
				detail = "已锁定（后台监听 · 切回后发送）"
			}
		} else {
			detail = title
		}
	} else if detail == "" {
		if a.active {
			detail = "等待连接 " + a.cdpBase + "（请用调试端口启动 Trae CN）"
		} else {
			detail = "未选中为当前目标（" + a.cdpBase + "）"
		}
	}
	return core.AdapterInfo{
		Name:      a.Name(),
		Label:     "Trae CN (SOLO CDP)",
		Mode:      a.Mode(),
		Connected: a.connected,
		Detail:    detail,
		SessionID: a.currentSessionID,
	}
}

func (a *Adapter) OnLockedSessionChanged(sessionID string) {
	a.mu.Lock()
	if sessionID != "" && a.baselineSessionID != sessionID {
		a.hasBaseline = false
		a.awaitingReply = false
		a.sawStreaming = false
		a.candidateText = ""
		a.candidateAttachSig = ""
		a.stableTicks = 0
	}
	a.mu.Unlock()
}

func (a *Adapter) Activate() {
	a.mu.Lock()
	if a.active {
		a.mu.Unlock()
		return
	}
	a.active = true
	a.stopCh = make(chan struct{})
	a.doneCh = make(chan struct{})
	stopCh := a.stopCh
	doneCh := a.doneCh
	a.mu.Unlock()

	if a.logger != nil {
		a.logger.Logf("adapter %s activated (cdp=%s)", a.Name(), a.cdpBase)
	}
	go a.watchLoop(stopCh, doneCh)
}

func (a *Adapter) Deactivate() {
	a.mu.Lock()
	if !a.active {
		a.mu.Unlock()
		return
	}
	a.active = false
	close(a.stopCh)
	doneCh := a.doneCh
	sess := a.session
	a.session = nil
	a.connected = false
	a.awaitingReply = false
	a.sawStreaming = false
	a.hasBaseline = false
	a.mu.Unlock()

	if sess != nil {
		sess.Close()
	}
	<-doneCh
	if a.logger != nil {
		a.logger.Logf("adapter %s deactivated", a.Name())
	}
}

func (a *Adapter) watchLoop(stopCh <-chan struct{}, doneCh chan struct{}) {
	defer close(doneCh)

	a.pollOnce()
	nextConnectAt := time.Now().Add(3 * time.Second)

	ticker := time.NewTicker(800 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-stopCh:
			return
		case <-ticker.C:
			a.mu.Lock()
			hasSess := a.session != nil && !a.session.IsClosed()
			a.mu.Unlock()
			if !hasSess && time.Now().Before(nextConnectAt) {
				continue
			}
			a.pollOnce()
			a.mu.Lock()
			stillClosed := a.session == nil || a.session.IsClosed()
			a.mu.Unlock()
			if stillClosed {
				nextConnectAt = time.Now().Add(3 * time.Second)
			}
		}
	}
}

func (a *Adapter) ensureSession(ctx context.Context) (*cdp.CDPSession, error) {
	a.sessionMu.Lock()
	defer a.sessionMu.Unlock()

	a.mu.Lock()
	if a.session != nil && !a.session.IsClosed() {
		sess := a.session
		a.mu.Unlock()
		return sess, nil
	}
	prevConn := a.connected
	a.mu.Unlock()

	targets, err := cdp.DiscoverCDPTargets(ctx, a.cdpBase)
	if err != nil {
		a.mu.Lock()
		a.connected = false
		a.lastErr = fmt.Sprintf("CDP 未就绪 (%s): %v", a.cdpBase, err)
		a.mu.Unlock()
		if prevConn && a.hub != nil {
			a.hub.BroadcastState()
		}
		return nil, err
	}

	var chosen *cdp.CDPTarget
	for i := range targets {
		t := targets[i]
		if t.Type != "page" || t.WebSocketDebuggerURL == "" || !IsTraeTargetURL(t.URL) {
			continue
		}
		// Prefer solo-lite.html first; fall back to workbench.html if no SOLO window exists.
		if strings.Contains(strings.ToLower(t.URL), "/solo/solo-lite.html") {
			cp := t
			chosen = &cp
			break
		}
		if chosen == nil {
			cp := t
			chosen = &cp
		}
	}
	if chosen == nil {
		err = fmt.Errorf("未找到 Trae CN 会话窗口 (%s)", a.cdpBase)
		a.mu.Lock()
		a.connected = false
		a.lastErr = err.Error()
		a.mu.Unlock()
		if prevConn && a.hub != nil {
			a.hub.BroadcastState()
		}
		return nil, err
	}

	sess, err := cdp.DialCDP(ctx, chosen.WebSocketDebuggerURL)
	if err != nil {
		a.mu.Lock()
		a.connected = false
		a.lastErr = fmt.Sprintf("CDP 连接失败: %v", err)
		a.mu.Unlock()
		if prevConn && a.hub != nil {
			a.hub.BroadcastState()
		}
		return nil, err
	}

	a.mu.Lock()
	if a.session != nil && !a.session.IsClosed() {
		a.session.Close()
	}
	a.session = sess
	a.connected = true
	a.pageTitle = chosen.Title
	a.pageURL = chosen.URL
	a.lastErr = ""
	a.mu.Unlock()

	if a.logger != nil {
		a.logger.Logf("trae_cn CDP connected: %s (%s)", chosen.Title, chosen.URL)
	}
	if !prevConn && a.hub != nil {
		a.hub.BroadcastState()
	}
	return sess, nil
}

func (a *Adapter) dropSession(sess *cdp.CDPSession, reason string) {
	if sess != nil {
		sess.Close()
	}
	a.mu.Lock()
	wasConn := a.connected
	if a.session == sess {
		a.session = nil
	}
	a.connected = false
	a.lastErr = reason
	a.mu.Unlock()

	if wasConn {
		if a.logger != nil {
			a.logger.Logf("trae_cn CDP disconnected: %s", reason)
		}
		if a.hub != nil {
			a.hub.BroadcastState()
		}
	}
}

func (a *Adapter) readDOMState(ctx context.Context, sess *cdp.CDPSession, lockedID string) (traeDOMState, error) {
	var st traeDOMState
	if err := sess.Eval(ctx, buildTraeStateJS(lockedID), &st); err != nil {
		return st, err
	}
	return st, nil
}

type pollDecision struct {
	replyToForward        string
	forwardHasAttachments bool
	forwardSessionID      string
	fromManualLocal       bool
	stateChanged          bool
	lockedBecameVisible   bool
}

func formatTraeQuestions(qs []traeQuestion) string {
	if len(qs) == 0 {
		return ""
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "【中转桥 问题选择器 · 本地 Trae · 共 %d 题，等待回复】\n", len(qs))
	sb.WriteString("（回复格式提示：请按题号每题一行作答，如 `Q1: 1` 换行 `Q2: 2`；多选写 `Q1: 1,2`；跳过某题写 `Q1: 跳过`；全部跳过直接回复 `跳过`；自定义回答写 `Q1: 你的说明`）\n")
	for i, q := range qs {
		kind := "单选"
		if strings.Contains(strings.ToLower(q.Type), "multi") {
			kind = "多选"
		}
		fmt.Fprintf(&sb, "\nQ%d（%s）：%s\n", i+1, kind, strings.TrimSpace(q.Title))
		for j, opt := range q.Options {
			lbl := strings.TrimSpace(opt.Label)
			desc := strings.TrimSpace(opt.Description)
			if opt.IsOther {
				if lbl == "" {
					lbl = "其他"
				}
				fmt.Fprintf(&sb, "  %d. %s（可填写自定义说明）\n", j+1, lbl)
			} else if desc != "" {
				fmt.Fprintf(&sb, "  %d. %s — %s\n", j+1, lbl, desc)
			} else {
				fmt.Fprintf(&sb, "  %d. %s\n", j+1, lbl)
			}
		}
	}
	return strings.TrimSpace(sb.String())
}

func composeEffectiveReplyText(st traeDOMState) string {
	base := strings.TrimSpace(st.LastText)
	if !st.HasQuestionPanel || len(st.Questions) == 0 {
		return base
	}
	qBlock := formatTraeQuestions(st.Questions)
	if base == "" {
		return qBlock
	}
	return base + "\n\n---\n" + qBlock
}

func (a *Adapter) reconcileDOMStateLocked(st traeDOMState, lockedID string) pollDecision {
	var dec pollDecision
	if st.Href != "" {
		a.pageURL = st.Href
	}
	if st.Title != "" {
		a.pageTitle = st.Title
	}

	prevVis := a.lastActiveVisible
	a.lastActiveVisible = st.IsActiveVisible
	if lockedID != "" && prevVis != st.IsActiveVisible {
		dec.stateChanged = true
		if st.IsActiveVisible && !prevVis {
			dec.lockedBecameVisible = true
		}
	}

	effectiveSID := st.SessionID
	if effectiveSID == "" {
		effectiveSID = st.ActiveSessionID
	}
	if a.currentSessionID != effectiveSID {
		a.currentSessionID = effectiveSID
		dec.stateChanged = true
	}

	// In locked mode, if the locked session is not currently mounted/cached in Trae DOM, hold without clobbering baseline.
	if lockedID != "" && !st.LockedMatched {
		return dec
	}
	if st.SessionID == "" {
		return dec
	}

	effectiveText := composeEffectiveReplyText(st)
	readyForForward := (st.LastHasCopy || (st.HasQuestionPanel && len(st.Questions) > 0)) && !st.IsStreaming

	if !a.hasBaseline {
		if st.RecvCount == 0 && st.SendCount == 0 {
			return dec
		}
		a.hasBaseline = true
		a.baselineSessionID = st.SessionID
		a.baselineSendCount = st.SendCount
		a.baselineRecvCount = st.RecvCount
		a.baselineLastMsgID = st.LastMsgID
		a.baselineLastText = effectiveText
		a.baselineLastAttachSig = st.LastAttachSig
		a.candidateText = ""
		a.candidateAttachSig = ""
		a.stableTicks = 0
		a.sawStreaming = false
		return dec
	}

	if st.SessionID != a.baselineSessionID {
		a.awaitingReply = false
		a.awaitingManualLocal = false
		a.sawStreaming = false
		a.candidateText = ""
		a.candidateAttachSig = ""
		a.stableTicks = 0
		if st.RecvCount == 0 && st.SendCount == 0 {
			a.hasBaseline = false
			a.baselineSessionID = st.SessionID
			return dec
		}
		a.baselineSessionID = st.SessionID
		a.baselineSendCount = st.SendCount
		a.baselineRecvCount = st.RecvCount
		a.baselineLastMsgID = st.LastMsgID
		a.baselineLastText = effectiveText
		a.baselineLastAttachSig = st.LastAttachSig
		return dec
	}

	msgIDChanged := st.LastMsgID != "" && a.baselineLastMsgID != "" && st.LastMsgID != a.baselineLastMsgID
	contentChanged := msgIDChanged ||
		(effectiveText != "" && effectiveText != a.baselineLastText) ||
		(st.LastAttachSig != "" && st.LastAttachSig != a.baselineLastAttachSig)
	if st.RecvCount > 0 && (contentChanged || st.IsStreaming || (a.awaitingReply && st.RecvCount > a.baselineRecvCount)) {
		a.sawStreaming = true
	}
	isNewReply := (st.RecvCount > 0 && contentChanged) ||
		(st.RecvCount > a.baselineRecvCount && (a.awaitingReply || a.sawStreaming))
	if !isNewReply && st.RecvCount > a.baselineRecvCount && !contentChanged && !a.awaitingReply && !a.sawStreaming {
		a.baselineSendCount = st.SendCount
		a.baselineRecvCount = st.RecvCount
	}

	if isNewReply && readyForForward && (effectiveText != "" || st.LastAttachSig != "") {
		if effectiveText == a.candidateText && st.LastAttachSig == a.candidateAttachSig {
			a.stableTicks++
		} else {
			a.candidateText = effectiveText
			a.candidateAttachSig = st.LastAttachSig
			a.stableTicks = 1
		}
		if a.stableTicks >= 2 {
			hash := core.Sha256Hex([]byte(st.SessionID + "|" + st.LastMsgID + "|" + effectiveText + "|" + st.LastAttachSig))
			wasManual := a.awaitingManualLocal
			a.awaitingReply = false
			a.awaitingManualLocal = false
			a.sawStreaming = false
			a.baselineSendCount = st.SendCount
			a.baselineRecvCount = st.RecvCount
			a.baselineLastMsgID = st.LastMsgID
			a.baselineLastText = effectiveText
			a.baselineLastAttachSig = st.LastAttachSig
			a.candidateText = ""
			a.candidateAttachSig = ""
			a.stableTicks = 0
			if hash != a.lastForwardedHash {
				a.lastForwardedHash = hash
				dec.replyToForward = effectiveText
				dec.forwardHasAttachments = st.LastAttachSig != ""
				dec.forwardSessionID = st.SessionID
				dec.fromManualLocal = wasManual
			}
		}
	} else {
		a.candidateText = ""
		a.candidateAttachSig = ""
		a.stableTicks = 0
	}
	return dec
}

func (a *Adapter) pollOnce() {
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()

	sess, err := a.ensureSession(ctx)
	if err != nil {
		return
	}
	lockedID := a.lockedSessionID()
	st, err := a.readDOMState(ctx, sess, lockedID)
	if err != nil {
		a.dropSession(sess, err.Error())
		return
	}

	a.mu.Lock()
	dec := a.reconcileDOMStateLocked(st, lockedID)
	a.mu.Unlock()

	if dec.lockedBecameVisible && a.hub != nil {
		a.hub.TriggerInbound()
	}

	if (dec.replyToForward != "" || dec.forwardHasAttachments) && a.hub != nil {
		var attachments []core.AdapterAttachment
		if dec.forwardHasAttachments {
			extCtx, extCancel := context.WithTimeout(context.Background(), 15*time.Second)
			attachments = a.extractLastAttachments(extCtx, sess, dec.forwardSessionID)
			extCancel()
		}
		if a.hub.Store().State().Bridging {
			if dec.forwardHasAttachments {
				a.hub.EnqueueAdapterReplyWithAttachments(a.Name(), dec.replyToForward, attachments)
			} else {
				a.hub.EnqueueAdapterReply(a.Name(), dec.replyToForward, nil)
			}
		} else if dec.fromManualLocal {
			a.hub.RecordLocalTestReply(a.Name(), dec.replyToForward, attachments)
		} else if a.logger != nil {
			a.logger.Logf("trae_cn reply completed while bridging paused; skipped outbox")
		}
	} else if dec.stateChanged && a.hub != nil {
		a.hub.BroadcastState()
	}
}

func (a *Adapter) extractLastAttachments(ctx context.Context, sess *cdp.CDPSession, sessionID string) []core.AdapterAttachment {
	var items []traeExtractedAttachment
	if err := sess.Eval(ctx, buildTraeExtractAttachmentsJS(sessionID), &items); err != nil {
		if a.logger != nil {
			a.logger.Logf("WARN: trae_cn attachment extraction failed: %v", err)
		}
		return nil
	}
	out := make([]core.AdapterAttachment, 0, len(items))
	seenLocal := make(map[string]bool)
	for _, it := range items {
		if it.LocalPath != "" {
			lp := filepath.Clean(filepath.FromSlash(strings.TrimSpace(it.LocalPath)))
			key := strings.ToLower(lp)
			if seenLocal[key] {
				continue
			}
			info, err := os.Stat(lp)
			if err != nil || info.IsDir() {
				if a.logger != nil {
					a.logger.Logf("WARN: trae_cn local attachment skipped (%s): %v", lp, err)
				}
				continue
			}
			if info.Size() <= 0 || info.Size() > 50*1024*1024 {
				if a.logger != nil {
					a.logger.Logf("WARN: trae_cn local attachment size out of range (%s, %d bytes)", lp, info.Size())
				}
				continue
			}
			seenLocal[key] = true
			baseName := filepath.Base(lp)
			name := strings.TrimSpace(it.Name)
			if name == "" || filepath.Ext(name) == "" {
				name = baseName
			}
			out = append(out, core.AdapterAttachment{
				Name:      name,
				LocalPath: lp,
			})
			continue
		}
		if it.B64 != "" {
			raw, err := base64.StdEncoding.DecodeString(it.B64)
			if err != nil || len(raw) == 0 {
				continue
			}
			out = append(out, core.AdapterAttachment{
				Name: it.Name,
				Data: raw,
			})
		}
	}
	return out
}

func (a *Adapter) switchToSession(ctx context.Context, sess *cdp.CDPSession, targetSessionID string) (bool, error) {
	sid := strings.TrimSpace(targetSessionID)
	if sid == "" {
		return false, nil
	}
	sidJSON, _ := json.Marshal(sid)
	var clicked bool
	err := sess.Eval(ctx, fmt.Sprintf(`(() => {
	  const sid = %s;
	  const candidates = [
	    document.querySelector('.task-list-row-wrapper[data-session-id="' + sid + '"]'),
	    ...document.querySelectorAll('[data-session-id="' + sid + '"]')
	  ].filter(Boolean);
	  const row = candidates.find(el => {
	    if (el.classList.contains('chat-session') || el.classList.contains('virtualized-message-list-view')) return false;
	    if (el.closest('.ai-chat.chat-session')) return false;
	    return true;
	  });
	  if (!row) return false;
	  try { row.scrollIntoView({ block: 'nearest' }); } catch {}
	  row.click();
	  return true;
	})()`, string(sidJSON)), &clicked)
	if err != nil {
		return false, err
	}
	if !clicked {
		return false, nil
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		st, stErr := a.readDOMState(ctx, sess, sid)
		if stErr == nil && st.ActiveSessionID == sid && st.IsActiveVisible {
			return true, nil
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(120 * time.Millisecond):
		}
	}
	return false, nil
}

// Dispatch pushes an inbound Web AI message (+ attachments) into Trae CN SOLO's active or locked session.
func (a *Adapter) Dispatch(ctx context.Context, msg *core.Message) error {
	a.dispatchMu.Lock()
	defer a.dispatchMu.Unlock()

	sess, err := a.ensureSession(ctx)
	if err != nil {
		return err
	}

	lockedID := a.lockedSessionID()

	pre, err := a.readDOMState(ctx, sess, lockedID)
	if err != nil {
		a.dropSession(sess, err.Error())
		return err
	}

	// Handle locked session when the user is currently viewing another Trae task.
	if lockedID != "" && !pre.IsActiveVisible {
		if !a.autoSwitchEnabled() {
			return fmt.Errorf("%w: 当前窗口不在已锁定会话，待切回后自动发送", core.ErrAdapterHold)
		}
		// Draft protection: never interrupt if the user is actively typing in another session's editor.
		if pre.HasEditor && strings.TrimSpace(pre.EditorText) != "" {
			return fmt.Errorf("%w: 当前其他会话输入框有未发草稿，暂缓瞬切", core.ErrAdapterHold)
		}
		restoreSID := strings.TrimSpace(pre.ActiveSessionID)
		switched, swErr := a.switchToSession(ctx, sess, lockedID)
		if swErr != nil {
			a.dropSession(sess, swErr.Error())
			return swErr
		}
		if !switched {
			return fmt.Errorf("%w: 未能在侧边栏切到已锁定会话 (%s)", core.ErrAdapterHold, lockedID)
		}
		if a.logger != nil {
			a.logger.Logf("trae_cn auto-switched -> locked session %s (will restore %s)", lockedID, restoreSID)
		}
		if restoreSID != "" && restoreSID != lockedID {
			defer func() {
				time.Sleep(250 * time.Millisecond)
				rCtx, rCancel := context.WithTimeout(context.Background(), 4*time.Second)
				defer rCancel()
				if ok, rErr := a.switchToSession(rCtx, sess, restoreSID); rErr == nil && ok && a.logger != nil {
					a.logger.Logf("trae_cn restored previous session %s", restoreSID)
				}
			}()
		}
	}

	// Wait if Trae CN is currently streaming on the target session.
	waitDeadline := time.Now().Add(20 * time.Second)
	for {
		pre, err = a.readDOMState(ctx, sess, lockedID)
		if err != nil {
			a.dropSession(sess, err.Error())
			return err
		}
		if lockedID != "" && !pre.IsActiveVisible {
			return fmt.Errorf("%w: 已锁定会话在发送前切走，待切回后重试", core.ErrAdapterHold)
		}
		if !pre.IsStreaming || time.Now().After(waitDeadline) {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}

	if pre.HasQuestionPanel && len(pre.Questions) > 0 {
		return a.answerQuestionPanel(ctx, sess, lockedID, pre, msg)
	}

	if !pre.HasEditor {
		return errors.New("trae_cn chat input editor not found")
	}

	// Attach inbound files directly onto Trae's native <input type="file" multiple>.
	if len(msg.Files) > 0 {
		fullPaths := make([]string, 0, len(msg.Files))
		for _, fname := range msg.Files {
			safe := core.SafeName(fname)
			fullPath := filepath.Join(a.dataRoot, "inbox", msg.ID, "files", safe)
			if _, statErr := os.Stat(fullPath); statErr != nil {
				return fmt.Errorf("missing attachment %s: %w", safe, statErr)
			}
			fullPaths = append(fullPaths, fullPath)
		}
		beforeAttach := pre.AttachCount
		if err := sess.SetFileInputFiles(ctx, `input[type="file"]`, fullPaths); err != nil {
			return fmt.Errorf("set file input failed: %w", err)
		}
		attachDeadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(attachDeadline) {
			stNow, stErr := a.readDOMState(ctx, sess, lockedID)
			if stErr == nil && stNow.AttachCount > beforeAttach {
				break
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(200 * time.Millisecond):
			}
		}
	}

	// Focus Lexical editor and insert prompt text.
	var focused bool
	if err := sess.Eval(ctx, `(() => {
	  const ed = document.querySelector('.chat-input-v2-input-box-editable');
	  if (!ed) return false;
	  ed.focus();
	  const sel = window.getSelection();
	  if (sel) {
	    const r = document.createRange();
	    r.selectNodeContents(ed);
	    r.collapse(false);
	    sel.removeAllRanges();
	    sel.addRange(r);
	  }
	  return true;
	})()`, &focused); err != nil {
		a.dropSession(sess, err.Error())
		return err
	}
	if !focused {
		return errors.New("failed to focus trae_cn editor")
	}

	if strings.TrimSpace(msg.Text) != "" {
		if err := sess.InsertText(ctx, msg.Text); err != nil {
			a.dropSession(sess, err.Error())
			return err
		}
	}

	// Snapshot baseline BEFORE clicking send.
	a.mu.Lock()
	a.hasBaseline = true
	a.baselineSessionID = pre.SessionID
	a.baselineSendCount = pre.SendCount
	a.baselineRecvCount = pre.RecvCount
	a.baselineLastMsgID = pre.LastMsgID
	a.baselineLastText = composeEffectiveReplyText(pre)
	a.baselineLastAttachSig = pre.LastAttachSig
	a.candidateText = ""
	a.candidateAttachSig = ""
	a.stableTicks = 0
	a.sawStreaming = false
	a.awaitingReply = true
	a.awaitingManualLocal = msg.Source == "desktop-workbench"
	a.mu.Unlock()

	resetAwait := func() {
		a.mu.Lock()
		a.awaitingReply = false
		a.awaitingManualLocal = false
		a.sawStreaming = false
		a.mu.Unlock()
	}

	btnDeadline := time.Now().Add(4 * time.Second)
	clicked := false
	for time.Now().Before(btnDeadline) {
		var res struct {
			Found    bool `json:"found"`
			Disabled bool `json:"disabled"`
			Clicked  bool `json:"clicked"`
		}
		err := sess.Eval(ctx, `(() => {
		  const btn = document.querySelector('.chat-input-v2-send-button');
		  if (!btn) return {found: false, disabled: true, clicked: false};
		  const dis = !!(btn.disabled || btn.classList.contains('disabled') || btn.getAttribute('aria-disabled') === 'true');
		  if (dis) return {found: true, disabled: true, clicked: false};
		  btn.click();
		  return {found: true, disabled: false, clicked: true};
		})()`, &res)
		if err != nil {
			resetAwait()
			a.dropSession(sess, err.Error())
			return err
		}
		if res.Clicked {
			clicked = true
			break
		}
		select {
		case <-ctx.Done():
			resetAwait()
			return ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
	}
	if !clicked {
		resetAwait()
		return errors.New("trae_cn send button did not become clickable")
	}

	verifyDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(verifyDeadline) {
		after, err := a.readDOMState(ctx, sess, lockedID)
		if err != nil {
			return nil
		}
		if after.SendCount > pre.SendCount || after.IsStreaming || (after.EditorText == "" && after.SendBtnDisabled) {
			if a.logger != nil {
				a.logger.Logf("trae_cn dispatched msg %s (chars=%d, files=%d)", msg.ID, len([]rune(msg.Text)), len(msg.Files))
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}

	resetAwait()
	return errors.New("trae_cn message send confirmation timed out")
}

type questionAnswer struct {
	Skip          bool
	OptionIndices []int // 1-based option indices
	CustomText    string
}

var (
	reQMarker       = regexp.MustCompile(`(?i)(?:^|[\r\n\s,，、;；/]+)(?:[-*•][\t ]*)?(?:\*\*|__)?(?:Q[\t ]*(\d+)|第[\t ]*(\d+)[\t ]*题)(?:\*\*|__)?[\t ]*[:：\.、\)\-—][\t ]*`)
	reBareNumLine   = regexp.MustCompile(`^\s*(?:[-*•]\s*)?(\d+)\s*[:：\.、\)]\s*(.+)$`)
	reGlobalSkip    = regexp.MustCompile(`(?i)^(?:跳过|全部跳过|全跳过|都不选|skip|skip\s+all)$`)
	reSingleSkip    = regexp.MustCompile(`(?i)^(?:跳过|不选|略过|忽略|skip|none|pass)$`)
	reOtherPrefix   = regexp.MustCompile(`(?i)^(?:其他|其它|other)\s*[:：\-—]?\s*(.+)$`)
	reOptionPrefix  = regexp.MustCompile(`(?i)^(?:选择|选项|选|option|#)\s*`)
	reMultiNumsOnly = regexp.MustCompile(`^(\d+)(?:\s*(?:[,，、/&+]|和|与|以及|\s)\s*(\d+))*\s*$`)
	reSingleNumLead = regexp.MustCompile(`^(\d+)(?:$|\s*(?:[\.\)）]|[:：\-—（\(]|$))`)
	reTrailingPunct = regexp.MustCompile(`[。！!.,，;；\s]+$`)
)

func capRunes(s string, max int) string {
	s = strings.TrimSpace(s)
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return strings.TrimSpace(string(r[:max]))
}

func cleanAnswerSegment(s string) string {
	s = strings.TrimSpace(s)
	s = strings.Trim(s, "`")
	s = strings.TrimSpace(s)
	// Strip surrounding markdown bold markers if the whole segment is wrapped.
	if strings.HasPrefix(s, "**") && strings.HasSuffix(s, "**") && len(s) > 4 {
		s = strings.TrimSpace(s[2 : len(s)-2])
	}
	return s
}

func firstNonEmptyLine(s string) string {
	for _, ln := range strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n") {
		if t := strings.TrimSpace(ln); t != "" {
			return t
		}
	}
	return ""
}

func parseSingleQuestionAnswer(seg string, q traeQuestion) questionAnswer {
	seg = cleanAnswerSegment(seg)
	if seg == "" {
		return questionAnswer{Skip: true}
	}

	first := cleanAnswerSegment(firstNonEmptyLine(seg))
	firstClean := strings.TrimSpace(reTrailingPunct.ReplaceAllString(first, ""))
	if reSingleSkip.MatchString(firstClean) {
		return questionAnswer{Skip: true}
	}

	otherIdx := 0
	for i, opt := range q.Options {
		if opt.IsOther {
			otherIdx = i + 1
			break
		}
	}

	// Explicit "其他: xxx"
	if m := reOtherPrefix.FindStringSubmatch(seg); len(m) == 2 {
		if custom := capRunes(m[1], 490); custom != "" {
			return questionAnswer{CustomText: custom}
		}
	}

	isMulti := strings.Contains(strings.ToLower(q.Type), "multi")
	normFirst := strings.TrimSpace(reOptionPrefix.ReplaceAllString(firstClean, ""))

	// Explicit "<otherIdx>: custom text" (e.g. "4: 使用 SQLite")
	if otherIdx > 0 {
		otherPrefixRe := regexp.MustCompile(fmt.Sprintf(`^%d\s*[:：\-—\s]+\s*(.+)$`, otherIdx))
		if m := otherPrefixRe.FindStringSubmatch(normFirst); len(m) == 2 {
			tail := strings.TrimSpace(m[1])
			if tail != "" && !reMultiNumsOnly.MatchString(tail) {
				// Use full seg minus leading "<otherIdx>[:：-]" to preserve multi-line custom text.
				fullTail := strings.TrimSpace(otherPrefixRe.ReplaceAllString(strings.TrimSpace(reOptionPrefix.ReplaceAllString(seg, "")), "$1"))
				if fullTail == "" {
					fullTail = tail
				}
				return questionAnswer{CustomText: capRunes(fullTail, 490)}
			}
		}
	}

	// Numeric option selection(s).
	if isMulti {
		// Strip optional parenthetical comments like "(IM 机器人)" before parsing list of numbers.
		noParen := regexp.MustCompile(`[（\(][^）\)]*[）\)]`).ReplaceAllString(normFirst, " ")
		noParen = strings.TrimSpace(reTrailingPunct.ReplaceAllString(noParen, ""))
		if reMultiNumsOnly.MatchString(noParen) {
			numRe := regexp.MustCompile(`\d+`)
			seen := make(map[int]bool)
			var indices []int
			for _, tok := range numRe.FindAllString(noParen, -1) {
				n, err := strconv.Atoi(tok)
				if err != nil || n < 1 || n > len(q.Options) || n == otherIdx || seen[n] {
					continue
				}
				seen[n] = true
				indices = append(indices, n)
			}
			if len(indices) > 0 {
				return questionAnswer{OptionIndices: indices}
			}
		}
	} else {
		if m := reSingleNumLead.FindStringSubmatch(normFirst); len(m) == 2 {
			n, err := strconv.Atoi(m[1])
			if err == nil && n >= 1 && n <= len(q.Options) && n != otherIdx {
				return questionAnswer{OptionIndices: []int{n}}
			}
		}
		// Also accept "<n> <matching option label>" (e.g. "1 IM 机器人中转")
		if sp := strings.IndexAny(normFirst, " \t"); sp > 0 {
			if n, err := strconv.Atoi(normFirst[:sp]); err == nil && n >= 1 && n <= len(q.Options) && n != otherIdx {
				rest := strings.ToLower(strings.TrimSpace(normFirst[sp+1:]))
				lbl := strings.ToLower(strings.TrimSpace(q.Options[n-1].Label))
				if lbl != "" && (strings.Contains(rest, lbl) || strings.Contains(lbl, rest)) {
					return questionAnswer{OptionIndices: []int{n}}
				}
			}
		}
	}

	// Option label matching (case-insensitive) against non-other options.
	lowerFirst := strings.ToLower(firstClean)
	if isMulti {
		var matched []int
		for i, opt := range q.Options {
			if opt.IsOther {
				continue
			}
			lbl := strings.ToLower(strings.TrimSpace(opt.Label))
			if len([]rune(lbl)) >= 2 && strings.Contains(lowerFirst, lbl) {
				matched = append(matched, i+1)
			}
		}
		if len(matched) > 0 {
			return questionAnswer{OptionIndices: matched}
		}
	} else {
		bestIdx := 0
		bestLen := 0
		for i, opt := range q.Options {
			if opt.IsOther {
				continue
			}
			lbl := strings.ToLower(strings.TrimSpace(opt.Label))
			if len([]rune(lbl)) < 2 {
				continue
			}
			if lowerFirst == lbl || strings.Contains(lowerFirst, lbl) || (len([]rune(lowerFirst)) >= 3 && strings.Contains(lbl, lowerFirst)) {
				if len(lbl) > bestLen {
					bestLen = len(lbl)
					bestIdx = i + 1
				}
			}
		}
		if bestIdx > 0 {
			return questionAnswer{OptionIndices: []int{bestIdx}}
		}
	}

	return questionAnswer{CustomText: capRunes(seg, 490)}
}

func parseQuestionAnswers(text string, qs []traeQuestion) []questionAnswer {
	n := len(qs)
	if n == 0 {
		return nil
	}
	answers := make([]questionAnswer, n)
	for i := range answers {
		answers[i] = questionAnswer{Skip: true}
	}

	trimmed := strings.TrimSpace(strings.ReplaceAll(text, "\r\n", "\n"))
	if trimmed == "" {
		return answers
	}

	// 1. Explicit Q1:/第1题: markers (supports newline, space, comma, 、, ;, and / between markers; both : and ：).
	matches := reQMarker.FindAllStringSubmatchIndex(trimmed, -1)
	if len(matches) > 0 {
		type sliceSpan struct {
			qIdx  int
			start int
			end   int
		}
		var spans []sliceSpan
		for i, loc := range matches {
			numStr := ""
			if loc[2] >= 0 && loc[3] > loc[2] {
				numStr = trimmed[loc[2]:loc[3]]
			} else if loc[4] >= 0 && loc[5] > loc[4] {
				numStr = trimmed[loc[4]:loc[5]]
			}
			qNum, err := strconv.Atoi(numStr)
			if err != nil || qNum < 1 || qNum > n {
				continue
			}
			valStart := loc[1]
			valEnd := len(trimmed)
			if i+1 < len(matches) {
				valEnd = matches[i+1][0]
			}
			spans = append(spans, sliceSpan{qIdx: qNum - 1, start: valStart, end: valEnd})
		}
		if len(spans) > 0 {
			for _, sp := range spans {
				seg := strings.TrimSpace(trimmed[sp.start:sp.end])
				seg = strings.TrimRight(seg, ";；,，")
				answers[sp.qIdx] = parseSingleQuestionAnswer(seg, qs[sp.qIdx])
			}
			return answers
		}
	}

	// 2. Global skip ("跳过" / "全部跳过" / "skip").
	plainClean := strings.TrimSpace(reTrailingPunct.ReplaceAllString(trimmed, ""))
	if reGlobalSkip.MatchString(plainClean) {
		return answers // all Skip: true
	}

	// 3. Single-question shortcut.
	if n == 1 {
		answers[0] = parseSingleQuestionAnswer(trimmed, qs[0])
		return answers
	}

	// 4. Multi-question without explicit Q markers: filter out empty / bracket-reminder / divider lines.
	var lines []string
	for _, ln := range strings.Split(trimmed, "\n") {
		t := strings.TrimSpace(ln)
		if t == "" || t == "---" || (strings.HasPrefix(t, "[") && strings.HasSuffix(t, "]")) {
			continue
		}
		lines = append(lines, t)
	}

	// 4a. Numbered lines "1: ..." / "2. ..." covering >= 2 distinct question numbers.
	numbered := make(map[int]string)
	for _, ln := range lines {
		if m := reBareNumLine.FindStringSubmatch(ln); len(m) == 3 {
			if qNum, err := strconv.Atoi(m[1]); err == nil && qNum >= 1 && qNum <= n {
				if _, exists := numbered[qNum-1]; !exists {
					numbered[qNum-1] = m[2]
				}
			}
		}
	}
	if len(numbered) >= 2 {
		for idx, seg := range numbered {
			answers[idx] = parseSingleQuestionAnswer(seg, qs[idx])
		}
		return answers
	}

	// 4b. Exact line-per-question match.
	if len(lines) == n {
		for i := 0; i < n; i++ {
			answers[i] = parseSingleQuestionAnswer(lines[i], qs[i])
		}
		return answers
	}

	// 4c. Compact single-line tokens like "1 2", "1/2", or "1, 跳过".
	if len(lines) == 1 {
		toks := regexp.MustCompile(`[\s,，、;；/]+`).Split(lines[0], -1)
		if len(toks) == n {
			allSimple := true
			parsed := make([]questionAnswer, n)
			for i, tok := range toks {
				tClean := strings.TrimSpace(reTrailingPunct.ReplaceAllString(tok, ""))
				if reSingleSkip.MatchString(tClean) {
					parsed[i] = questionAnswer{Skip: true}
					continue
				}
				if num, err := strconv.Atoi(tClean); err == nil && num >= 1 && num <= len(qs[i].Options) && !qs[i].Options[num-1].IsOther {
					parsed[i] = questionAnswer{OptionIndices: []int{num}}
					continue
				}
				allSimple = false
				break
			}
			if allSimple {
				return parsed
			}
		}
	}

	// 5. Fallback: pass full text to Q1 and skip remaining questions so no user message is lost.
	answers[0] = parseSingleQuestionAnswer(trimmed, qs[0])
	return answers
}

type questionPanelPageState struct {
	Present  bool `json:"present"`
	CurPage  int  `json:"curPage"`
	Total    int  `json:"total"`
	HasPrev  bool `json:"hasPrev"`
	HasNext  bool `json:"hasNext"`
	HasOther bool `json:"hasOther"`
}

func (a *Adapter) readQuestionPanelState(ctx context.Context, sess *cdp.CDPSession) (questionPanelPageState, error) {
	var st questionPanelPageState
	err := sess.Eval(ctx, `(() => {
	  const panel = document.querySelector('.ask-user-question-bottom-panel');
	  if (!panel) return { present: false, curPage: 0, total: 0, hasPrev: false, hasNext: false, hasOther: false };
	  const pagEl = panel.querySelector('[class*="paginationText"]');
	  let curPage = 1, total = 1;
	  if (pagEl) {
	    const m = (pagEl.textContent || '').match(/(\d+)\s*(?:of|\/)\s*(\d+)/i);
	    if (m) {
	      curPage = parseInt(m[1], 10) || 1;
	      total = parseInt(m[2], 10) || 1;
	    }
	  }
	  const prevBtn = panel.querySelector('button[aria-label="Previous question"]');
	  const nextBtn = panel.querySelector('button[aria-label="Next question"]');
	  const otherTa = panel.querySelector('textarea[data-qa-other="1"], textarea[class*="otherTextarea"]');
	  return {
	    present: true,
	    curPage,
	    total,
	    hasPrev: !!(prevBtn && !prevBtn.disabled),
	    hasNext: !!(nextBtn && !nextBtn.disabled),
	    hasOther: !!otherTa
	  };
	})()`, &st)
	return st, err
}

func (a *Adapter) clickQuestionFooterBtn(ctx context.Context, sess *cdp.CDPSession, isSkip bool) (bool, error) {
	var clicked bool
	js := fmt.Sprintf(`(() => {
	  const panel = document.querySelector('.ask-user-question-bottom-panel');
	  if (!panel) return false;
	  const wantSkip = %v;
	  const btns = Array.from(panel.querySelectorAll('[class*="footer"] button, button')).filter(b => {
	    if (b.disabled || b.getAttribute('aria-disabled') === 'true') return false;
	    const aria = (b.getAttribute('aria-label') || '').toLowerCase();
	    if (aria.includes('previous question') || aria.includes('next question')) return false;
	    return true;
	  });
	  const skipRe = /^(跳过|skip)$/i;
	  const primaryRe = /^(下一步|提交|完成|确认|确定|next|submit|done|confirm)$/i;
	  if (wantSkip) {
	    const sb = btns.find(b => skipRe.test((b.innerText || b.textContent || '').trim()));
	    if (sb) { sb.click(); return true; }
	    return false;
	  }
	  const pb = btns.find(b => primaryRe.test((b.innerText || b.textContent || '').trim()));
	  if (pb) { pb.click(); return true; }
	  // Fallback: last non-skip enabled button in footer.
	  const footerBtns = Array.from(panel.querySelectorAll('[class*="footer"] button')).filter(b =>
	    !b.disabled && !skipRe.test((b.innerText || b.textContent || '').trim())
	  );
	  if (footerBtns.length > 0) {
	    footerBtns[footerBtns.length - 1].click();
	    return true;
	  }
	  return false;
	})()`, isSkip)
	if err := sess.Eval(ctx, js, &clicked); err != nil {
		return false, err
	}
	return clicked, nil
}

const traeSingleSkipCustomText = "跳过此题（无特定偏好，由你决定）"

// resolveTraePanelAnswers adapts parsed answers to Trae CN's question panel semantics:
// Trae's native "跳过" button cancels the ENTIRE question panel rather than a single question.
// Therefore we only click "跳过" when EVERY question is skipped; when some questions are answered,
// any skipped/omitted question is safely converted into a custom "其他" text reply instead.
func resolveTraePanelAnswers(answers []questionAnswer) (skipAll bool, resolved []questionAnswer) {
	if len(answers) == 0 {
		return true, nil
	}
	allSkip := true
	for _, ans := range answers {
		if !ans.Skip {
			allSkip = false
			break
		}
	}
	if allSkip {
		return true, answers
	}
	out := make([]questionAnswer, len(answers))
	for i, ans := range answers {
		if ans.Skip {
			out[i] = questionAnswer{CustomText: traeSingleSkipCustomText}
		} else {
			out[i] = ans
		}
	}
	return false, out
}

func (a *Adapter) answerQuestionPanel(ctx context.Context, sess *cdp.CDPSession, lockedID string, pre traeDOMState, msg *core.Message) error {
	skipAll, answers := resolveTraePanelAnswers(parseQuestionAnswers(msg.Text, pre.Questions))
	total := len(pre.Questions)

	// Snapshot baseline BEFORE interacting with the question panel so any subsequent Trae output is cleanly detected.
	a.mu.Lock()
	a.hasBaseline = true
	a.baselineSessionID = pre.SessionID
	a.baselineSendCount = pre.SendCount
	a.baselineRecvCount = pre.RecvCount
	a.baselineLastMsgID = pre.LastMsgID
	a.baselineLastText = composeEffectiveReplyText(pre)
	a.baselineLastAttachSig = pre.LastAttachSig
	a.candidateText = ""
	a.candidateAttachSig = ""
	a.stableTicks = 0
	a.sawStreaming = false
	a.awaitingReply = true
	a.awaitingManualLocal = msg.Source == "desktop-workbench"
	a.mu.Unlock()

	resetAwait := func() {
		a.mu.Lock()
		a.awaitingReply = false
		a.awaitingManualLocal = false
		a.sawStreaming = false
		a.mu.Unlock()
	}

	// Wait briefly for the bottom question panel to finish mounting (especially right after a session switch).
	mountDeadline := time.Now().Add(2 * time.Second)
	for {
		psMount, mErr := a.readQuestionPanelState(ctx, sess)
		if mErr != nil {
			resetAwait()
			a.dropSession(sess, mErr.Error())
			return mErr
		}
		if psMount.Present {
			break
		}
		if time.Now().After(mountDeadline) {
			resetAwait()
			return errors.New("trae_cn question panel closed before answering")
		}
		select {
		case <-ctx.Done():
			resetAwait()
			return ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
	}

	// 0. If all questions are skipped, click Trae's native Skip button once (which dismisses the entire panel).
	if skipAll {
		clicked, err := a.clickQuestionFooterBtn(ctx, sess, true)
		if err != nil {
			resetAwait()
			a.dropSession(sess, err.Error())
			return err
		}
		if !clicked {
			resetAwait()
			return errors.New("trae_cn question panel skip button not clickable")
		}
		closeDeadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(closeDeadline) {
			psCheck, cErr := a.readQuestionPanelState(ctx, sess)
			if cErr != nil || !psCheck.Present {
				break
			}
			select {
			case <-ctx.Done():
				resetAwait()
				return ctx.Err()
			case <-time.After(150 * time.Millisecond):
			}
		}
		if a.logger != nil {
			a.logger.Logf("trae_cn skipped question panel (%d question(s)) for msg %s", total, msg.ID)
		}
		return nil
	}

	// 1. Reset pagination to question 1 so indices align deterministically.
	for tries := 0; tries < total+2; tries++ {
		ps, err := a.readQuestionPanelState(ctx, sess)
		if err != nil {
			resetAwait()
			a.dropSession(sess, err.Error())
			return err
		}
		if !ps.Present {
			resetAwait()
			return errors.New("trae_cn question panel closed before answering")
		}
		if ps.CurPage <= 1 || !ps.HasPrev {
			break
		}
		var moved bool
		_ = sess.Eval(ctx, `(() => {
		  const b = document.querySelector('.ask-user-question-bottom-panel button[aria-label="Previous question"]');
		  if (!b || b.disabled) return false;
		  b.click();
		  return true;
		})()`, &moved)
		if !moved {
			break
		}
		select {
		case <-ctx.Done():
			resetAwait()
			return ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
	}

	// 2. Step through each question in order.
	for i := 0; i < total; i++ {
		psBefore, err := a.readQuestionPanelState(ctx, sess)
		if err != nil {
			resetAwait()
			a.dropSession(sess, err.Error())
			return err
		}
		if !psBefore.Present {
			// Panel already closed (e.g., auto-submitted early).
			break
		}

		ans := answers[i]
		if ans.Skip {
			clicked, err := a.clickQuestionFooterBtn(ctx, sess, true)
			if err != nil {
				resetAwait()
				a.dropSession(sess, err.Error())
				return err
			}
			if !clicked {
				// Fallback to primary/next button if Skip is unavailable.
				_, _ = a.clickQuestionFooterBtn(ctx, sess, false)
			}
		} else if len(ans.OptionIndices) > 0 {
			// Click one option per CDP Eval with a short render gap between clicks.
			// Clicking multiple options synchronously in a single JS tick causes React 18 state batching
			// to overwrite earlier multi-select choices with a stale closure, leaving only the last click.
			optClicked := 0
			for clickPos, idx := range ans.OptionIndices {
				var clickedOne bool
				err := sess.Eval(ctx, fmt.Sprintf(`(() => {
				  const panel = document.querySelector('.ask-user-question-bottom-panel');
				  if (!panel) return false;
				  const idx = %d;
				  const items = Array.from(panel.querySelectorAll('[class*="optionItem-"]'));
				  let target = items.find(el => {
				    const badge = el.querySelector('[class*="optionIndexBadge"]');
				    return badge && (badge.textContent || '').trim() === String(idx);
				  });
				  if (!target && idx >= 1 && idx <= items.length) {
				    target = items[idx - 1];
				  }
				  if (!target) return false;
				  target.click();
				  return true;
				})()`, idx), &clickedOne)
				if err != nil {
					resetAwait()
					a.dropSession(sess, err.Error())
					return err
				}
				if clickedOne {
					optClicked++
				}
				delay := 160 * time.Millisecond
				if clickPos == len(ans.OptionIndices)-1 {
					delay = 220 * time.Millisecond
				}
				select {
				case <-ctx.Done():
					resetAwait()
					return ctx.Err()
				case <-time.After(delay):
				}
			}
			if a.logger != nil && len(ans.OptionIndices) > 1 {
				a.logger.Logf("trae_cn Q%d multi-select clicked %d/%d options %v", i+1, optClicked, len(ans.OptionIndices), ans.OptionIndices)
			}
			// Check whether selecting the option already auto-advanced/submitted before clicking Next/Submit.
			psMid, midErr := a.readQuestionPanelState(ctx, sess)
			if midErr == nil && psMid.Present && psMid.CurPage <= psBefore.CurPage {
				if _, err := a.clickQuestionFooterBtn(ctx, sess, false); err != nil {
					resetAwait()
					a.dropSession(sess, err.Error())
					return err
				}
			}
		} else {
			// Custom text into "Other" option textarea.
			var focusedOther bool
			err := sess.Eval(ctx, `(() => {
			  const panel = document.querySelector('.ask-user-question-bottom-panel');
			  if (!panel) return false;
			  const otherItem = panel.querySelector('[class*="optionItemOther"]');
			  if (otherItem) otherItem.click();
			  const ta = panel.querySelector('textarea[data-qa-other="1"], textarea[class*="otherTextarea"]');
			  if (!ta) return false;
			  ta.focus();
			  ta.select();
			  return true;
			})()`, &focusedOther)
			if err != nil {
				resetAwait()
				a.dropSession(sess, err.Error())
				return err
			}
			if focusedOther && strings.TrimSpace(ans.CustomText) != "" {
				if err := sess.InsertText(ctx, ans.CustomText); err != nil {
					resetAwait()
					a.dropSession(sess, err.Error())
					return err
				}
				select {
				case <-ctx.Done():
					resetAwait()
					return ctx.Err()
				case <-time.After(180 * time.Millisecond):
				}
				if _, err := a.clickQuestionFooterBtn(ctx, sess, false); err != nil {
					resetAwait()
					a.dropSession(sess, err.Error())
					return err
				}
			} else {
				// No "Other" textarea available: advance via Next question arrow / primary button (never click Trae's Skip, which cancels all answers).
				var movedNext bool
				_ = sess.Eval(ctx, `(() => {
				  const b = document.querySelector('.ask-user-question-bottom-panel button[aria-label="Next question"]');
				  if (!b || b.disabled) return false;
				  b.click();
				  return true;
				})()`, &movedNext)
				if !movedNext {
					_, _ = a.clickQuestionFooterBtn(ctx, sess, false)
				}
			}
		}

		// Wait for page transition (non-last) or panel dismissal (last).
		stepDeadline := time.Now().Add(2500 * time.Millisecond)
		for time.Now().Before(stepDeadline) {
			psAfter, stErr := a.readQuestionPanelState(ctx, sess)
			if stErr != nil {
				break
			}
			if !psAfter.Present {
				break
			}
			if i < total-1 && psAfter.CurPage > psBefore.CurPage {
				break
			}
			select {
			case <-ctx.Done():
				resetAwait()
				return ctx.Err()
			case <-time.After(150 * time.Millisecond):
			}
		}
	}

	// 3. If the panel is still open on the final question with a Submit button, click Submit once more.
	psFinal, err := a.readQuestionPanelState(ctx, sess)
	if err == nil && psFinal.Present {
		_, _ = a.clickQuestionFooterBtn(ctx, sess, false)
		closeDeadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(closeDeadline) {
			psCheck, cErr := a.readQuestionPanelState(ctx, sess)
			if cErr != nil || !psCheck.Present {
				break
			}
			select {
			case <-ctx.Done():
				resetAwait()
				return ctx.Err()
			case <-time.After(150 * time.Millisecond):
			}
		}
	}

	// Verify either panel closed or Trae started streaming.
	after, afterErr := a.readDOMState(ctx, sess, lockedID)
	if afterErr == nil && after.HasQuestionPanel && !after.IsStreaming {
		resetAwait()
		return errors.New("trae_cn question panel did not submit")
	}

	if a.logger != nil {
		a.logger.Logf("trae_cn answered question panel (%d question(s)) for msg %s", total, msg.ID)
	}
	return nil
}
