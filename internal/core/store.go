package core

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

var safeNameRe = regexp.MustCompile(`[<>:"|?*\x00-\x1f]`)

type diskWrite struct {
	Path string
	Data []byte
	OnOK func()
}

type legacyOutboxItem struct {
	ID        string   `json:"id"`
	Text      string   `json:"text"`
	Files     []string `json:"files"`
	Discarded bool     `json:"discarded,omitempty"`
}

type legacyInboxTask struct {
	ID         string   `json:"id"`
	Text       string   `json:"text"`
	ReplyCount int      `json:"reply_count"`
	Links      []string `json:"links"`
	Files      []string `json:"files"`
	PageURL    string   `json:"page_url"`
	Created    string   `json:"created"`
}

type Store struct {
	root   string
	logger *Logger

	mu       sync.RWMutex
	state    BridgeState
	inbound  map[string]*Message
	outbound map[string]*Message
	lastSeq  int64

	lastIndexHash  string
	lastIndexMtime time.Time

	autoOutRounds    int
	autoInRounds     int
	lastCountedOutID string
	lastCountedInID  string
	lastHeaderOutID  string
	lastHeaderOut    string
	lastHeaderInID   string
	lastHeaderIn     string
	outChitStreak    int
	inChitStreak     int
	lastGuardDetail  string

	writeMu sync.RWMutex
	closed  bool
	writeCh chan diskWrite
	doneCh  chan struct{}
}

func NewStore(root string, logger *Logger) *Store {
	s := &Store{
		root:     root,
		logger:   logger,
		inbound:  make(map[string]*Message),
		outbound: make(map[string]*Message),
		writeCh:  make(chan diskWrite, 2048),
		doneCh:   make(chan struct{}),
		state: BridgeState{
			Bridging:     true,
			AutoAck:      true,
			ActiveTarget: "file_queue",
		},
	}
	_ = os.MkdirAll(filepath.Join(root, "inbox"), 0o755)
	_ = os.MkdirAll(filepath.Join(root, "outbox"), 0o755)
	_ = os.MkdirAll(filepath.Join(root, "queue", DirInbound), 0o755)
	_ = os.MkdirAll(filepath.Join(root, "queue", DirOutbound), 0o755)

	go s.writeWorker()
	s.loadAll()
	return s
}

func (s *Store) Root() string {
	return s.root
}

func (s *Store) Close() {
	s.writeMu.Lock()
	if !s.closed {
		s.closed = true
		close(s.writeCh)
	}
	s.writeMu.Unlock()
	<-s.doneCh
}

func (s *Store) writeWorker() {
	defer close(s.doneCh)
	for w := range s.writeCh {
		if w.Path != "" {
			s.writeAtomic(w.Path, w.Data)
		}
		if w.OnOK != nil {
			w.OnOK()
		}
	}
}

func (s *Store) flushWrites() {
	done := make(chan struct{})
	s.writeMu.RLock()
	if s.closed {
		s.writeMu.RUnlock()
		return
	}
	s.writeCh <- diskWrite{OnOK: func() { close(done) }}
	s.writeMu.RUnlock()
	<-done
}

func (s *Store) writeAtomic(path string, data []byte) {
	defer func() { _ = recover() }()
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		if s.logger != nil {
			s.logger.Logf("write tmp failed %s: %v", tmp, err)
		}
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.WriteFile(path, data, 0o644)
		_ = os.Remove(tmp)
	}
}

func (s *Store) asyncWrite(path string, data []byte, onOK func()) {
	s.writeMu.RLock()
	if s.closed {
		s.writeMu.RUnlock()
		s.writeAtomic(path, data)
		if onOK != nil {
			onOK()
		}
		return
	}
	select {
	case s.writeCh <- diskWrite{Path: path, Data: data, OnOK: onOK}:
		s.writeMu.RUnlock()
	default:
		s.writeMu.RUnlock()
		if s.logger != nil {
			s.logger.Logf("WARN: write queue full, fallback sync write %s", path)
		}
		s.writeAtomic(path, data)
		if onOK != nil {
			onOK()
		}
	}
}

func SafeName(n string) string {
	n = strings.ReplaceAll(n, "\\", "/")
	if i := strings.LastIndex(n, "/"); i >= 0 {
		n = n[i+1:]
	}
	n = safeNameRe.ReplaceAllString(n, "_")
	n = strings.TrimSpace(n)
	if n == "" || n == "." || n == ".." {
		n = "file.bin"
	}
	if len(n) > 120 {
		n = n[:120]
	}
	return n
}

func Sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func sha256Hex(b []byte) string {
	return Sha256Hex(b)
}

func (s *Store) nextIDLocked(now time.Time) string {
	ms := now.UnixMilli()
	if ms <= s.lastSeq {
		ms = s.lastSeq + 1
	}
	s.lastSeq = ms
	t := time.UnixMilli(ms)
	return t.Format("20060102-150405") + fmt.Sprintf("-%03d", ms%1000)
}

func (s *Store) ReserveID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.nextIDLocked(time.Now())
}

func (s *Store) loadAll() {
	s.mu.Lock()
	defer s.mu.Unlock()

	if raw, err := os.ReadFile(filepath.Join(s.root, "state.json")); err == nil {
		var st BridgeState
		if json.Unmarshal(raw, &st) == nil {
			if st.ActiveTarget == "" {
				st.ActiveTarget = "file_queue"
			}
			// Clear stale low-threshold (4/10min) circuit trip after upgrading threshold.
			if st.CircuitBroken && strings.Contains(st.CircuitReason, "10分钟内") {
				st.CircuitBroken = false
				st.CircuitReason = ""
				st.RecentOutboundTimes = nil
			}
			s.state = st
		}
	}

	s.loadDirLocked(DirInbound, s.inbound)
	s.loadDirLocked(DirOutbound, s.outbound)

	migratedFlag := filepath.Join(s.root, "v3_migrated.flag")
	if _, err := os.Stat(migratedFlag); err != nil {
		s.bootstrapLegacyLocked()
		_ = os.WriteFile(migratedFlag, []byte(time.Now().Format(time.RFC3339)), 0o644)
	}

	// Track current outbox/index.json hash to avoid spurious reloads.
	idxPath := filepath.Join(s.root, "outbox", "index.json")
	if raw, err := os.ReadFile(idxPath); err == nil {
		s.lastIndexHash = sha256Hex(raw)
		if fi, err2 := os.Stat(idxPath); err2 == nil {
			s.lastIndexMtime = fi.ModTime()
		}
	}
}

