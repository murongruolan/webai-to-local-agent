package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// AgentAdapter defines the Phase 3 pluggable local-agent push adapter interface
// (e.g., Doubao Work CDP, WorkBuddy Electron CDP, Codex CLI, dsh).
type AgentAdapter interface {
	Name() string
	Mode() string // "passive_file" | "active_push"
	Dispatch(ctx context.Context, msg *Message) error
}

// AdapterInfo describes a registered local-agent adapter and its live status.
type AdapterInfo struct {
	Name      string `json:"name"`
	Label     string `json:"label"`
	Mode      string `json:"mode"`
	Connected bool   `json:"connected"`
	Detail    string `json:"detail,omitempty"`
	SessionID string `json:"session_id,omitempty"`
}

// AdapterAttachment represents a file or in-memory payload captured from a local-agent reply.
type AdapterAttachment struct {
	Name      string
	LocalPath string
	Data      []byte
}

// AdapterStatusProvider is optionally implemented by adapters to expose richer UI status.
type AdapterStatusProvider interface {
	Info() AdapterInfo
}

// AdapterLifecycle is optionally implemented by active adapters that maintain background watchers.
type AdapterLifecycle interface {
	Activate()
	Deactivate()
}

// AgentSessionLockAware is optionally implemented by adapters that support pinning a specific local conversation.
type AgentSessionLockAware interface {
	OnLockedSessionChanged(sessionID string)
}

// FileQueueAdapter is the default Phase 1-2 adapter: persists tasks into bridge/inbox
// and waits for explicit ACK (/bridge/inbox/ack or .done) or /workbench interaction.
type FileQueueAdapter struct{}

func (a *FileQueueAdapter) Name() string { return "file_queue" }
func (a *FileQueueAdapter) Mode() string { return "passive_file" }
func (a *FileQueueAdapter) Info() AdapterInfo {
	return AdapterInfo{
		Name:      a.Name(),
		Label:     "本地控制台 / 文件队列 (file_queue)",
		Mode:      a.Mode(),
		Connected: true,
		Detail:    "通过桌面“对话”页或 bridge/inbox 目录收发",
	}
}
func (a *FileQueueAdapter) Dispatch(_ context.Context, _ *Message) error {
	return nil
}

type wsClient struct {
	id          string
	role        string // "extension" | "admin"
	browser     string
	tabID       int
	pageURL     string
	sessionID   string
	connectedAt string
	lastPingAt  string
	conn        *websocket.Conn
	writeMu     sync.Mutex
}

func extractSessionID(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) == 1 && parts[0] == "" {
		return ""
	}
	// ChatGPT: /c/<id>, /g/<slug>/c/<id>, /gpts/.../c/<id>
	if strings.HasSuffix(host, "chatgpt.com") || strings.HasSuffix(host, "chat.openai.com") {
		for i := 0; i+1 < len(parts); i++ {
			if parts[i] == "c" && parts[i+1] != "" {
				return parts[i+1]
			}
		}
		return ""
	}
	// Gemini: /app/<id>, /u/<n>/app/<id>, /gem/<gid>/<id>
	if len(parts) >= 2 && parts[0] == "u" {
		parts = parts[2:]
	}
	if len(parts) >= 2 && parts[0] == "app" && parts[1] != "" {
		return parts[1]
	}
	if len(parts) >= 3 && parts[0] == "gem" && parts[2] != "" {
		return parts[2]
	}
	return ""
}

func (c *wsClient) sendJSON(v any) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = c.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	return c.conn.WriteJSON(v)
}

type Hub struct {
	store     *Store
	logger    *Logger
	startTime time.Time

	mu             sync.RWMutex
	extClients     map[string]*wsClient
	activeExtID    string
	adminClients   map[string]*wsClient
	adapters       map[string]AgentAdapter
	adapterOrder   []string
	onStateChanged func(BridgeState)
	onUIUpdate     func()

	outboundNotify chan struct{}
	inboundNotify  chan struct{}
	stopCh         chan struct{}
}

func NewHub(store *Store, logger *Logger) *Hub {
	h := &Hub{
		store:          store,
		logger:         logger,
		startTime:      time.Now(),
		extClients:     make(map[string]*wsClient),
		adminClients:   make(map[string]*wsClient),
		adapters:       make(map[string]AgentAdapter),
		outboundNotify: make(chan struct{}, 1),
		inboundNotify:  make(chan struct{}, 1),
		stopCh:         make(chan struct{}),
	}
	h.RegisterAdapter(&FileQueueAdapter{})
	logger.SetHook(func(line string) {
		h.broadcastAdmin(WSFrame{Type: "log", Detail: line})
		h.notifyUI()
	})
	return h
}

func (h *Hub) RegisterAdapter(a AgentAdapter) {
	if a == nil {
		return
	}
	h.mu.Lock()
	if _, exists := h.adapters[a.Name()]; !exists {
		h.adapterOrder = append(h.adapterOrder, a.Name())
	}
	h.adapters[a.Name()] = a
	h.mu.Unlock()
}

