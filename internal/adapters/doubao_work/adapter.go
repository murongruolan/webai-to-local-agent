package doubao_work

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"webAi-bridge/internal/adapters/cdp"
	"webAi-bridge/internal/core"
)

const doubaoStateJS = `(() => {
  const editor = document.querySelector('[data-testid="chat_input_input"] .tiptap.ProseMirror');
  const sendBtn = document.querySelector('[data-testid="chat_input"]:not([data-input-engine-input-id^="interaction-ask:"]) [data-testid="chat_input_send_button"]');
  const sends = document.querySelectorAll('[data-testid="send_message"]');
  const recvs = [...document.querySelectorAll('[data-testid="receive_message"]')];
  const attachCount = document.querySelectorAll('[data-testid="attachment_file_item"]').length;
  const last = recvs[recvs.length - 1];
  let lastText = '';
  let lastHasCopy = false;
  let lastHasBar = false;
  let lastAttachSig = '';
  if (last) {
    lastHasCopy = !!last.querySelector('[data-testid="message_action_copy"]');
    lastHasBar = !!last.querySelector('[data-testid="message_action_bar"]');
    const parts = [...last.querySelectorAll('[data-testid="message_text_content"]')];
    lastText = parts.map(el => (el.innerText || '').trim()).filter(Boolean).join('\n\n');

    const attachSigs = [];
    const seenBlocks = new Set();
    for (const b of last.querySelectorAll('[data-plugin-identifier="block_type:10063"], [class*="file-card"]')) {
      const host = b.closest('[data-plugin-identifier="block_type:10063"]') || b;
      if (seenBlocks.has(host)) continue;
      seenBlocks.add(host);
      const btn = host.querySelector('button[aria-label]');
      const label = (btn && btn.getAttribute('aria-label')) || (host.innerText || '').trim();
      if (label) attachSigs.push('f:' + label);
    }
    const scope = last.querySelector('[data-testid="message_content"]') || last;
    for (const img of scope.querySelectorAll('img')) {
      if (img.closest('[data-testid="preamble-elapsed"], [data-testid="message_action_bar"], [data-plugin-identifier="block_type:10063"]')) continue;
      const w = img.naturalWidth || img.width || 0;
      const h = img.naturalHeight || img.height || 0;
      if (w >= 48 && h >= 48 && img.src) {
        attachSigs.push('i:' + img.src.slice(0, 140));
      }
    }
    lastAttachSig = attachSigs.join('\n');
  }

  // Detect DoubaoWork interactive question panel (block_type: 10082 / interaction_ask_block).
  let hasQuestionPanel = false;
  let questionID = '';
  let questions = [];
  const qCloseBtn = document.querySelector('[data-testid="chat_input_question_close_button"]');
  const qSec = qCloseBtn ? qCloseBtn.closest('section') : null;
  if (qSec) {
    try {
      const fkey = Object.keys(qSec).find(k => k.startsWith('__reactFiber'));
      let f = fkey ? qSec[fkey] : null;
      for (let d = 0; d < 10 && f; d++, f = f.return) {
        const blk =
          f.memoizedProps?.block?.content?.interaction_ask_block ||
          f.memoizedProps?.interaction?.block?.content?.interaction_ask_block;
        if (blk && Array.isArray(blk.questions) && blk.questions.length > 0) {
          questionID = String(blk.clarify_id || f.memoizedProps?.block?.block_id || '').trim();
          questions = blk.questions.map((q, qi) => ({
            id: String(q.question_id || ('question_' + (qi + 1))),
            type: Number(q.type) === 2 ? 'multiple_choice' : 'single_choice',
            title: String(q.title || '').trim(),
            allowText: q.question_capability ? Boolean(q.question_capability.allow_text) : true,
            options: Array.isArray(q.options)
              ? q.options.map((o, oi) => ({
                  id: String(o.option_id || ('option_' + (oi + 1))),
                  label: String(o.label || '').trim(),
                  description: String(o.description || '').trim(),
                }))
              : [],
          }));
          break;
        }
      }
    } catch {}
    // DOM fallback if React fiber structure changes in a future DoubaoWork build.
    if (questions.length === 0) {
      const titleEl = qSec.querySelector('header h2');
      const title = titleEl ? (titleEl.innerText || titleEl.textContent || '').trim() : '';
      const labels = [...qSec.querySelectorAll('fieldset label')];
      const hasCheckbox = !!qSec.querySelector('fieldset input[type="checkbox"]');
      const opts = labels.map((lblEl, idx) => {
        const inp = lblEl.querySelector('input');
        const textDivs = [...lblEl.querySelectorAll('div > div')];
        const label = textDivs[0] ? (textDivs[0].innerText || '').trim() : (lblEl.innerText || '').trim();
        const description = textDivs[1] ? (textDivs[1].innerText || '').trim() : '';
        return {
          id: (inp && inp.value) || ('option_' + (idx + 1)),
          label,
          description,
        };
      });
      if (title || opts.length > 0) {
        questions = [{
          id: 'question_1',
          type: hasCheckbox ? 'multiple_choice' : 'single_choice',
          title,
          allowText: !!qSec.querySelector('textarea[data-testid="chat_input_input"]'),
          options: opts,
        }];
      }
    }
    hasQuestionPanel = questions.length > 0;
  }

  return {
    href: location.href || '',
    title: document.title || '',
    hasEditor: !!editor,
    editorText: editor ? (editor.innerText || '').trim() : '',
    sendBtnPresent: !!sendBtn,
    sendBtnDisabled: !!(sendBtn && (sendBtn.disabled || sendBtn.getAttribute('aria-disabled') === 'true')),
    hasQuestionPanel,
    questionID,
    questions,
    sendCount: sends.length,
    recvCount: recvs.length,
    attachCount,
    lastText,
    lastHasCopy,
    lastHasBar,
    lastAttachSig
  };
})()`