func (s *Store) loadDirLocked(dir string, target map[string]*Message) {
	qDir := filepath.Join(s.root, "queue", dir)
	entries, err := os.ReadDir(qDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(qDir, e.Name()))
		if err != nil {
			continue
		}
		var m Message
		if json.Unmarshal(raw, &m) != nil || m.ID == "" {
			continue
		}
		// Recover any message stuck mid-flight across an unexpected crash.
		if m.Status == StatusDispatched {
			m.Status = StatusQueued
			m.UpdatedAt = time.Now().Format(time.RFC3339)
			s.persistMsgLocked(&m)
		}
		target[m.ID] = &m
	}
}

func (s *Store) bootstrapLegacyLocked() {
	nowStr := time.Now().Format(time.RFC3339)
	if entries, err := os.ReadDir(filepath.Join(s.root, "inbox")); err == nil {
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			id := e.Name()
			if _, exists := s.inbound[id]; exists {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(s.root, "inbox", id, "message.json"))
			if err != nil {
				continue
			}
			var lt legacyInboxTask
			if json.Unmarshal(raw, &lt) != nil {
				continue
			}
			status := StatusQueued
			ackedAt := ""
			if _, doneErr := os.Stat(filepath.Join(s.root, "inbox", id, ".done")); doneErr == nil {
				status = StatusAcked
				ackedAt = nowStr
			}
			m := &Message{
				ID:         id,
				Direction:  DirInbound,
				Source:     "gemini-web",
				Target:     s.state.ActiveTarget,
				Text:       lt.Text,
				Files:      nonNilSlice(lt.Files),
				Links:      nonNilSlice(lt.Links),
				ReplyCount: lt.ReplyCount,
				PageURL:    lt.PageURL,
				Status:     status,
				CreatedAt:  lt.Created,
				UpdatedAt:  nowStr,
				AckedAt:    ackedAt,
			}
			s.inbound[id] = m
			s.persistMsgLocked(m)
		}
	}

	idxPath := filepath.Join(s.root, "outbox", "index.json")
	if raw, err := os.ReadFile(idxPath); err == nil {
		var items []legacyOutboxItem
		if json.Unmarshal(raw, &items) == nil {
			for _, it := range items {
				if it.ID == "" {
					continue
				}
				if _, exists := s.outbound[it.ID]; exists {
					continue
				}
				status := StatusAcked // pre-v3 items were already sent or superseded
				if it.Discarded {
					status = StatusDiscarded
				}
				m := &Message{
					ID:        it.ID,
					Direction: DirOutbound,
					Source:    "legacy",
					Target:    "gemini-web",
					Text:      it.Text,
					Files:     nonNilSlice(it.Files),
					Status:    status,
					CreatedAt: nowStr,
					UpdatedAt: nowStr,
				}
				s.outbound[it.ID] = m
				s.persistMsgLocked(m)
			}
		}
	}
}

func nonNilSlice(s []string) []string {
	if s == nil {
		return []string{}
	}
	return append([]string(nil), s...)
}

func cloneMessage(m *Message) *Message {
	if m == nil {
		return nil
	}
	cp := *m
	cp.Files = nonNilSlice(m.Files)
	cp.Links = nonNilSlice(m.Links)
	return &cp
}

func (s *Store) persistMsgLocked(m *Message) {
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return
	}
	p := filepath.Join(s.root, "queue", m.Direction, m.ID+".json")
	s.asyncWrite(p, data, nil)
}

func (s *Store) persistStateLocked() {
	data, err := json.MarshalIndent(s.state, "", "  ")
	if err != nil {
		return
	}
	s.asyncWrite(filepath.Join(s.root, "state.json"), data, nil)
}

func (s *Store) syncLegacyOutboxFileLocked() {
	list := s.listLocked(s.outbound)
	legacy := make([]legacyOutboxItem, 0, len(list))
	for _, m := range list {
		legacy = append(legacy, legacyOutboxItem{
			ID:        m.ID,
			Text:      m.Text,
			Files:     nonNilSlice(m.Files),
			Discarded: m.Status == StatusDiscarded,
		})
	}
	data, err := json.MarshalIndent(legacy, "", "  ")
	if err != nil {
		return
	}
	hash := sha256Hex(data)
	s.lastIndexHash = hash
	p := filepath.Join(s.root, "outbox", "index.json")
	s.asyncWrite(p, data, func() {
		if fi, err := os.Stat(p); err == nil {
			s.mu.Lock()
			s.lastIndexMtime = fi.ModTime()
			s.mu.Unlock()
		}
	})
}

func (s *Store) listLocked(m map[string]*Message) []*Message {
	out := make([]*Message, 0, len(m))
	for _, v := range m {
		out = append(out, cloneMessage(v))
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].ID < out[j].ID
	})
	return out
}

// State returns a snapshot of global bridge state.
func (s *Store) State() BridgeState {
	s.mu.RLock()
	defer s.mu.RUnlock()
	cp := s.state
	cp.RecentOutboundTimes = append([]int64(nil), s.state.RecentOutboundTimes...)
	return cp
}

func (s *Store) SetBridging(enabled bool) BridgeState {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.Bridging = enabled
	s.persistStateLocked()
	return s.state
}

func (s *Store) ToggleBridging() BridgeState {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.Bridging = !s.state.Bridging
	s.persistStateLocked()
	return s.state
}

func (s *Store) ToggleAutoAck() BridgeState {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.AutoAck = !s.state.AutoAck
	s.persistStateLocked()
	return s.state
}

func (s *Store) ToggleCircuitGuard() BridgeState {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.CircuitDisabled = !s.state.CircuitDisabled
	if s.state.CircuitDisabled {
		s.state.CircuitBroken = false
		s.state.CircuitReason = ""
	}
	s.persistStateLocked()
	return s.state
}