func (h *Hub) SetOnStateChanged(fn func(BridgeState)) {
	h.mu.Lock()
	h.onStateChanged = fn
	h.mu.Unlock()
}

func (h *Hub) SetOnUIUpdate(fn func()) {
	h.mu.Lock()
	h.onUIUpdate = fn
	h.mu.Unlock()
}

func (h *Hub) notifyUI() {
	h.mu.RLock()
	fn := h.onUIUpdate
	h.mu.RUnlock()
	if fn != nil {
		fn()
	}
}

func (h *Hub) Start() {
	st := h.store.State()
	h.mu.RLock()
	active := h.adapters[st.ActiveTarget]
	h.mu.RUnlock()
	if active == nil {
		st = h.store.SetActiveTarget("file_queue")
		h.mu.RLock()
		active = h.adapters[st.ActiveTarget]
		h.mu.RUnlock()
	}
	if lc, ok := active.(AdapterLifecycle); ok {
		lc.Activate()
	}
	go h.outboundLoop()
	go h.inboundLoop()
	go h.legacySyncLoop()
	go h.cleanupLoop()
}

func (h *Hub) Stop() {
	close(h.stopCh)
	h.mu.Lock()
	for _, c := range h.extClients {
		_ = c.conn.Close()
	}
	for _, c := range h.adminClients {
		_ = c.conn.Close()
	}
	adapters := make([]AgentAdapter, 0, len(h.adapters))
	for _, a := range h.adapters {
		adapters = append(adapters, a)
	}
	h.mu.Unlock()
	for _, a := range adapters {
		if lc, ok := a.(AdapterLifecycle); ok {
			lc.Deactivate()
		}
	}
}

// SetActiveTarget switches the active local-agent adapter at runtime without restarting the hub.
func (h *Hub) SetActiveTarget(target string) (BridgeState, error) {
	target = strings.TrimSpace(target)
	prevName := h.store.State().ActiveTarget
	h.mu.RLock()
	next, ok := h.adapters[target]
	prev := h.adapters[prevName]
	h.mu.RUnlock()
	if !ok || next == nil {
		return h.store.State(), fmt.Errorf("unknown adapter target %q", target)
	}
	if prev != nil && prev.Name() != next.Name() {
		if lc, ok := prev.(AdapterLifecycle); ok {
			lc.Deactivate()
		}
	}
	st := h.store.SetActiveTarget(next.Name())
	if prevName != next.Name() && next.Mode() == "active_push" {
		if skipped := h.store.DiscardPendingInboundExceptTarget(next.Name()); skipped > 0 {
			h.logger.Logf("discarded %d stale inbound message(s) from %q before activating %s", skipped, prevName, next.Name())
		}
	}
	if prev == nil || prev.Name() != next.Name() {
		if lc, ok := next.(AdapterLifecycle); ok {
			lc.Activate()
		}
	}
	h.logger.Logf("active target switched -> %s (mode=%s)", next.Name(), next.Mode())
	h.BroadcastState()
	h.BroadcastQueueUpdate()
	if st.Bridging && next.Mode() == "active_push" {
		h.TriggerInbound()
	}
	return st, nil
}

// EnqueueAdapterReply forwards a reply emitted by an active local-agent adapter into the Gemini outbox.
func (h *Hub) EnqueueAdapterReply(source, text string, files []string) (*Message, bool) {
	if strings.TrimSpace(text) == "" && len(files) == 0 {
		return nil, false
	}
	if hit, cmd := h.store.ContainsStopCommand(text); hit {
		h.store.SetBridging(false)
		h.logger.Logf("WARN: stop command (%s) emitted by adapter %s; bridging paused centrally", cmd, source)
		h.BroadcastState()
		h.BroadcastQueueUpdate()
		return nil, true
	}
	m := h.store.EnqueueOutbound("", source, text, files)
	h.logger.Logf("adapter reply queued -> outbox: %s (source=%s, len=%d, files=%d)", m.ID, source, len(text), len(files))
	if tripped, reason := h.store.EvaluateAutoStop(DirOutbound, source, text, len(files)); tripped {
		h.logger.Logf("WARN: auto-stop tripped (outbound): %s (msg %s kept queued)", reason, m.ID)
		h.BroadcastState()
		h.BroadcastQueueUpdate()
		return m, false
	}
	h.BroadcastState()
	h.BroadcastQueueUpdate()
	h.TriggerOutbound()
	return m, false
}