const doubaoExtractAttachmentsJS = `(async () => {
  const recvs = [...document.querySelectorAll('[data-testid="receive_message"]')];
  const last = recvs[recvs.length - 1];
  if (!last) return [];

  const out = [];
  const seenPaths = new Set();

  function addLocal(name, p) {
    if (!p || typeof p !== 'string') return;
    const norm = p.trim();
    if (!norm) return;
    const key = norm.toLowerCase();
    if (seenPaths.has(key)) return;
    seenPaths.add(key);
    out.push({ name: (name || '').trim(), localPath: norm, b64: '' });
  }

  function extractFromFiber(el) {
    const fkey = Object.keys(el).find(k => k.startsWith('__reactFiber'));
    if (!fkey) return null;
    const inspectProps = (p) => {
      if (!p || typeof p !== 'object') return null;
      if (p.localFileBlock && typeof p.localFileBlock.path === 'string') {
        return { name: p.localFileBlock.name || '', path: p.localFileBlock.path };
      }
      const lfb = p.node && p.node.block && p.node.block.content && p.node.block.content.local_file_block;
      if (lfb && typeof lfb.path === 'string') {
        return { name: lfb.name || '', path: lfb.path };
      }
      if (typeof p.path === 'string' && (/^[A-Za-z]:[\\/]/.test(p.path) || p.path.startsWith('/'))) {
        return { name: p.name || '', path: p.path };
      }
      return null;
    };
    let cur = el[fkey];
    for (let d = 0; d < 12 && cur; d++, cur = cur.child) {
      const hit = inspectProps(cur.memoizedProps);
      if (hit) return hit;
    }
    cur = el[fkey] ? el[fkey].return : null;
    for (let d = 0; d < 5 && cur; d++, cur = cur.return) {
      const hit = inspectProps(cur.memoizedProps);
      if (hit) return hit;
    }
    return null;
  }

  const seenCards = new Set();
  for (const node of last.querySelectorAll('[data-plugin-identifier="block_type:10063"], [class*="file-card"]')) {
    const host = node.closest('[data-plugin-identifier="block_type:10063"]') || node;
    if (seenCards.has(host)) continue;
    seenCards.add(host);
    const hit = extractFromFiber(host);
    if (hit && hit.path) {
      addLocal(hit.name, hit.path);
      continue;
    }
    for (const btn of host.querySelectorAll('button[aria-label]')) {
      const aria = (btn.getAttribute('aria-label') || '').trim();
      if (/^[A-Za-z]:[\\/]/.test(aria) || aria.startsWith('/')) {
        addLocal('', aria);
        break;
      }
    }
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

  const scope = last.querySelector('[data-testid="message_content"]') || last;
  let imgIdx = 0;
  for (const img of scope.querySelectorAll('img')) {
    if (img.closest('[data-testid="preamble-elapsed"], [data-testid="message_action_bar"], [data-plugin-identifier="block_type:10063"]')) continue;
    const w = img.naturalWidth || img.width || 0;
    const h = img.naturalHeight || img.height || 0;
    if (w < 48 || h < 48 || !img.src) continue;

    if (img.src.startsWith('file://')) {
      try {
        let lp = decodeURIComponent(img.src.replace(/^file:\/\//i, ''));
        if (/^\/[A-Za-z]:/.test(lp)) lp = lp.slice(1);
        addLocal(img.alt || '', lp);
      } catch {}
      continue;
    }

    imgIdx++;
    try {
      const resp = await fetch(img.src);
      if (resp.ok) {
        const buf = await resp.arrayBuffer();
        if (buf.byteLength > 0 && buf.byteLength <= 20 * 1024 * 1024) {
          const ct = resp.headers.get('content-type') || '';
          let name = (img.alt || '').trim();
          if (!name || !/\.[a-z0-9]{2,5}$/i.test(name)) {
            name = 'doubao_image_' + imgIdx + extFromMime(ct || img.src.slice(0, 64));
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
          out.push({ name: 'doubao_image_' + imgIdx + '.png', localPath: '', b64: dataUrl.slice(idx + 1) });
        }
      }
    } catch {}
  }

  return out;
})()`