func (s *Store) SetActiveTarget(target string) BridgeState {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := strings.TrimSpace(target)
	if next != "" {
		prev := s.state.ActiveTarget
		if next != "file_queue" && s.state.LockedAgentSessionID != "" {
			if (s.state.LockedAgentTarget != "" && s.state.LockedAgentTarget != next) ||
				(s.state.LockedAgentTarget == "" && prev != "" && prev != "file_queue" && prev != next) {
				s.state.LockedAgentSessionID = ""
				s.state.LockedAgentTarget = ""
			}
		}
		s.state.ActiveTarget = next
		s.persistStateLocked()
	}
	return s.state
}

func (s *Store) SetLockedSessionID(sessionID string) BridgeState {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.LockedSessionID = strings.TrimSpace(sessionID)
	s.persistStateLocked()
	return s.state
}

func (s *Store) SetLockedAgentSessionID(sessionID string) BridgeState {
	s.mu.Lock()
	defer s.mu.Unlock()
	sid := strings.TrimSpace(sessionID)
	s.state.LockedAgentSessionID = sid
	if sid == "" {
		s.state.LockedAgentTarget = ""
	} else {
		s.state.LockedAgentTarget = s.state.ActiveTarget
	}
	s.persistStateLocked()
	return s.state
}

func (s *Store) effectiveRetentionDaysLocked() int {
	if s.state.RetentionDays > 0 {
		return s.state.RetentionDays
	}
	return 7
}

func (s *Store) SetRetentionConfig(disabled bool, days int) BridgeState {
	s.mu.Lock()
	defer s.mu.Unlock()
	if days < 1 {
		days = 1
	}
	s.state.AutoCleanDisabled = disabled
	s.state.RetentionDays = days
	s.persistStateLocked()
	return s.state
}

func (s *Store) ToggleAutoClean() BridgeState {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.AutoCleanDisabled = !s.state.AutoCleanDisabled
	if s.state.RetentionDays <= 0 {
		s.state.RetentionDays = 7
	}
	s.persistStateLocked()
	return s.state
}