// EnqueueAdapterReplyWithAttachments persists captured local/in-memory attachments under outbox/<id>/
// and queues the adapter reply for delivery to Web Gemini.
func (h *Hub) EnqueueAdapterReplyWithAttachments(source, text string, attachments []AdapterAttachment) (*Message, bool) {
	if strings.TrimSpace(text) == "" && len(attachments) == 0 {
		return nil, false
	}
	if hit, cmd := h.store.ContainsStopCommand(text); hit {
		h.store.SetBridging(false)
		h.logger.Logf("WARN: stop command (%s) emitted by adapter %s; bridging paused centrally", cmd, source)
		h.BroadcastState()
		h.BroadcastQueueUpdate()
		return nil, true
	}
	id := h.store.ReserveID()
	saved, _ := saveOutboxAttachments(filepath.Join(h.store.root, "outbox", id), attachments, true, h.logger)
	trimmed := strings.TrimSpace(text)
	if trimmed == "" && len(saved) == 0 {
		return nil, false
	}
	if trimmed == "" {
		text = "（请查收附件）"
	}
	m := h.store.EnqueueOutbound(id, source, text, saved)
	h.logger.Logf("adapter reply queued -> outbox: %s (source=%s, len=%d, files=%d)", m.ID, source, len(text), len(saved))
	if tripped, reason := h.store.EvaluateAutoStop(DirOutbound, source, text, len(saved)); tripped {
		h.logger.Logf("WARN: auto-stop tripped (outbound): %s (msg %s kept queued)", reason, m.ID)
		h.BroadcastState()
		h.BroadcastQueueUpdate()
		return m, false
	}
	h.BroadcastState()
	h.BroadcastQueueUpdate()
	h.TriggerOutbound()
	return m, false
}

// RecordLocalTestReply saves a reply produced during a paused-bridge local test directly into
// the desktop conversation timeline (as already acked) so it never leaks to Web Gemini later.
func (h *Hub) RecordLocalTestReply(source, text string, attachments []AdapterAttachment) *Message {
	if strings.TrimSpace(text) == "" && len(attachments) == 0 {
		return nil
	}
	id := h.store.ReserveID()
	var saved []string
	if len(attachments) > 0 {
		saved, _ = saveOutboxAttachments(filepath.Join(h.store.root, "outbox", id), attachments, true, h.logger)
	}
	trimmed := strings.TrimSpace(text)
	if trimmed == "" && len(saved) == 0 {
		return nil
	}
	if trimmed == "" {
		text = "（请查收附件）"
	}
	m := h.store.RecordLocalOutboundReply(id, source, text, saved)
	h.logger.Logf("local-test reply captured -> chat: %s (source=%s, len=%d, files=%d)", m.ID, source, len(text), len(saved))
	h.BroadcastState()
	h.BroadcastQueueUpdate()
	return m
}

func (h *Hub) TriggerOutbound() {
	select {
	case h.outboundNotify <- struct{}{}:
	default:
	}
}

func (h *Hub) TriggerInbound() {
	select {
	case h.inboundNotify <- struct{}{}:
	default:
	}
}

func (h *Hub) RegisterExtension(conn *websocket.Conn, clientID, browser string, tabID int, pageURL string) *wsClient {
	now := time.Now().Format("15:04:05")
	if clientID == "" {
		clientID = fmt.Sprintf("ext-%d", time.Now().UnixMilli())
	}
	c := &wsClient{
		id:          clientID,
		role:        "extension",
		browser:     browser,
		tabID:       tabID,
		pageURL:     pageURL,
		sessionID:   extractSessionID(pageURL),
		connectedAt: now,
		lastPingAt:  now,
		conn:        conn,
	}
	pref := h.store.State().PreferredClientID
	h.mu.Lock()
	if old, ok := h.extClients[clientID]; ok {
		_ = old.conn.Close()
	}
	h.extClients[clientID] = c
	// Promote newly connected extension if none active, same id, or matches saved preferred client.
	if h.activeExtID == "" || h.extClients[h.activeExtID] == nil || h.activeExtID == clientID || (pref != "" && clientID == pref) {
		h.activeExtID = clientID
	}
	h.mu.Unlock()

	h.logger.Logf("extension connected: id=%s browser=%s tab=%d", clientID, browser, tabID)
	_ = c.sendJSON(h.buildStateFrame())
	h.broadcastAdmin(h.buildStateFrame())
	h.TriggerOutbound()
	return c
}

func (h *Hub) UnregisterExtension(clientID string) {
	h.mu.Lock()
	delete(h.extClients, clientID)
	if h.activeExtID == clientID {
		h.activeExtID = ""
		for id := range h.extClients {
			h.activeExtID = id
			break
		}
	}
	h.mu.Unlock()
	h.logger.Logf("extension disconnected: id=%s", clientID)
	h.broadcastAdmin(h.buildStateFrame())
}

func (h *Hub) SetActiveExtension(clientID string) bool {
	h.mu.Lock()
	_, ok := h.extClients[clientID]
	if ok {
		h.activeExtID = clientID
	}
	h.mu.Unlock()
	if ok {
		h.store.SetPreferredClientID(clientID)
		h.BroadcastState()
		h.TriggerOutbound()
	}
	return ok
}