type doubaoDOMState struct {
	Href             string           `json:"href"`
	Title            string           `json:"title"`
	HasEditor        bool             `json:"hasEditor"`
	EditorText       string           `json:"editorText"`
	SendBtnPresent   bool             `json:"sendBtnPresent"`
	SendBtnDisabled  bool             `json:"sendBtnDisabled"`
	HasQuestionPanel bool             `json:"hasQuestionPanel"`
	QuestionID       string           `json:"questionID"`
	Questions        []doubaoQuestion `json:"questions"`
	SendCount        int              `json:"sendCount"`
	RecvCount        int              `json:"recvCount"`
	AttachCount      int              `json:"attachCount"`
	LastText         string           `json:"lastText"`
	LastHasCopy      bool             `json:"lastHasCopy"`
	LastHasBar       bool             `json:"lastHasBar"`
	LastAttachSig    string           `json:"lastAttachSig"`
}

type doubaoExtractedAttachment struct {
	Name      string `json:"name"`
	LocalPath string `json:"localPath"`
	B64       string `json:"b64"`
}

// DoubaoAdapter connects to a running DoubaoWork (豆包工作版) Chromium shell over CDP.
// When LockedAgentSessionID is set and the user switches the visible window elsewhere,
// it transparently spins up a hidden background CDP tab pinned to that conversation.
type Adapter struct {
	hub      *core.Hub
	dataRoot string
	logger   *core.Logger
	cdpBase  string

	dispatchMu sync.Mutex
	sessionMu  sync.Mutex

	mu                sync.Mutex
	active            bool
	stopCh            chan struct{}
	doneCh            chan struct{}
	session           *cdp.CDPSession
	currentTargetID   string
	managedTargetID   string
	managedSessionID  string
	connected         bool
	pageTitle         string
	pageURL           string
	lastErr           string
	hasBaseline           bool
	baselineHref          string
	baselineSendCount     int
	baselineRecvCount     int
	baselineLastText      string
	baselineLastAttachSig string
	awaitingReply         bool
	awaitingManualLocal   bool
	sawStreaming          bool
	candidateText         string
	candidateAttachSig    string
	stableTicks           int
	lastForwardedHash     string
	lastFgCheckAt         time.Time
}

func NewAdapter(hub *core.Hub, dataRoot string, logger *core.Logger, cdpBase string) *Adapter {
	if strings.TrimSpace(cdpBase) == "" {
		cdpBase = "http://127.0.0.1:9223"
	}
	return &Adapter{
		hub:      hub,
		dataRoot: dataRoot,
		logger:   logger,
		cdpBase:  strings.TrimRight(strings.TrimSpace(cdpBase), "/"),
	}
}

func (a *Adapter) Name() string { return "doubao_work" }
func (a *Adapter) Mode() string { return "active_push" }

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func ExtractSessionID(rawURL string) string {
	idx := strings.Index(rawURL, "doubaowork-chat/chat")
	if idx < 0 {
		return ""
	}
	rest := rawURL[idx+len("doubaowork-chat/chat"):]
	if rest == "" || strings.HasPrefix(rest, "?") || strings.HasPrefix(rest, "#") || rest == "/" {
		return "new"
	}
	if strings.HasPrefix(rest, "/") {
		seg := rest[1:]
		if q := strings.IndexAny(seg, "?#/"); q >= 0 {
			seg = seg[:q]
		}
		if seg == "" {
			return "new"
		}
		// Real Doubao conversations have numeric IDs; ignore /chat/workbench, /chat/skills, etc.
		if len(seg) >= 6 && isAllDigits(seg) {
			return seg
		}
	}
	return ""
}

func (a *Adapter) lockedSessionID() string {
	if a.hub == nil {
		return ""
	}
	return strings.TrimSpace(a.hub.LockedAgentSessionID())
}

func (a *Adapter) Info() core.AdapterInfo {
	a.mu.Lock()
	defer a.mu.Unlock()
	sid := ExtractSessionID(a.pageURL)
	isBG := a.currentTargetID != "" && a.currentTargetID == a.managedTargetID
	detail := a.lastErr
	if a.connected {
		title := a.pageTitle
		if title == "" {
			title = "已连接 " + a.cdpBase
		}
		if isBG {
			detail = "后台锁定运行 · " + title
		} else {
			detail = title
		}
	} else if detail == "" {
		if a.active {
			detail = "等待连接 " + a.cdpBase + "（请用调试端口启动豆包）"
		} else {
			detail = "未选中为当前目标（" + a.cdpBase + "）"
		}
	}
	return core.AdapterInfo{
		Name:      a.Name(),
		Label:     "豆包工作版 (DoubaoWork CDP)",
		Mode:      a.Mode(),
		Connected: a.connected,
		Detail:    detail,
		SessionID: sid,
	}
}