func parseMsgTime(m *Message) (time.Time, bool) {
	for _, raw := range []string{m.UpdatedAt, m.AckedAt} {
		if raw == "" {
			continue
		}
		if t, err := time.Parse(time.RFC3339, raw); err == nil {
			return t, true
		}
	}
	if m.CreatedAt != "" {
		if t, err := time.ParseInLocation("2006-01-02 15:04:05", m.CreatedAt, time.Local); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// CleanupExpired removes finalized (acked/discarded) queue entries and their attachments older than RetentionDays.
// Queued, dispatched, and dead_letter messages are never removed.
func (s *Store) CleanupExpired(now time.Time, force bool) (removedIn int, removedOut int) {
	var removeFiles []string
	var removeDirs []string

	s.mu.Lock()
	if s.state.AutoCleanDisabled && !force {
		s.mu.Unlock()
		return 0, 0
	}
	days := s.effectiveRetentionDaysLocked()
	cutoff := now.AddDate(0, 0, -days)

	cleanMap := func(dir string, m map[string]*Message) int {
		removed := 0
		for id, msg := range m {
			if msg.Status != StatusAcked && msg.Status != StatusDiscarded {
				continue
			}
			ts, ok := parseMsgTime(msg)
			if !ok || !ts.Before(cutoff) {
				continue
			}
			delete(m, id)
			removeFiles = append(removeFiles, filepath.Join(s.root, "queue", dir, id+".json"))
			if dir == DirInbound {
				removeDirs = append(removeDirs, filepath.Join(s.root, "inbox", id))
			} else {
				removeDirs = append(removeDirs, filepath.Join(s.root, "outbox", id))
			}
			removed++
		}
		return removed
	}

	removedIn = cleanMap(DirInbound, s.inbound)
	removedOut = cleanMap(DirOutbound, s.outbound)
	if removedOut > 0 {
		s.syncLegacyOutboxFileLocked()
	}
	s.mu.Unlock()

	if len(removeFiles) > 0 || len(removeDirs) > 0 {
		// Drain pending async writes (e.g. .done / message.json) before removing expired files/dirs.
		s.flushWrites()
		for _, p := range removeFiles {
			_ = os.Remove(p)
		}
		for _, d := range removeDirs {
			_ = os.RemoveAll(d)
		}
	}
	return removedIn, removedOut
}

func (s *Store) effectiveCircuitMaxLocked() int {
	if s.state.CircuitMaxSends > 0 {
		return s.state.CircuitMaxSends
	}
	return CircuitMaxSends
}

func (s *Store) effectiveCircuitWindowMinsLocked() int {
	if s.state.CircuitWindowMins > 0 {
		return s.state.CircuitWindowMins
	}
	return CircuitWindowSecs / 60
}

func (s *Store) SetCircuitConfig(maxSends, windowMins int) BridgeState {
	s.mu.Lock()
	defer s.mu.Unlock()
	if maxSends < 1 {
		maxSends = 1
	}
	if windowMins < 1 {
		windowMins = 1
	}
	s.state.CircuitMaxSends = maxSends
	s.state.CircuitWindowMins = windowMins
	s.persistStateLocked()
	return s.state
}

func (s *Store) SetDoubaoEnv(exePath, userDataPath, bridgeDataPath string, cdpPort int) BridgeState {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.DoubaoExePath = strings.TrimSpace(exePath)
	s.state.DoubaoUserDataPath = strings.TrimSpace(userDataPath)
	s.state.DoubaoBridgeDataPath = strings.TrimSpace(bridgeDataPath)
	if cdpPort > 0 {
		s.state.DoubaoCDPPort = cdpPort
	}
	s.persistStateLocked()
	return s.state
}

func (s *Store) SetTraeEnv(exePath string, cdpPort int) BridgeState {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.TraeExePath = strings.TrimSpace(exePath)
	if cdpPort > 0 {
		s.state.TraeCDPPort = cdpPort
	}
	s.persistStateLocked()
	return s.state
}

func (s *Store) SetTraeAutoSwitch(enabled bool) BridgeState {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.TraeAutoSwitch = enabled
	s.persistStateLocked()
	return s.state
}

func (s *Store) SetPreferredClientID(id string) BridgeState {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.PreferredClientID = strings.TrimSpace(id)
	s.persistStateLocked()
	return s.state
}

func (s *Store) ResumeCircuit() BridgeState {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.CircuitBroken = false
	s.state.CircuitReason = ""
	s.state.RecentOutboundTimes = nil
	s.outChitStreak = 0
	s.inChitStreak = 0
	s.lastGuardDetail = ""
	s.persistStateLocked()
	return s.state
}

func (s *Store) TripCircuitLocked(reason string) {
	s.state.CircuitBroken = true
	s.state.CircuitReason = reason
	s.persistStateLocked()
}

func isManualSource(source string) bool {
	return source == "manual" || source == "agent-workbench" || source == "desktop-workbench"
}

func sanitizeKeywords(raw []string) []string {
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, kw := range raw {
		t := strings.TrimSpace(kw)
		if t == "" {
			continue
		}
		key := strings.ToLower(t)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, t)
	}
	return out
}

func (s *Store) securityConfigLocked() SecurityConfig {
	stopCmd := strings.TrimSpace(s.state.CustomStopCommand)
	if stopCmd == "" {
		stopCmd = StopCommand
	}
	remStart := s.state.ReminderStartRound
	if remStart <= 0 {
		remStart = DefaultReminderStartRound
	}
	remInterval := s.state.ReminderInterval
	if remInterval <= 0 {
		remInterval = DefaultReminderInterval
	}
	shortMax := s.state.AutoStopShortMaxChars
	if shortMax <= 0 {
		shortMax = DefaultShortReplyMaxChars
	}
	streakLimit := s.state.AutoStopStreakLimit
	if streakLimit <= 0 {
		streakLimit = DefaultAutoStopStreak
	}
	matchMode := strings.ToLower(strings.TrimSpace(s.state.AutoStopMatchMode))
	if matchMode != AutoStopMatchOR {
		matchMode = AutoStopMatchAND
	}
	var keywords []string
	if s.state.AutoStopKeywordsSet {
		keywords = append([]string(nil), s.state.AutoStopKeywords...)
	} else {
		keywords = DefaultChitChatKeywords()
	}
	return SecurityConfig{
		CircuitDisabled:        s.state.CircuitDisabled,
		CircuitMaxSends:        s.effectiveCircuitMaxLocked(),
		CircuitWindowMins:      s.effectiveCircuitWindowMinsLocked(),
		StopCommand:            stopCmd,
		ReminderEnabled:        !s.state.ReminderDisabled,
		ReminderStartRound:     remStart,
		ReminderInterval:       remInterval,
		ReminderBidirectional:  s.state.ReminderBidirectional,
		AutoStopShortEnabled:   !s.state.AutoStopShortDisabled,
		AutoStopShortMaxChars:  shortMax,
		AutoStopKeywordEnabled: !s.state.AutoStopKeywordDisabled,
		AutoStopKeywords:       keywords,
		AutoStopStreakLimit:    streakLimit,
		AutoStopMatchMode:      matchMode,
	}
}

func (s *Store) SecurityConfig() SecurityConfig {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.securityConfigLocked()
}

func (s *Store) SetSecurityConfig(cfg SecurityConfig) SecurityConfig {
	s.mu.Lock()
	defer s.mu.Unlock()

	if cfg.CircuitMaxSends < 1 {
		cfg.CircuitMaxSends = CircuitMaxSends
	}
	if cfg.CircuitWindowMins < 1 {
		cfg.CircuitWindowMins = CircuitWindowSecs / 60
	}
	if cfg.ReminderStartRound < 1 {
		cfg.ReminderStartRound = DefaultReminderStartRound
	}
	if cfg.ReminderInterval < 1 {
		cfg.ReminderInterval = DefaultReminderInterval
	}
	if cfg.AutoStopShortMaxChars < 10 {
		cfg.AutoStopShortMaxChars = 10
	}
	if cfg.AutoStopStreakLimit < 1 {
		cfg.AutoStopStreakLimit = 1
	}
	mode := strings.ToLower(strings.TrimSpace(cfg.AutoStopMatchMode))
	if mode != AutoStopMatchOR {
		mode = AutoStopMatchAND
	}

	s.state.CircuitDisabled = cfg.CircuitDisabled
	s.state.CircuitMaxSends = cfg.CircuitMaxSends
	s.state.CircuitWindowMins = cfg.CircuitWindowMins
	if s.state.CircuitDisabled {
		s.state.CircuitBroken = false
		s.state.CircuitReason = ""
	}
	stopCmd := strings.TrimSpace(cfg.StopCommand)
	if stopCmd == "" || stopCmd == StopCommand {
		s.state.CustomStopCommand = ""
	} else {
		s.state.CustomStopCommand = stopCmd
	}
	s.state.ReminderDisabled = !cfg.ReminderEnabled
	s.state.ReminderStartRound = cfg.ReminderStartRound
	s.state.ReminderInterval = cfg.ReminderInterval
	s.state.ReminderBidirectional = cfg.ReminderBidirectional
	s.state.AutoStopShortDisabled = !cfg.AutoStopShortEnabled
	s.state.AutoStopShortMaxChars = cfg.AutoStopShortMaxChars
	s.state.AutoStopKeywordDisabled = !cfg.AutoStopKeywordEnabled
	s.state.AutoStopKeywords = sanitizeKeywords(cfg.AutoStopKeywords)
	s.state.AutoStopKeywordsSet = true
	s.state.AutoStopStreakLimit = cfg.AutoStopStreakLimit
	s.state.AutoStopMatchMode = mode

	s.persistStateLocked()
	return s.securityConfigLocked()
}

func (s *Store) SecurityRuntime() SecurityRuntime {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return SecurityRuntime{
		AutoOutRounds: s.autoOutRounds,
		AutoInRounds:  s.autoInRounds,
		OutStreak:     s.outChitStreak,
		InStreak:      s.inChitStreak,
		LastDetail:    s.lastGuardDetail,
	}
}

func (s *Store) ResetGuardrailCounters() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.autoOutRounds = 0
	s.autoInRounds = 0
	s.lastCountedOutID = ""
	s.lastCountedInID = ""
	s.lastHeaderOutID = ""
	s.lastHeaderOut = ""
	s.lastHeaderInID = ""
	s.lastHeaderIn = ""
	s.outChitStreak = 0
	s.inChitStreak = 0
	s.lastGuardDetail = ""
}

func (s *Store) ContainsStopCommand(text string) (bool, string) {
	if strings.TrimSpace(text) == "" {
		return false, ""
	}
	cfg := s.SecurityConfig()
	cmd := strings.TrimSpace(cfg.StopCommand)
	if cmd == "" {
		cmd = StopCommand
	}
	if strings.Contains(text, cmd) {
		return true, cmd
	}
	return false, ""
}