func (h *Hub) UpdateExtensionPing(clientID, browser string, tabID int, pageURL, sessionID string) {
	h.mu.Lock()
	if c, ok := h.extClients[clientID]; ok {
		c.lastPingAt = time.Now().Format("15:04:05")
		if browser != "" {
			c.browser = browser
		}
		if tabID > 0 {
			c.tabID = tabID
		}
		if pageURL != "" {
			c.pageURL = pageURL
			c.sessionID = extractSessionID(pageURL)
		}
		if sessionID != "" {
			c.sessionID = sessionID
		}
	}
	h.mu.Unlock()
}

func (h *Hub) RegisterAdmin(conn *websocket.Conn) *wsClient {
	id := fmt.Sprintf("adm-%d", time.Now().UnixNano())
	c := &wsClient{
		id:          id,
		role:        "admin",
		connectedAt: time.Now().Format("15:04:05"),
		conn:        conn,
	}
	h.mu.Lock()
	h.adminClients[id] = c
	h.mu.Unlock()
	_ = c.sendJSON(h.buildStateFrame())
	return c
}

func (h *Hub) UnregisterAdmin(id string) {
	h.mu.Lock()
	delete(h.adminClients, id)
	h.mu.Unlock()
}

func (h *Hub) Sessions() []ExtensionSession {
	h.mu.RLock()
	out := make([]ExtensionSession, 0, len(h.extClients))
	for _, c := range h.extClients {
		out = append(out, ExtensionSession{
			ClientID:    c.id,
			Browser:     c.browser,
			TabID:       c.tabID,
			PageURL:     c.pageURL,
			SessionID:   c.sessionID,
			ConnectedAt: c.connectedAt,
			LastPingAt:  c.lastPingAt,
			Active:      c.id == h.activeExtID,
		})
	}
	h.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].Active != out[j].Active {
			return out[i].Active
		}
		if out[i].Browser != out[j].Browser {
			return out[i].Browser < out[j].Browser
		}
		return out[i].ClientID < out[j].ClientID
	})
	return out
}

func (h *Hub) DataRoot() string {
	return h.store.root
}

func (h *Hub) Store() *Store {
	return h.store
}

func (h *Hub) StartTime() time.Time {
	return h.startTime
}

func (h *Hub) LockedAgentSessionID() string {
	return h.store.State().LockedAgentSessionID
}

func (h *Hub) SetLockedAgentSessionID(sessionID string) BridgeState {
	st := h.store.SetLockedAgentSessionID(sessionID)
	h.logger.Logf("locked_agent_session_id set -> %q", st.LockedAgentSessionID)
	h.mu.RLock()
	active := h.adapters[st.ActiveTarget]
	h.mu.RUnlock()
	if aware, ok := active.(AgentSessionLockAware); ok {
		aware.OnLockedSessionChanged(st.LockedAgentSessionID)
	}
	h.BroadcastState()
	h.BroadcastQueueUpdate()
	return st
}

func (h *Hub) AdaptersInfo() []AdapterInfo {
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make([]AdapterInfo, 0, len(h.adapters))
	for _, name := range h.adapterOrder {
		a, ok := h.adapters[name]
		if !ok || a == nil {
			continue
		}
		if sp, ok := a.(AdapterStatusProvider); ok {
			out = append(out, sp.Info())
		} else {
			out = append(out, AdapterInfo{
				Name:  a.Name(),
				Label: a.Name(),
				Mode:  a.Mode(),
			})
		}
	}
	return out
}

func (h *Hub) StatusSnapshot() map[string]any {
	st := h.store.State()
	inTotal, inPending, outTotal, outPending, outDead := h.store.Counts()
	h.mu.RLock()
	activeExt := h.activeExtID
	extCount := len(h.extClients)
	activeClient := h.extClients[activeExt]
	activeSessionID := ""
	if activeClient != nil {
		activeSessionID = activeClient.sessionID
	}
	h.mu.RUnlock()

	waitingLocked := st.LockedSessionID != "" && activeClient != nil && activeSessionID != st.LockedSessionID

	cirMax := st.CircuitMaxSends
	if cirMax <= 0 {
		cirMax = CircuitMaxSends
	}
	cirMin := st.CircuitWindowMins
	if cirMin <= 0 {
		cirMin = CircuitWindowSecs / 60
	}

	retDays := st.RetentionDays
	if retDays <= 0 {
		retDays = 7
	}

	return map[string]any{
		"ok":                     true,
		"bridging":               st.Bridging,
		"auto_ack":               st.AutoAck,
		"auto_clean_disabled":    st.AutoCleanDisabled,
		"retention_days":         retDays,
		"circuit_disabled":       st.CircuitDisabled,
		"circuit_max_sends":      cirMax,
		"circuit_window_mins":    cirMin,
		"circuit_broken":         st.CircuitBroken,
		"circuit_reason":         st.CircuitReason,
		"active_target":            st.ActiveTarget,
		"locked_session_id":        st.LockedSessionID,
		"locked_agent_session_id":  st.LockedAgentSessionID,
		"active_session_id":        activeSessionID,
		"waiting_locked_session": waitingLocked,
		"active_client_id":       activeExt,
		"extension_connected":    extCount > 0,
		"extension_count":        extCount,
		"sessions":            h.Sessions(),
		"adapters":            h.AdaptersInfo(),
		"inbox_total":         inTotal,
		"inbox_pending":       inPending,
		"outbox_total":        outTotal,
		"outbox_pending":      outPending,
		"outbox_dead":         outDead,
		"uptime_s":            int(time.Since(h.startTime).Seconds()),
	}
}