// OnLockedSessionChanged reconciles the active CDP target immediately when the user locks or unlocks a conversation.
func (a *Adapter) OnLockedSessionChanged(sessionID string) {
	a.mu.Lock()
	sess := a.session
	currentSID := ExtractSessionID(a.pageURL)
	isBG := a.currentTargetID != "" && a.currentTargetID == a.managedTargetID
	needSwitch := false
	if sessionID == "" && isBG {
		needSwitch = true
	} else if sessionID != "" && currentSID != sessionID {
		needSwitch = true
	}
	if needSwitch && sess != nil {
		a.session = nil
		a.currentTargetID = ""
		a.connected = false
		a.hasBaseline = false
		a.awaitingReply = false
		a.sawStreaming = false
	}
	a.mu.Unlock()

	if needSwitch && sess != nil {
		sess.Close()
	}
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
	managedID := a.managedTargetID
	a.session = nil
	a.currentTargetID = ""
	a.managedTargetID = ""
	a.managedSessionID = ""
	a.connected = false
	a.awaitingReply = false
	a.sawStreaming = false
	a.hasBaseline = false
	a.mu.Unlock()

	if sess != nil {
		sess.Close()
	}
	<-doneCh
	if managedID != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = cdp.CloseTarget(ctx, a.cdpBase, managedID)
		cancel()
	}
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
			rebindNow := a.lastErr == "switching to background locked session" ||
				a.lastErr == "visible tab returned to locked session" ||
				a.lastErr == "agent session unlocked"
			a.mu.Unlock()
			if stillClosed && !rebindNow {
				nextConnectAt = time.Now().Add(3 * time.Second)
			} else if stillClosed && rebindNow {
				nextConnectAt = time.Time{}
			}
		}
	}
}

func (a *Adapter) closeManagedTargetIfAny(ctx context.Context, targetID string) {
	if targetID == "" {
		return
	}
	_ = cdp.CloseTarget(ctx, a.cdpBase, targetID)
	a.mu.Lock()
	if a.managedTargetID == targetID {
		a.managedTargetID = ""
		a.managedSessionID = ""
	}
	a.mu.Unlock()
}