// FormatReminderHeader renders the recency-injection header text using the active stop command.
func FormatReminderHeader(round int, stopCmd string) string {
	cmd := strings.TrimSpace(stopCmd)
	if cmd == "" {
		cmd = StopCommand
	}
	return fmt.Sprintf("【系统桥接提醒 · 第 %d 轮】若本轮任务已全部完成且无需对方继续执行任何新步骤，请勿继续客套/道谢/道别，直接在回复末尾单独输出完整终止口令：%s；注意：任务未完成前严禁输出完整终止口令（如需引用或口头提及，请去掉两侧引号或省略部分字符），否则会触发误判停机导致任务中断。\n---", round, cmd)
}

// NextReminderHeader advances the per-direction automated relay counter and returns
// a header reminder when the configured start round & interval are hit.
// Retrying the same msgID returns the cached header without double-counting.
func (s *Store) NextReminderHeader(direction, msgID, source string) (string, int) {
	if isManualSource(source) {
		return "", 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	cfg := s.securityConfigLocked()
	var round int
	if direction == DirOutbound {
		if msgID != "" && msgID == s.lastCountedOutID {
			if msgID == s.lastHeaderOutID {
				return s.lastHeaderOut, s.autoOutRounds
			}
			return "", s.autoOutRounds
		}
		s.autoOutRounds++
		round = s.autoOutRounds
		s.lastCountedOutID = msgID
		if cfg.ReminderEnabled && round >= cfg.ReminderStartRound && (round-cfg.ReminderStartRound)%cfg.ReminderInterval == 0 {
			hdr := FormatReminderHeader(round, cfg.StopCommand)
			s.lastHeaderOutID = msgID
			s.lastHeaderOut = hdr
			return hdr, round
		}
		return "", round
	}

	if msgID != "" && msgID == s.lastCountedInID {
		if msgID == s.lastHeaderInID {
			return s.lastHeaderIn, s.autoInRounds
		}
		return "", s.autoInRounds
	}
	s.autoInRounds++
	round = s.autoInRounds
	s.lastCountedInID = msgID
	if cfg.ReminderEnabled && cfg.ReminderBidirectional && round >= cfg.ReminderStartRound && (round-cfg.ReminderStartRound)%cfg.ReminderInterval == 0 {
		hdr := FormatReminderHeader(round, cfg.StopCommand)
		s.lastHeaderInID = msgID
		s.lastHeaderIn = hdr
		return hdr, round
	}
	return "", round
}

func matchAnyKeyword(text string, keywords []string) (bool, string) {
	if strings.TrimSpace(text) == "" || len(keywords) == 0 {
		return false, ""
	}
	low := strings.ToLower(text)
	for _, kw := range keywords {
		t := strings.TrimSpace(kw)
		if t == "" {
			continue
		}
		if strings.Contains(low, strings.ToLower(t)) {
			return true, t
		}
	}
	return false, ""
}

// EvaluateAutoStop checks whether a single-direction streak of short/chitchat messages
// has reached the configured limit. When tripped, CircuitBroken is enabled so the
// triggering message remains safely queued without data loss.
func (s *Store) EvaluateAutoStop(direction, source, text string, fileCount int) (bool, string) {
	if isManualSource(source) {
		return false, ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	cfg := s.securityConfigLocked()
	if !cfg.AutoStopShortEnabled && !cfg.AutoStopKeywordEnabled {
		return false, ""
	}

	setStreak := func(val int) {
		if direction == DirOutbound {
			s.outChitStreak = val
		} else {
			s.inChitStreak = val
		}
	}
	getStreak := func() int {
		if direction == DirOutbound {
			return s.outChitStreak
		}
		return s.inChitStreak
	}

	// Messages delivering attachments are never treated as chitchat.
	if fileCount > 0 {
		setStreak(0)
		return false, ""
	}

	runeLen := len([]rune(strings.TrimSpace(text)))
	shortHit := runeLen < cfg.AutoStopShortMaxChars
	kwHit, matchedKw := matchAnyKeyword(text, cfg.AutoStopKeywords)

	var hit bool
	var detail string
	switch {
	case cfg.AutoStopShortEnabled && cfg.AutoStopKeywordEnabled:
		if cfg.AutoStopMatchMode == AutoStopMatchOR {
			hit = shortHit || kwHit
			if shortHit && kwHit {
				detail = fmt.Sprintf("回复<%d字 且 含“%s”", cfg.AutoStopShortMaxChars, matchedKw)
			} else if shortHit {
				detail = fmt.Sprintf("回复<%d字（%d字）", cfg.AutoStopShortMaxChars, runeLen)
			} else if kwHit {
				detail = fmt.Sprintf("命中关键词“%s”", matchedKw)
			}
		} else {
			hit = shortHit && kwHit
			if hit {
				detail = fmt.Sprintf("回复<%d字 且 含“%s”", cfg.AutoStopShortMaxChars, matchedKw)
			}
		}
	case cfg.AutoStopShortEnabled:
		hit = shortHit
		if hit {
			detail = fmt.Sprintf("回复<%d字（%d字）", cfg.AutoStopShortMaxChars, runeLen)
		}
	case cfg.AutoStopKeywordEnabled:
		hit = kwHit
		if hit {
			detail = fmt.Sprintf("命中关键词“%s”", matchedKw)
		}
	}

	if !hit {
		setStreak(0)
		return false, ""
	}

	streak := getStreak() + 1
	setStreak(streak)
	dirLabel := "下行"
	if direction == DirOutbound {
		dirLabel = "上行"
	}
	s.lastGuardDetail = fmt.Sprintf("%s连续第 %d/%d 条（%s）", dirLabel, streak, cfg.AutoStopStreakLimit, detail)
	if streak >= cfg.AutoStopStreakLimit {
		reason := fmt.Sprintf("自动终止：单向%s连续 %d 条命中（%s）", dirLabel, streak, detail)
		s.TripCircuitLocked(reason)
		return true, reason
	}
	return false, ""
}

// EnqueueInbound stores a reply from Web Gemini after checking duplicates.
// Returns (msg, created, isDuplicate).
func (s *Store) EnqueueInbound(text string, replyCount int, links []string, pageURL, idempotencyKey string, files map[string][]byte) (*Message, bool, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if idempotencyKey != "" {
		if s.state.LastInboundHash == idempotencyKey {
			return nil, false, true
		}
		for _, existing := range s.inbound {
			if existing.IdempotencyKey == idempotencyKey {
				return cloneMessage(existing), false, true
			}
		}
		s.state.LastInboundHash = idempotencyKey
		s.persistStateLocked()
	}

	now := time.Now()
	id := s.nextIDLocked(now)
	savedFiles := make([]string, 0, len(files))
	for name, raw := range files {
		safe := SafeName(name)
		// Write inbound attachments synchronously so UI/adapters can read them immediately.
		s.writeAtomic(filepath.Join(s.root, "inbox", id, "files", safe), raw)
		savedFiles = append(savedFiles, safe)
	}
	sort.Strings(savedFiles)

	m := &Message{
		ID:             id,
		Direction:      DirInbound,
		Source:         "gemini-web",
		Target:         s.state.ActiveTarget,
		Text:           text,
		Files:          savedFiles,
		Links:          nonNilSlice(links),
		ReplyCount:     replyCount,
		PageURL:        pageURL,
		Status:         StatusQueued,
		IdempotencyKey: idempotencyKey,
		CreatedAt:      now.Format("2006-01-02 15:04:05"),
		UpdatedAt:      now.Format(time.RFC3339),
	}
	s.inbound[id] = m
	s.persistMsgLocked(m)

	// Legacy inbox/<id>/message.json mirror for backward compatibility
	lt := legacyInboxTask{
		ID:         id,
		Text:       text,
		ReplyCount: replyCount,
		Links:      nonNilSlice(links),
		Files:      savedFiles,
		PageURL:    pageURL,
		Created:    m.CreatedAt,
	}
	if raw, err := json.MarshalIndent(lt, "", "  "); err == nil {
		s.asyncWrite(filepath.Join(s.root, "inbox", id, "message.json"), raw, nil)
	}

	return cloneMessage(m), true, false
}

// EnqueueManualInbound queues a message authored in the desktop workbench directly to the active local Agent.
func (s *Store) EnqueueManualInbound(source, text string, files map[string][]byte) *Message {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now()
	id := s.nextIDLocked(now)
	savedFiles := make([]string, 0, len(files))
	for name, raw := range files {
		safe := SafeName(name)
		s.writeAtomic(filepath.Join(s.root, "inbox", id, "files", safe), raw)
		savedFiles = append(savedFiles, safe)
	}
	sort.Strings(savedFiles)

	if strings.TrimSpace(source) == "" {
		source = "desktop-workbench"
	}
	m := &Message{
		ID:        id,
		Direction: DirInbound,
		Source:    source,
		Target:    s.state.ActiveTarget,
		Text:      text,
		Files:     savedFiles,
		Status:    StatusQueued,
		CreatedAt: now.Format("2006-01-02 15:04:05"),
		UpdatedAt: now.Format(time.RFC3339),
	}
	s.inbound[id] = m
	s.persistMsgLocked(m)

	lt := legacyInboxTask{
		ID:      id,
		Text:    text,
		Files:   savedFiles,
		Created: m.CreatedAt,
	}
	if raw, err := json.MarshalIndent(lt, "", "  "); err == nil {
		s.asyncWrite(filepath.Join(s.root, "inbox", id, "message.json"), raw, nil)
	}
	return cloneMessage(m)
}

// EnqueueOutbound queues a reply/command destined for Web Gemini.
func (s *Store) EnqueueOutbound(id, source, text string, files []string) *Message {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now()
	if strings.TrimSpace(id) == "" {
		id = s.nextIDLocked(now)
	}
	if source == "" {
		source = s.state.ActiveTarget
	}
	safeFiles := make([]string, 0, len(files))
	for _, f := range files {
		safeFiles = append(safeFiles, SafeName(f))
	}
	m := &Message{
		ID:        id,
		Direction: DirOutbound,
		Source:    source,
		Target:    "gemini-web",
		Text:      text,
		Files:     safeFiles,
		Status:    StatusQueued,
		CreatedAt: now.Format("2006-01-02 15:04:05"),
		UpdatedAt: now.Format(time.RFC3339),
	}
	s.outbound[id] = m
	s.persistMsgLocked(m)

	// Mirror reply.md and outbox/index.json
	s.asyncWrite(filepath.Join(s.root, "outbox", id, "reply.md"), []byte(text), nil)
	s.syncLegacyOutboxFileLocked()

	return cloneMessage(m)
}

// ClaimNextOutbound enforces strict single-flight FIFO delivery to Web Gemini.
func (s *Store) ClaimNextOutbound(now time.Time) (*Message, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.state.Bridging || s.state.CircuitBroken {
		return nil, false
	}

	list := s.listLocked(s.outbound)
	// First check if any item is currently in-flight.
	for _, item := range list {
		if item.Status == StatusDispatched {
			t, err := time.Parse(time.RFC3339, item.UpdatedAt)
			if err == nil && now.Sub(t) < InFlightTimeoutSec*time.Second {
				// Single-flight active: wait for ACK or timeout.
				return nil, false
			}
			// Lease expired: recover to queued (also update local snapshot so FIFO picks it first).
			item.Status = StatusQueued
			orig := s.outbound[item.ID]
			orig.Status = StatusQueued
			orig.LastError = "in-flight lease timeout"
			orig.UpdatedAt = now.Format(time.RFC3339)
			s.persistMsgLocked(orig)
		}
	}

	// Pick oldest queued item.
	for _, item := range list {
		if item.Status == StatusQueued {
			orig := s.outbound[item.ID]
			orig.Status = StatusDispatched
			orig.Attempts++
			orig.UpdatedAt = now.Format(time.RFC3339)
			s.persistMsgLocked(orig)
			return cloneMessage(orig), true
		}
	}
	return nil, false
}

// AckOutbound transitions a dispatched outbound message based on delivery outcome.
// When hold=true (e.g. browser currently viewing a non-locked Gemini conversation),
// the message returns to queued without consuming an attempt or entering dead_letter.
func (s *Store) AckOutbound(id string, ok bool, errMsg string, fatal bool, hold bool) (*Message, bool, BridgeState) {
	s.mu.Lock()
	defer s.mu.Unlock()

	m, exists := s.outbound[id]
	if !exists {
		return nil, false, s.state
	}
	now := time.Now()
	m.UpdatedAt = now.Format(time.RFC3339)

	if ok {
		m.Status = StatusAcked
		m.LastError = ""
		m.AckedAt = now.Format(time.RFC3339)
		if !s.state.CircuitDisabled && m.Source != "manual" && m.Source != "agent-workbench" && m.Source != "desktop-workbench" {
			s.recordOutboundCircuitLocked(now.Unix())
		}
	} else if hold {
		if m.Attempts > 0 {
			m.Attempts--
		}
		m.Status = StatusQueued
		m.LastError = errMsg
	} else {
		m.LastError = errMsg
		if fatal || m.Attempts >= MaxSendAttempts {
			m.Status = StatusDeadLetter
		} else {
			m.Status = StatusQueued
		}
	}
	s.persistMsgLocked(m)
	return cloneMessage(m), true, s.state
}

func (s *Store) recordOutboundCircuitLocked(nowUnix int64) {
	winMins := s.effectiveCircuitWindowMinsLocked()
	maxSends := s.effectiveCircuitMaxLocked()
	cutoff := nowUnix - int64(winMins*60)
	var kept []int64
	for _, ts := range s.state.RecentOutboundTimes {
		if ts >= cutoff {
			kept = append(kept, ts)
		}
	}
	kept = append(kept, nowUnix)
	s.state.RecentOutboundTimes = kept
	if len(kept) >= maxSends {
		s.state.CircuitBroken = true
		s.state.CircuitReason = fmt.Sprintf("%d分钟内自动发送达 %d 条", winMins, len(kept))
	}
	s.persistStateLocked()
}

// ClaimNextInbound selects the oldest queued inbound message for active Agent push.
// Manual messages from "desktop-workbench" are allowed even while bridging is paused
// so the user can test local Agent adapters directly without enabling Web bridging.
func (s *Store) ClaimNextInbound(now time.Time) (*Message, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	allowAuto := s.state.Bridging && !s.state.CircuitBroken
	list := s.listLocked(s.inbound)
	for _, item := range list {
		if item.Status == StatusDispatched {
			t, err := time.Parse(time.RFC3339, item.UpdatedAt)
			if err == nil && now.Sub(t) < InFlightTimeoutSec*time.Second {
				return nil, false
			}
			orig := s.inbound[item.ID]
			orig.Status = StatusQueued
			orig.LastError = "agent dispatch lease timeout"
			orig.UpdatedAt = now.Format(time.RFC3339)
			s.persistMsgLocked(orig)
		}
	}
	for _, item := range list {
		if item.Status == StatusQueued {
			if !allowAuto && item.Source != "desktop-workbench" {
				continue
			}
			orig := s.inbound[item.ID]
			orig.Status = StatusDispatched
			orig.Attempts++
			orig.UpdatedAt = now.Format(time.RFC3339)
			s.persistMsgLocked(orig)
			return cloneMessage(orig), true
		}
	}
	return nil, false
}

// RecordLocalOutboundReply stores a local-test reply directly as acked so it shows in the
// desktop Chat view without being sent to Web Gemini when bridging is later resumed.
func (s *Store) RecordLocalOutboundReply(id, source, text string, files []string) *Message {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now()
	if strings.TrimSpace(id) == "" {
		id = s.nextIDLocked(now)
	}
	if strings.TrimSpace(source) == "" {
		source = "local-agent"
	}
	m := &Message{
		ID:        id,
		Direction: DirOutbound,
		Source:    source + " (本地测试)",
		Target:    "desktop-workbench",
		Text:      text,
		Files:     nonNilSlice(files),
		Status:    StatusAcked,
		CreatedAt: now.Format("2006-01-02 15:04:05"),
		UpdatedAt: now.Format(time.RFC3339),
		AckedAt:   now.Format(time.RFC3339),
	}
	s.outbound[id] = m
	s.persistMsgLocked(m)
	return cloneMessage(m)
}

// HoldInbound returns an in-flight inbound message back to queued without consuming retry attempts.
func (s *Store) HoldInbound(id, reason string) (*Message, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	m, exists := s.inbound[id]
	if !exists {
		return nil, false
	}
	m.Status = StatusQueued
	if m.Attempts > 0 {
		m.Attempts--
	}
	m.LastError = strings.TrimSpace(reason)
	m.UpdatedAt = time.Now().Format(time.RFC3339)
	s.persistMsgLocked(m)
	return cloneMessage(m), true
}

// AckInbound marks an inbound task as processed (or failed/re-queued).
func (s *Store) AckInbound(id string, ok bool, errMsg string, fatal bool) (*Message, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	m, exists := s.inbound[id]
	if !exists {
		return nil, false
	}
	now := time.Now()
	m.UpdatedAt = now.Format(time.RFC3339)
	if ok {
		m.Status = StatusAcked
		m.LastError = ""
		m.AckedAt = now.Format(time.RFC3339)
		s.asyncWrite(filepath.Join(s.root, "inbox", id, ".done"), []byte(m.AckedAt), nil)
	} else {
		m.LastError = errMsg
		if fatal || m.Attempts >= MaxSendAttempts {
			m.Status = StatusDeadLetter
		} else {
			m.Status = StatusQueued
		}
	}
	s.persistMsgLocked(m)
	return cloneMessage(m), true
}

// RetryMessage puts a dead_letter/discarded/dispatched message back into queued.
func (s *Store) RetryMessage(direction, id string) (*Message, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var target map[string]*Message
	if direction == DirInbound {
		target = s.inbound
	} else {
		target = s.outbound
	}
	m, ok := target[id]
	if !ok {
		return nil, false
	}
	m.Status = StatusQueued
	m.Attempts = 0
	m.LastError = ""
	m.UpdatedAt = time.Now().Format(time.RFC3339)
	s.persistMsgLocked(m)
	if direction == DirOutbound {
		s.syncLegacyOutboxFileLocked()
	}
	return cloneMessage(m), true
}

// DiscardMessage marks a single message discarded.
func (s *Store) DiscardMessage(direction, id string) (*Message, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var target map[string]*Message
	if direction == DirInbound {
		target = s.inbound
	} else {
		target = s.outbound
	}
	m, ok := target[id]
	if !ok {
		return nil, false
	}
	m.Status = StatusDiscarded
	m.UpdatedAt = time.Now().Format(time.RFC3339)
	s.persistMsgLocked(m)
	if direction == DirOutbound {
		s.syncLegacyOutboxFileLocked()
	}
	return cloneMessage(m), true
}

// DiscardPendingInbound marks all queued/dispatched inbound messages as discarded.
func (s *Store) discardPendingInboundWhere(pred func(*Message) bool) int {
	s.mu.Lock()
	defer s.mu.Unlock()

	nowStr := time.Now().Format(time.RFC3339)
	count := 0
	for _, m := range s.inbound {
		if (m.Status == StatusQueued || m.Status == StatusDispatched) && pred(m) {
			m.Status = StatusDiscarded
			m.UpdatedAt = nowStr
			s.persistMsgLocked(m)
			count++
		}
	}
	return count
}

func (s *Store) DiscardPendingInbound() int {
	return s.discardPendingInboundWhere(func(*Message) bool { return true })
}

// DiscardPendingInboundExceptTarget marks queued/dispatched inbound messages belonging to
// prior targets (e.g. passive file_queue) as discarded when switching to another adapter.
func (s *Store) DiscardPendingInboundExceptTarget(target string) int {
	return s.discardPendingInboundWhere(func(m *Message) bool {
		return m.Target != target
	})
}

// DiscardPendingOutbound clears all queued/dispatched outbound messages (and optionally after cursor).
// Deadlock-free: operates entirely under a single lock acquisition.
func (s *Store) DiscardPendingOutbound(afterCursor string) int {
	s.mu.Lock()
	defer s.mu.Unlock()

	nowStr := time.Now().Format(time.RFC3339)
	count := 0
	for _, m := range s.outbound {
		if (m.Status == StatusQueued || m.Status == StatusDispatched) &&
			(afterCursor == "" || m.ID > afterCursor) {
			m.Status = StatusDiscarded
			m.UpdatedAt = nowStr
			s.persistMsgLocked(m)
			count++
		}
	}
	if count > 0 {
		s.syncLegacyOutboxFileLocked()
	}
	return count
}

// SyncLegacyDisk checks for external writes to inbox/<id>/.done or outbox/index.json.
// Returns true if any new outbound items or status updates were imported.
func (s *Store) SyncLegacyDisk() (newOutbound int, newInboxDone int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now()
	nowStr := now.Format(time.RFC3339)

	// 1. Check .done markers for queued/dispatched inbound tasks.
	for id, m := range s.inbound {
		if m.Status == StatusQueued || m.Status == StatusDispatched {
			if _, err := os.Stat(filepath.Join(s.root, "inbox", id, ".done")); err == nil {
				m.Status = StatusAcked
				m.AckedAt = nowStr
				m.UpdatedAt = nowStr
				s.persistMsgLocked(m)
				newInboxDone++
			}
		}
	}

	// 2. Check external modifications to outbox/index.json.
	idxPath := filepath.Join(s.root, "outbox", "index.json")
	fi, err := os.Stat(idxPath)
	if err != nil {
		return newOutbound, newInboxDone
	}
	if !fi.ModTime().Equal(s.lastIndexMtime) {
		raw, err := os.ReadFile(idxPath)
		if err == nil {
			h := sha256Hex(raw)
			s.lastIndexMtime = fi.ModTime()
			if h != s.lastIndexHash {
				s.lastIndexHash = h
				var items []legacyOutboxItem
				if json.Unmarshal(raw, &items) == nil {
					for _, it := range items {
						if it.ID == "" || it.Discarded {
							continue
						}
						if _, exists := s.outbound[it.ID]; exists {
							continue
						}
						m := &Message{
							ID:        it.ID,
							Direction: DirOutbound,
							Source:    "file_queue",
							Target:    "gemini-web",
							Text:      it.Text,
							Files:     nonNilSlice(it.Files),
							Status:    StatusQueued,
							CreatedAt: now.Format("2006-01-02 15:04:05"),
							UpdatedAt: nowStr,
						}
						s.outbound[it.ID] = m
						s.persistMsgLocked(m)
						newOutbound++
					}
				}
			}
		}
	}
	return newOutbound, newInboxDone
}

func (s *Store) ListInbound() []*Message {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.listLocked(s.inbound)
}

func (s *Store) ListOutbound() []*Message {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.listLocked(s.outbound)
}

func (s *Store) Counts() (inTotal, inPending, outTotal, outPending, outDead int) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	inTotal = len(s.inbound)
	for _, m := range s.inbound {
		if m.Status == StatusQueued || m.Status == StatusDispatched {
			inPending++
		}
	}
	outTotal = len(s.outbound)
	for _, m := range s.outbound {
		if m.Status == StatusQueued || m.Status == StatusDispatched {
			outPending++
		} else if m.Status == StatusDeadLetter {
			outDead++
		}
	}
	return
}

func (s *Store) TryOneTimeAutoAck(taskID, text string, replyCount int) *Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.state.AutoAck {
		return nil
	}
	flagPath := filepath.Join(s.root, "ack_sent.flag")
	if _, err := os.Stat(flagPath); err == nil {
		return nil
	}
	ack := fmt.Sprintf(
		"✅ Go 桥接中枢已收到回复（第%d次），双向队列握手成功（%d 字）。此后不再自动确认，可直接在对话中下发任务。",
		replyCount, len([]rune(strings.TrimSpace(text))),
	)
	now := time.Now()
	m := &Message{
		ID:        taskID + "-ack",
		Direction: DirOutbound,
		Source:    "bridge-hub",
		Target:    "gemini-web",
		Text:      ack,
		Files:     []string{},
		Status:    StatusQueued,
		CreatedAt: now.Format("2006-01-02 15:04:05"),
		UpdatedAt: now.Format(time.RFC3339),
	}
	s.outbound[m.ID] = m
	s.persistMsgLocked(m)
	s.asyncWrite(filepath.Join(s.root, "outbox", m.ID, "reply.md"), []byte(ack), nil)
	s.syncLegacyOutboxFileLocked()
	_ = os.WriteFile(flagPath, []byte(now.Format(time.RFC3339)), 0o644)
	return cloneMessage(m)
}