func (h *Hub) buildStateFrame() WSFrame {
	return WSFrame{
		Type:      "state",
		Payload:   h.StatusSnapshot(),
		Timestamp: time.Now().UnixMilli(),
	}
}

func (h *Hub) BroadcastState() {
	frame := h.buildStateFrame()
	h.broadcastExtensions(frame)
	h.broadcastAdmin(frame)
	st := h.store.State()
	h.mu.RLock()
	fn := h.onStateChanged
	h.mu.RUnlock()
	if fn != nil {
		fn(st)
	}
	h.notifyUI()
}

func (h *Hub) BroadcastQueueUpdate() {
	h.broadcastAdmin(WSFrame{
		Type:      "queue_update",
		Payload:   h.AdminSnapshot(),
		Timestamp: time.Now().UnixMilli(),
	})
	h.notifyUI()
}

// CancelOutbound notifies connected browser extensions to abort any matching (or all, if id=="")
// in-flight outbound message that is waiting for page hydration or model generation to finish.
func (h *Hub) CancelOutbound(id string) {
	h.broadcastExtensions(WSFrame{
		Type:      "cancel_outbound",
		ID:        strings.TrimSpace(id),
		Timestamp: time.Now().UnixMilli(),
	})
}

func (h *Hub) AdminSnapshot() map[string]any {
	snap := h.StatusSnapshot()
	snap["inbox"] = h.store.ListInbound()
	snap["outbox"] = h.store.ListOutbound()
	snap["logs"] = h.logger.Recent()
	return snap
}

func (h *Hub) broadcastExtensions(frame WSFrame) {
	h.mu.RLock()
	clients := make([]*wsClient, 0, len(h.extClients))
	for _, c := range h.extClients {
		clients = append(clients, c)
	}
	h.mu.RUnlock()
	for _, c := range clients {
		if err := c.sendJSON(frame); err != nil {
			h.logger.FileOnly("ws ext send err: " + err.Error())
		}
	}
}

func (h *Hub) broadcastAdmin(frame WSFrame) {
	h.mu.RLock()
	clients := make([]*wsClient, 0, len(h.adminClients))
	for _, c := range h.adminClients {
		clients = append(clients, c)
	}
	h.mu.RUnlock()
	for _, c := range clients {
		_ = c.sendJSON(frame)
	}
}

// HandleInbound processes a reply captured from Web Gemini.
func (h *Hub) HandleInbound(source, text string, replyCount int, links []string, pageURL, idempotencyKey string, files map[string][]byte) (msg *Message, stopped bool, duplicate bool) {
	st := h.store.State()
	if !st.Bridging {
		return nil, false, false
	}

	if st.LockedSessionID != "" {
		sid := extractSessionID(pageURL)
		if sid != st.LockedSessionID {
			h.logger.FileOnly(fmt.Sprintf("ignored inbound from session %q (locked=%q)", sid, st.LockedSessionID))
			return nil, false, false
		}
	}

	// Stop command check happens centrally in the Go hub.
	if hit, cmd := h.store.ContainsStopCommand(text); hit {
		h.store.SetBridging(false)
		h.logger.Logf("WARN: stop command received (%s); bridging paused centrally", cmd)
		h.BroadcastState()
		return nil, true, false
	}

	if idempotencyKey == "" {
		idempotencyKey = sha256Hex([]byte(text))
	}
	m, created, dup := h.store.EnqueueInbound(text, replyCount, links, pageURL, idempotencyKey, files)
	if dup {
		return m, false, true
	}
	if created {
		h.logger.Logf("inbound queued: %s (from=%s files=%d chars=%d count=%d)",
			m.ID, source, len(m.Files), len([]rune(m.Text)), m.ReplyCount)
		tripped, reason := h.store.EvaluateAutoStop(DirInbound, source, m.Text, len(m.Files))
		if tripped {
			h.logger.Logf("WARN: auto-stop tripped (inbound): %s (msg %s kept queued)", reason, m.ID)
		} else {
			if ackMsg := h.store.TryOneTimeAutoAck(m.ID, m.Text, m.ReplyCount); ackMsg != nil {
				h.logger.Logf("auto-ack queued: %s", ackMsg.ID)
				h.TriggerOutbound()
			}
			h.TriggerInbound()
		}
		h.BroadcastState()
		h.BroadcastQueueUpdate()
	}
	return m, false, false
}