func (a *Adapter) ensureSession(ctx context.Context) (*cdp.CDPSession, bool, error) {
	a.sessionMu.Lock()
	defer a.sessionMu.Unlock()

	a.mu.Lock()
	if a.session != nil && !a.session.IsClosed() {
		sess := a.session
		a.mu.Unlock()
		return sess, false, nil
	}
	prevConn := a.connected
	prevSID := ExtractSessionID(a.pageURL)
	managedID := a.managedTargetID
	managedSID := a.managedSessionID
	a.mu.Unlock()

	lockedID := a.lockedSessionID()
	targets, err := cdp.DiscoverCDPTargets(ctx, a.cdpBase)
	if err != nil {
		a.mu.Lock()
		a.connected = false
		a.lastErr = fmt.Sprintf("CDP 未就绪 (%s): %v", a.cdpBase, err)
		a.mu.Unlock()
		if prevConn && a.hub != nil {
			a.hub.BroadcastState()
		}
		return nil, false, err
	}

	var visibleMatches []cdp.CDPTarget
	var managedTarget *cdp.CDPTarget
	for i := range targets {
		t := targets[i]
		if t.Type != "page" || !strings.Contains(t.URL, "doubaowork-chat/chat") || t.WebSocketDebuggerURL == "" {
			continue
		}
		if t.ID == managedID {
			cp := t
			managedTarget = &cp
		} else {
			visibleMatches = append(visibleMatches, t)
		}
	}

	var chosen *cdp.CDPTarget
	var usingManaged bool

	if lockedID == "" {
		// Unlocked mode: clean up any leftover background tab and bind to main visible chat tab.
		if managedID != "" {
			a.closeManagedTargetIfAny(ctx, managedID)
		}
		for i := range visibleMatches {
			if ExtractSessionID(visibleMatches[i].URL) != "" {
				chosen = &visibleMatches[i]
				break
			}
		}
		if chosen == nil && len(visibleMatches) > 0 {
			chosen = &visibleMatches[0]
		}
	} else {
		// Locked mode: prefer visible tab if it's currently showing lockedID; otherwise pin a hidden background tab.
		for i := range visibleMatches {
			if ExtractSessionID(visibleMatches[i].URL) == lockedID {
				chosen = &visibleMatches[i]
				break
			}
		}
		if chosen != nil {
			if managedID != "" {
				a.closeManagedTargetIfAny(ctx, managedID)
			}
		} else if managedTarget != nil && managedSID == lockedID {
			chosen = managedTarget
			usingManaged = true
		} else {
			if managedID != "" {
				a.closeManagedTargetIfAny(ctx, managedID)
			}
			targetURL := "doubaowork://doubaowork-chat/chat/" + lockedID
			newID, createErr := cdp.CreateBackgroundTarget(ctx, a.cdpBase, targetURL)
			if createErr != nil {
				a.mu.Lock()
				a.connected = false
				a.lastErr = fmt.Sprintf("创建后台锁定页签失败: %v", createErr)
				a.mu.Unlock()
				if prevConn && a.hub != nil {
					a.hub.BroadcastState()
				}
				return nil, false, createErr
			}
			a.mu.Lock()
			a.managedTargetID = newID
			a.managedSessionID = lockedID
			a.mu.Unlock()

			// Wait up to 5s for the newly created background page target to expose its WebSocket URL.
			waitDeadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(waitDeadline) {
				ts, _ := cdp.DiscoverCDPTargets(ctx, a.cdpBase)
				for i := range ts {
					if ts[i].ID == newID && ts[i].WebSocketDebuggerURL != "" {
						cp := ts[i]
						chosen = &cp
						usingManaged = true
						break
					}
				}
				if chosen != nil {
					break
				}
				select {
				case <-ctx.Done():
					return nil, false, ctx.Err()
				case <-time.After(200 * time.Millisecond):
				}
			}
			if chosen == nil {
				a.closeManagedTargetIfAny(ctx, newID)
				return nil, false, errors.New("background locked target did not expose CDP websocket")
			}
		}
	}

	if chosen == nil {
		err = fmt.Errorf("matching CDP target not found at %s", a.cdpBase)
		a.mu.Lock()
		a.connected = false
		a.lastErr = fmt.Sprintf("未找到豆包会话页面 (%s)", a.cdpBase)
		a.mu.Unlock()
		if prevConn && a.hub != nil {
			a.hub.BroadcastState()
		}
		return nil, false, err
	}

	sess, err := cdp.DialCDP(ctx, chosen.WebSocketDebuggerURL)
	if err != nil {
		if usingManaged {
			a.closeManagedTargetIfAny(ctx, chosen.ID)
		}
		a.mu.Lock()
		a.connected = false
		a.lastErr = fmt.Sprintf("CDP 连接失败: %v", err)
		a.mu.Unlock()
		if prevConn && a.hub != nil {
			a.hub.BroadcastState()
		}
		return nil, false, err
	}

	// If we just spawned a background locked tab, wait until ProseMirror or question panel mounts so immediate Dispatch succeeds.
	if usingManaged {
		mountDeadline := time.Now().Add(6 * time.Second)
		for time.Now().Before(mountDeadline) {
			st, stErr := a.readDOMState(ctx, sess)
			if stErr == nil && (st.HasEditor || st.HasQuestionPanel) {
				if st.Title != "" {
					chosen.Title = st.Title
				}
				if st.Href != "" {
					chosen.URL = st.Href
				}
				break
			}
			select {
			case <-ctx.Done():
				sess.Close()
				return nil, false, ctx.Err()
			case <-time.After(250 * time.Millisecond):
			}
		}
	}

	a.mu.Lock()
	if a.session != nil && !a.session.IsClosed() {
		a.session.Close()
	}
	a.session = sess
	a.currentTargetID = chosen.ID
	a.connected = true
	a.pageTitle = chosen.Title
	a.pageURL = chosen.URL
	a.lastErr = ""
	newSID := ExtractSessionID(chosen.URL)
	baseSID := ExtractSessionID(a.baselineHref)
	// Preserve baseline when re-attaching to the same conversation
	// (e.g., foreground doubaowork:// <-> background chrome:// handoff).
	if a.hasBaseline && newSID != "" && baseSID == newSID {
		a.baselineHref = chosen.URL
	} else {
		a.hasBaseline = false
	}
	a.lastFgCheckAt = time.Now()
	a.mu.Unlock()

	if a.logger != nil {
		modeTag := "foreground"
		if usingManaged {
			modeTag = "background-locked"
		}
		a.logger.Logf("doubao_work CDP connected [%s]: %s (%s)", modeTag, chosen.Title, chosen.URL)
	}
	if (!prevConn || prevSID != newSID) && a.hub != nil {
		a.hub.BroadcastState()
	}
	return sess, true, nil
}

func (a *Adapter) dropSession(sess *cdp.CDPSession, reason string) {
	if sess != nil {
		sess.Close()
	}
	a.mu.Lock()
	wasConn := a.connected
	if a.session == sess {
		a.session = nil
		a.currentTargetID = ""
	}
	a.connected = false
	a.lastErr = reason
	a.mu.Unlock()

	if wasConn {
		if a.logger != nil {
			a.logger.Logf("doubao_work CDP disconnected: %s", reason)
		}
		if a.hub != nil {
			a.hub.BroadcastState()
		}
	}
}

func (a *Adapter) readDOMState(ctx context.Context, sess *cdp.CDPSession) (doubaoDOMState, error) {
	var st doubaoDOMState
	if err := sess.Eval(ctx, doubaoStateJS, &st); err != nil {
		return st, err
	}
	return st, nil
}

type pollDecision struct {
	replyToForward        string
	forwardHasAttachments bool
	fromManualLocal       bool
	stateChanged          bool
	switchToBG            bool
	checkVisibleRebind    bool
	newSID                string
}