// EnqueueOutbound queues a reply/message for Gemini and immediately wakes the outbound scheduler.
func (h *Hub) EnqueueOutbound(id, source, text string, files []string) *Message {
	if isManualSource(source) {
		h.store.ResetGuardrailCounters()
	}
	m := h.store.EnqueueOutbound(id, source, text, files)
	h.logger.Logf("outbound queued: %s (source=%s files=%d chars=%d)", m.ID, m.Source, len(m.Files), len([]rune(m.Text)))
	h.TriggerOutbound()
	h.BroadcastState()
	h.BroadcastQueueUpdate()
	return m
}

func saveOutboxAttachments(outDir string, items []AdapterAttachment, bestEffort bool, logger *Logger) ([]string, error) {
	var saved []string
	used := make(map[string]int)
	for _, it := range items {
		raw := it.Data
		if len(raw) == 0 && strings.TrimSpace(it.LocalPath) != "" {
			var err error
			raw, err = os.ReadFile(it.LocalPath)
			if err != nil {
				if bestEffort {
					if logger != nil {
						logger.Logf("WARN: skip unreadable attachment %q: %v", it.LocalPath, err)
					}
					continue
				}
				return nil, fmt.Errorf("read %s: %w", it.LocalPath, err)
			}
		}
		if len(raw) == 0 && strings.TrimSpace(it.LocalPath) == "" {
			continue
		}
		base := strings.TrimSpace(it.Name)
		if base == "" && strings.TrimSpace(it.LocalPath) != "" {
			base = filepath.Base(it.LocalPath)
		}
		safe := SafeName(base)
		if n := used[safe]; n > 0 {
			ext := filepath.Ext(safe)
			stem := strings.TrimSuffix(safe, ext)
			safe = fmt.Sprintf("%s_%d%s", stem, n+1, ext)
		}
		used[safe]++

		if err := os.MkdirAll(outDir, 0o755); err != nil {
			if bestEffort {
				if logger != nil {
					logger.Logf("WARN: mkdir outbox dir failed: %v", err)
				}
				return saved, nil
			}
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(outDir, safe), raw, 0o644); err != nil {
			if bestEffort {
				if logger != nil {
					logger.Logf("WARN: write attachment %q failed: %v", safe, err)
				}
				continue
			}
			return nil, err
		}
		saved = append(saved, safe)
	}
	return saved, nil
}

// SendLocalWithFiles saves local attachment files synchronously and enqueues an outbound message.
func (h *Hub) SendLocalWithFiles(text string, localPaths []string, ackLatestInbound bool) (*Message, error) {
	id := h.store.ReserveID()
	items := make([]AdapterAttachment, 0, len(localPaths))
	for _, srcPath := range localPaths {
		items = append(items, AdapterAttachment{
			Name:      filepath.Base(srcPath),
			LocalPath: srcPath,
		})
	}
	saved, err := saveOutboxAttachments(filepath.Join(h.store.root, "outbox", id), items, false, h.logger)
	if err != nil {
		return nil, err
	}
	trimmed := strings.TrimSpace(text)
	if trimmed == "" && len(saved) == 0 {
		return nil, fmt.Errorf("消息与附件均为空")
	}
	if trimmed == "" {
		trimmed = "（请查收附件）"
	}
	if ackLatestInbound {
		activeTarget := h.store.State().ActiveTarget
		inList := h.store.ListInbound()
		for i := len(inList) - 1; i >= 0; i-- {
			if inList[i].Status == StatusQueued || inList[i].Status == StatusDispatched {
				h.store.AckInbound(inList[i].ID, true, "", false)
				if activeTarget != "file_queue" {
					break
				}
			}
		}
	}
	return h.EnqueueOutbound(id, "desktop-workbench", trimmed, saved), nil
}

// SendLocalToAgent queues a message (+ optional local files) authored in the desktop workbench
// directly to the currently active local Agent adapter (e.g. trae_cn / doubao_work / file_queue).
func (h *Hub) SendLocalToAgent(text string, localPaths []string) (*Message, error) {
	files := make(map[string][]byte, len(localPaths))
	used := make(map[string]int)
	for _, srcPath := range localPaths {
		raw, err := os.ReadFile(srcPath)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", srcPath, err)
		}
		safe := SafeName(filepath.Base(srcPath))
		if n := used[safe]; n > 0 {
			ext := filepath.Ext(safe)
			stem := strings.TrimSuffix(safe, ext)
			safe = fmt.Sprintf("%s_%d%s", stem, n+1, ext)
		}
		used[safe]++
		files[safe] = raw
	}
	trimmed := strings.TrimSpace(text)
	if trimmed == "" && len(files) == 0 {
		return nil, fmt.Errorf("消息与附件均为空")
	}
	if trimmed == "" {
		trimmed = "（请查收附件）"
	}
	h.store.ResetGuardrailCounters()
	m := h.store.EnqueueManualInbound("desktop-workbench", trimmed, files)
	h.logger.Logf("manual inbound queued -> %s: %s (files=%d chars=%d)", m.Target, m.ID, len(m.Files), len([]rune(m.Text)))
	h.TriggerInbound()
	h.BroadcastState()
	h.BroadcastQueueUpdate()
	return m, nil
}