func (a *Adapter) reconcileDOMStateLocked(st doubaoDOMState, lockedID string) pollDecision {
	var dec pollDecision
	prevSID := ExtractSessionID(a.pageURL)
	if st.Href != "" {
		a.pageURL = st.Href
	}
	if st.Title != "" {
		a.pageTitle = st.Title
	}
	newSID := ExtractSessionID(a.pageURL)
	dec.newSID = newSID
	if prevSID != newSID {
		dec.stateChanged = true
	}

	isBG := a.currentTargetID != "" && a.currentTargetID == a.managedTargetID
	if lockedID != "" && !isBG && newSID != lockedID {
		// User switched the main DoubaoWork window to another chat; hand off locked session to a hidden background tab.
		// IMPORTANT: Do NOT overwrite baseline or clear awaitingReply here — they belong to the locked session
		// and must survive the handoff into the background tab.
		dec.switchToBG = true
		return dec
	}
	if isBG && !a.awaitingReply && !a.sawStreaming && (lockedID == "" || time.Since(a.lastFgCheckAt) >= 3*time.Second) {
		a.lastFgCheckAt = time.Now()
		dec.checkVisibleRebind = true
	}

	effectiveText := composeEffectiveReplyText(st)
	readyForForward := st.LastHasCopy || (st.HasQuestionPanel && len(st.Questions) > 0)

	if !a.hasBaseline {
		// Wait for an existing conversation's history to mount before snapshotting baseline,
		// otherwise old history appearing a tick later would look like a brand-new reply.
		if newSID != "" && newSID != "new" && st.RecvCount == 0 && st.SendCount == 0 && !st.HasQuestionPanel {
			return dec
		}
		a.hasBaseline = true
		a.baselineHref = st.Href
		a.baselineSendCount = st.SendCount
		a.baselineRecvCount = st.RecvCount
		a.baselineLastText = effectiveText
		a.baselineLastAttachSig = st.LastAttachSig
		a.candidateText = ""
		a.candidateAttachSig = ""
		a.stableTicks = 0
		a.sawStreaming = false
		return dec
	} else if st.Href != a.baselineHref {
		baseSID := ExtractSessionID(a.baselineHref)
		sameSession := newSID != "" && baseSID != "" && newSID == baseSID
		prevWasBlank := baseSID == "new"
		if sameSession || ((a.awaitingReply || st.SendCount > a.baselineSendCount) && prevWasBlank && newSID != "" && newSID != "new") {
			// Same conversation across scheme change (doubaowork:// <-> chrome://) or blank->assigned chat ID.
			a.baselineHref = st.Href
		} else {
			a.awaitingReply = false
			a.sawStreaming = false
			a.candidateText = ""
			a.candidateAttachSig = ""
			a.stableTicks = 0
			if newSID != "" && newSID != "new" && st.RecvCount == 0 && st.SendCount == 0 && !st.HasQuestionPanel {
				a.hasBaseline = false
				a.baselineHref = st.Href
				return dec
			}
			a.baselineHref = st.Href
			a.baselineSendCount = st.SendCount
			a.baselineRecvCount = st.RecvCount
			a.baselineLastText = effectiveText
			a.baselineLastAttachSig = st.LastAttachSig
			return dec
		}
	}

	// Watch for both dispatched replies (awaitingReply) and manual prompts sent directly in DoubaoWork.
	contentChanged := (effectiveText != "" && effectiveText != a.baselineLastText) ||
		(st.LastAttachSig != "" && st.LastAttachSig != a.baselineLastAttachSig)
	if st.RecvCount > 0 && (contentChanged || !st.LastHasCopy || (a.awaitingReply && st.RecvCount > a.baselineRecvCount)) {
		a.sawStreaming = true
	}
	isNewReply := (st.RecvCount > 0 && contentChanged) ||
		(st.HasQuestionPanel && contentChanged) ||
		(st.RecvCount > a.baselineRecvCount && (a.awaitingReply || a.sawStreaming))
	if !isNewReply && st.RecvCount > a.baselineRecvCount && !contentChanged && !a.awaitingReply && !a.sawStreaming {
		// User scrolled up to load older paginated history while the latest message stayed identical.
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
			hashScope := newSID
			if hashScope == "" {
				hashScope = st.Href
			}
			hash := core.Sha256Hex([]byte(hashScope + "|" + st.QuestionID + "|" + effectiveText + "|" + st.LastAttachSig))
			wasManual := a.awaitingManualLocal
			a.awaitingReply = false
			a.awaitingManualLocal = false
			a.sawStreaming = false
			a.baselineSendCount = st.SendCount
			a.baselineRecvCount = st.RecvCount
			a.baselineLastText = effectiveText
			a.baselineLastAttachSig = st.LastAttachSig
			a.candidateText = ""
			a.candidateAttachSig = ""
			a.stableTicks = 0
			if hash != a.lastForwardedHash {
				a.lastForwardedHash = hash
				dec.replyToForward = effectiveText
				dec.forwardHasAttachments = st.LastAttachSig != ""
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

	sess, _, err := a.ensureSession(ctx)
	if err != nil {
		return
	}
	st, err := a.readDOMState(ctx, sess)
	if err != nil {
		a.dropSession(sess, err.Error())
		return
	}

	lockedID := a.lockedSessionID()

	a.mu.Lock()
	dec := a.reconcileDOMStateLocked(st, lockedID)
	a.mu.Unlock()

	if dec.switchToBG {
		if a.logger != nil {
			a.logger.Logf("doubao_work visible tab moved to %q (locked=%q); switching to hidden background tab", dec.newSID, lockedID)
		}
		a.dropSession(sess, "switching to background locked session")
		return
	}

	if dec.checkVisibleRebind {
		if lockedID == "" {
			a.dropSession(sess, "agent session unlocked")
			a.closeManagedTargetIfAny(ctx, a.managedTargetID)
			return
		}
		if ts, err := cdp.DiscoverCDPTargets(ctx, a.cdpBase); err == nil {
			for _, t := range ts {
				if t.Type == "page" && t.ID != a.managedTargetID && ExtractSessionID(t.URL) == lockedID {
					if a.logger != nil {
						a.logger.Logf("doubao_work visible tab returned to locked session %s; closing background tab", lockedID)
					}
					a.dropSession(sess, "visible tab returned to locked session")
					a.closeManagedTargetIfAny(ctx, a.managedTargetID)
					return
				}
			}
		}
	}

	if (dec.replyToForward != "" || dec.forwardHasAttachments) && a.hub != nil {
		var attachments []core.AdapterAttachment
		if dec.forwardHasAttachments {
			extCtx, extCancel := context.WithTimeout(context.Background(), 15*time.Second)
			attachments = a.extractLastAttachments(extCtx, sess)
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
			a.logger.Logf("doubao_work reply completed while bridging paused; skipped outbox")
		}
	} else if dec.stateChanged && a.hub != nil {
		a.hub.BroadcastState()
	}
}

func (a *Adapter) extractLastAttachments(ctx context.Context, sess *cdp.CDPSession) []core.AdapterAttachment {
	var items []doubaoExtractedAttachment
	if err := sess.Eval(ctx, doubaoExtractAttachmentsJS, &items); err != nil {
		if a.logger != nil {
			a.logger.Logf("WARN: doubao_work attachment extraction failed: %v", err)
		}
		return nil
	}
	out := make([]core.AdapterAttachment, 0, len(items))
	for _, it := range items {
		if it.LocalPath != "" {
			name := it.Name
			if name == "" {
				name = filepath.Base(it.LocalPath)
			}
			out = append(out, core.AdapterAttachment{
				Name:      name,
				LocalPath: it.LocalPath,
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

// Dispatch pushes an inbound Gemini message (+ attachments) into the active or locked DoubaoWork chat tab.
func (a *Adapter) Dispatch(ctx context.Context, msg *core.Message) error {
	a.dispatchMu.Lock()
	defer a.dispatchMu.Unlock()

	sess, _, err := a.ensureSession(ctx)
	if err != nil {
		return err
	}

	lockedID := a.lockedSessionID()

	// Wait briefly if DoubaoWork is actively streaming a prior answer.
	waitDeadline := time.Now().Add(15 * time.Second)
	var pre doubaoDOMState
	for {
		pre, err = a.readDOMState(ctx, sess)
		if err != nil {
			a.dropSession(sess, err.Error())
			return err
		}
		if lockedID != "" && ExtractSessionID(pre.Href) != lockedID {
			// Visible tab navigated away right before Dispatch; drop and re-acquire background locked tab.
			a.dropSession(sess, "re-pinning locked session")
			sess, _, err = a.ensureSession(ctx)
			if err != nil {
				return err
			}
			continue
		}
		isStreaming := pre.RecvCount > 0 && pre.LastHasBar && !pre.LastHasCopy && !pre.HasQuestionPanel
		if !isStreaming || time.Now().After(waitDeadline) {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}

	if pre.HasQuestionPanel && len(pre.Questions) > 0 {
		return a.answerQuestionPanel(ctx, sess, pre, msg)
	}

	if !pre.HasEditor {
		return errors.New("doubao chat input editor not found")
	}

	// Focus ProseMirror editor first.
	var focused bool
	if err := sess.Eval(ctx, `(() => {
	  const ed = document.querySelector('[data-testid="chat_input_input"] .tiptap.ProseMirror');
	  if (!ed) return false;
	  ed.focus();
	  return true;
	})()`, &focused); err != nil {
		a.dropSession(sess, err.Error())
		return err
	}
	if !focused {
		return errors.New("failed to focus doubao editor")
	}

	// Attach any inbound files via ClipboardEvent('paste') + DataTransfer.
	for _, fname := range msg.Files {
		safe := core.SafeName(fname)
		fullPath := filepath.Join(a.dataRoot, "inbox", msg.ID, "files", safe)
		raw, err := os.ReadFile(fullPath)
		if err != nil {
			return fmt.Errorf("read attachment %s: %w", safe, err)
		}
		beforeAttach := pre.AttachCount
		if stNow, err := a.readDOMState(ctx, sess); err == nil {
			beforeAttach = stNow.AttachCount
		}
		if err := a.pasteAttachment(ctx, sess, safe, raw); err != nil {
			return fmt.Errorf("paste attachment %s: %w", safe, err)
		}
		attachDeadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(attachDeadline) {
			stNow, err := a.readDOMState(ctx, sess)
			if err == nil && stNow.AttachCount > beforeAttach {
				break
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(200 * time.Millisecond):
			}
		}
	}

	// Insert prompt text without triggering Enter submit.
	if strings.TrimSpace(msg.Text) != "" {
		if err := sess.Eval(ctx, `(() => {
		  const ed = document.querySelector('[data-testid="chat_input_input"] .tiptap.ProseMirror');
		  if (ed) ed.focus();
		})()`, nil); err != nil {
			a.dropSession(sess, err.Error())
			return err
		}
		if err := sess.InsertText(ctx, msg.Text); err != nil {
			a.dropSession(sess, err.Error())
			return err
		}
	}

	// Set baseline BEFORE clicking send so we never miss fast transitions.
	a.mu.Lock()
	a.hasBaseline = true
	a.baselineHref = pre.Href
	a.baselineSendCount = pre.SendCount
	a.baselineRecvCount = pre.RecvCount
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

	// Wait for send button to appear and become enabled, then click it.
	btnDeadline := time.Now().Add(4 * time.Second)
	clicked := false
	for time.Now().Before(btnDeadline) {
		var res struct {
			Found    bool `json:"found"`
			Disabled bool `json:"disabled"`
			Clicked  bool `json:"clicked"`
		}
		err := sess.Eval(ctx, `(() => {
		  const btn = document.querySelector('[data-testid="chat_input"]:not([data-input-engine-input-id^="interaction-ask:"]) [data-testid="chat_input_send_button"]');
		  if (!btn) return {found: false, disabled: true, clicked: false};
		  const dis = !!(btn.disabled || btn.getAttribute('aria-disabled') === 'true');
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
		return errors.New("doubao send button did not become clickable")
	}

	// Verify submission actually occurred.
	verifyDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(verifyDeadline) {
		after, err := a.readDOMState(ctx, sess)
		if err != nil {
			return nil
		}
		if after.SendCount > pre.SendCount || after.Href != pre.Href || (after.EditorText == "" && !after.SendBtnPresent) {
			if a.logger != nil {
				a.logger.Logf("doubao_work dispatched msg %s (chars=%d, files=%d)", msg.ID, len([]rune(msg.Text)), len(msg.Files))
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
	return errors.New("doubao message send confirmation timed out")
}

var fallbackMIME = map[string]string{
	".md":   "text/markdown",
	".txt":  "text/plain",
	".csv":  "text/csv",
	".json": "application/json",
	".yaml": "text/yaml",
	".yml":  "text/yaml",
	".xml":  "application/xml",
	".html": "text/html",
	".htm":  "text/html",
	".pdf":  "application/pdf",
	".docx": "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
	".xlsx": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
	".zip":  "application/zip",
	".py":   "text/x-python",
	".go":   "text/x-go",
	".js":   "text/javascript",
	".ts":   "text/typescript",
	".sh":   "application/x-sh",
}

func (a *Adapter) pasteAttachment(ctx context.Context, sess *cdp.CDPSession, filename string, data []byte) error {
	ext := strings.ToLower(filepath.Ext(filename))
	ctype := fallbackMIME[ext]
	if ctype == "" {
		ctype = mime.TypeByExtension(ext)
	}
	if ctype == "" {
		ctype = "application/octet-stream"
	}
	b64 := base64.StdEncoding.EncodeToString(data)
	nameJSON, _ := json.Marshal(filename)
	mimeJSON, _ := json.Marshal(ctype)
	b64JSON, _ := json.Marshal(b64)

	js := fmt.Sprintf(`(() => {
	  const ed = document.querySelector('[data-testid="chat_input_input"] .tiptap.ProseMirror');
	  if (!ed) return false;
	  ed.focus();
	  const bin = atob(%s);
	  const bytes = new Uint8Array(bin.length);
	  for (let i = 0; i < bin.length; i++) bytes[i] = bin.charCodeAt(i);
	  const file = new File([bytes], %s, { type: %s });
	  const dt = new DataTransfer();
	  dt.items.add(file);
	  const ev = new ClipboardEvent('paste', { bubbles: true, cancelable: true, clipboardData: dt });
	  ed.dispatchEvent(ev);
	  return true;
	})()`, string(b64JSON), string(nameJSON), string(mimeJSON))

	var ok bool
	if err := sess.Eval(ctx, js, &ok); err != nil {
		return err
	}
	if !ok {
		return errors.New("editor missing for attachment paste")
	}
	return nil
}