// HandleExtensionFrame handles an incoming WebSocket message from the MV3 extension.
func (h *Hub) HandleExtensionFrame(client *wsClient, raw []byte) {
	var f WSFrame
	if err := json.Unmarshal(raw, &f); err != nil {
		h.logger.Logf("WARN: bad ws frame from %s: %v", client.id, err)
		return
	}

	switch f.Type {
	case "ping":
		h.UpdateExtensionPing(client.id, f.Browser, f.TabID, f.PageURL, f.SessionID)
		_ = client.sendJSON(WSFrame{Type: "pong", Timestamp: time.Now().UnixMilli()})

	case "sync":
		h.UpdateExtensionPing(client.id, f.Browser, f.TabID, f.PageURL, f.SessionID)
		_ = client.sendJSON(h.buildStateFrame())
		h.TriggerOutbound()

	case "session_changed":
		h.UpdateExtensionPing(client.id, f.Browser, f.TabID, f.PageURL, f.SessionID)
		h.BroadcastState()
		h.TriggerOutbound()

	case "set_locked_session":
		st := h.store.SetLockedSessionID(f.SessionID)
		h.logger.Logf("locked_session_id set -> %q (extension %s)", st.LockedSessionID, client.id)
		h.BroadcastState()
		h.BroadcastQueueUpdate()
		h.TriggerOutbound()

	case "bind_active":
		h.UpdateExtensionPing(client.id, f.Browser, f.TabID, f.PageURL, f.SessionID)
		h.SetActiveExtension(client.id)
		h.logger.Logf("extension %s bound as active session (tab=%d)", client.id, client.tabID)

	case "inbound_reply":
		h.mu.RLock()
		isActive := h.activeExtID == "" || h.activeExtID == client.id
		h.mu.RUnlock()
		if !isActive {
			h.logger.Logf("ignored inbound_reply from non-active extension %s", client.id)
			return
		}
		h.UpdateExtensionPing(client.id, f.Browser, f.TabID, f.PageURL, f.SessionID)
		st := h.store.State()
		if st.LockedSessionID != "" {
			sid := f.SessionID
			if sid == "" {
				sid = extractSessionID(f.PageURL)
			}
			if sid != st.LockedSessionID {
				_ = client.sendJSON(WSFrame{
					Type:           "inbound_ack",
					IdempotencyKey: f.IdempotencyKey,
					OK:             false,
					Detail:         "session_mismatch",
				})
				return
			}
		}
		m, stopped, dup := h.HandleInbound("extension:"+client.id, f.Text, f.ReplyCount, f.Links, f.PageURL, f.IdempotencyKey, nil)
		_ = client.sendJSON(WSFrame{
			Type:           "inbound_ack",
			ID:             idOf(m),
			IdempotencyKey: f.IdempotencyKey,
			OK:             !stopped,
			Detail:         ternary(stopped, "stopped", ternary(dup, "duplicate", "queued")),
		})

	case "outbound_ack":
		m, found, st := h.store.AckOutbound(f.ID, f.OK, f.Error, f.Fatal, f.Hold)
		if !found {
			return
		}
		if f.OK {
			h.logger.Logf("outbound acked: %s (attempts=%d)", m.ID, m.Attempts)
			if st.CircuitBroken {
				h.logger.Logf("WARN: circuit breaker tripped: %s", st.CircuitReason)
			}
			h.TriggerOutbound()
		} else if f.Hold {
			h.logger.Logf("outbound held (waiting locked session %q): %s", st.LockedSessionID, m.ID)
		} else {
			h.logger.Logf("outbound nack: %s status=%s attempts=%d err=%s", m.ID, m.Status, m.Attempts, m.LastError)
			if m.Status == StatusQueued {
				go func() {
					time.Sleep(4 * time.Second)
					h.TriggerOutbound()
				}()
			}
		}
		h.BroadcastState()
		h.BroadcastQueueUpdate()

	case "set_bridging":
		if f.Bridging != nil {
			h.store.SetBridging(*f.Bridging)
			h.logger.Logf("bridging set -> %v (extension %s)", *f.Bridging, client.id)
			if *f.Bridging && f.DiscardPending {
				n := h.store.DiscardPendingOutbound("")
				if n > 0 {
					h.logger.Logf("discard-pending cleared=%d on enable", n)
					h.CancelOutbound("")
				}
			}
			h.BroadcastState()
			h.BroadcastQueueUpdate()
			if *f.Bridging {
				h.TriggerOutbound()
				h.TriggerInbound()
			}
		}

	case "resume_circuit":
		h.store.ResumeCircuit()
		h.logger.Logf("circuit breaker resumed by extension %s", client.id)
		h.BroadcastState()
		h.BroadcastQueueUpdate()
		h.TriggerOutbound()
		h.TriggerInbound()

	case "agent_log":
		h.logger.Logf("[%s] %s | %s", f.Level, f.Event, f.Detail)
	}
}

func idOf(m *Message) string {
	if m == nil {
		return ""
	}
	return m.ID
}

func ternary(cond bool, a, b string) string {
	if cond {
		return a
	}
	return b
}

func (h *Hub) outboundLoop() {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-h.stopCh:
			return
		case <-h.outboundNotify:
			h.dispatchOneOutbound()
		case <-ticker.C:
			h.dispatchOneOutbound()
		}
	}
}

func (h *Hub) dispatchOneOutbound() {
	h.mu.RLock()
	activeID := h.activeExtID
	client := h.extClients[activeID]
	clientSession := ""
	if client != nil {
		clientSession = client.sessionID
	}
	h.mu.RUnlock()

	if client == nil {
		return
	}
	st := h.store.State()
	if st.LockedSessionID != "" && clientSession != st.LockedSessionID {
		// Hold queued outbound messages until user switches back to the locked Gemini session.
		return
	}
	msg, ok := h.store.ClaimNextOutbound(time.Now())
	if !ok || msg == nil {
		return
	}
	wireMsg := *msg
	hdr, round := h.store.NextReminderHeader(DirOutbound, msg.ID, msg.Source)
	if hdr != "" {
		wireMsg.Text = hdr + "\n" + wireMsg.Text
	}
	err := client.sendJSON(WSFrame{
		Type:      "dispatch_outbound",
		ID:        wireMsg.ID,
		Message:   &wireMsg,
		Timestamp: time.Now().UnixMilli(),
	})
	if err != nil {
		h.logger.Logf("dispatch_outbound ws write failed for %s: %v", msg.ID, err)
		h.store.AckOutbound(msg.ID, false, "ws write failed: "+err.Error(), false, false)
		return
	}
	if hdr != "" {
		h.logger.Logf("outbound dispatched -> ext(%s): %s (attempt %d, files=%d, reminder_round=%d)", client.id, msg.ID, msg.Attempts, len(msg.Files), round)
	} else {
		h.logger.Logf("outbound dispatched -> ext(%s): %s (attempt %d, files=%d)", client.id, msg.ID, msg.Attempts, len(msg.Files))
	}
	h.BroadcastQueueUpdate()
}

func (h *Hub) inboundLoop() {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-h.stopCh:
			return
		case <-h.inboundNotify:
			h.dispatchPendingInbound()
		case <-ticker.C:
			h.dispatchPendingInbound()
		}
	}
}

func (h *Hub) dispatchPendingInbound() {
	st := h.store.State()
	h.mu.RLock()
	adapter := h.adapters[st.ActiveTarget]
	h.mu.RUnlock()
	if adapter == nil || adapter.Mode() == "passive_file" {
		// Passive file queue mode: message remains queued in bridge/inbox until ACKed.
		return
	}
	for {
		msg, ok := h.store.ClaimNextInbound(time.Now())
		if !ok || msg == nil {
			return
		}
		wireMsg := *msg
		hdr, round := h.store.NextReminderHeader(DirInbound, msg.ID, msg.Source)
		if hdr != "" {
			wireMsg.Text = hdr + "\n" + wireMsg.Text
			h.logger.Logf("inbound header reminder injected -> %s (msg=%s, round=%d)", adapter.Name(), msg.ID, round)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		err := adapter.Dispatch(ctx, &wireMsg)
		cancel()
		if err != nil {
			if errors.Is(err, ErrAdapterHold) {
				h.store.HoldInbound(msg.ID, err.Error())
				h.BroadcastQueueUpdate()
				return
			}
			h.logger.Logf("adapter %s dispatch failed for %s: %v", adapter.Name(), msg.ID, err)
			h.store.AckInbound(msg.ID, false, err.Error(), false)
			h.BroadcastQueueUpdate()
			return
		}
		h.store.AckInbound(msg.ID, true, "", false)
		h.BroadcastQueueUpdate()
	}
}

func (h *Hub) legacySyncLoop() {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-h.stopCh:
			return
		case <-ticker.C:
			newOut, newDone := h.store.SyncLegacyDisk()
			if newOut > 0 {
				h.logger.Logf("synced %d new outbound item(s) from legacy index.json", newOut)
				h.TriggerOutbound()
			}
			if newOut > 0 || newDone > 0 {
				h.BroadcastState()
				h.BroadcastQueueUpdate()
			}
		}
	}
}

func (h *Hub) RunCleanup(force bool) (int, int) {
	inRemoved, outRemoved := h.store.CleanupExpired(time.Now(), force)
	if inRemoved > 0 || outRemoved > 0 {
		h.logger.Logf("auto-cleanup removed expired history: inbox=%d outbox=%d", inRemoved, outRemoved)
		h.BroadcastState()
		h.BroadcastQueueUpdate()
	}
	return inRemoved, outRemoved
}

func (h *Hub) cleanupLoop() {
	// Run once shortly after startup, then every 6 hours.
	h.RunCleanup(false)
	ticker := time.NewTicker(6 * time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-h.stopCh:
			return
		case <-ticker.C:
			h.RunCleanup(false)
		}
	}
}
