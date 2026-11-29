package core

import "errors"

// ErrAdapterHold is returned by an AgentAdapter when delivery should remain queued
// without consuming retry attempts (for example, waiting for a locked session or user draft).
var ErrAdapterHold = errors.New("adapter hold")

const (
	ListenAddr      = "127.0.0.1:8765"
	DefaultDataRoot = `F:\WebAi_to_LocalAgent\bridge`

	DirInbound  = "inbound"
	DirOutbound = "outbound"

	StatusQueued     = "queued"
	StatusDispatched = "dispatched"
	StatusAcked      = "acked"
	StatusDeadLetter = "dead_letter"
	StatusDiscarded  = "discarded"

	StopCommand = `"stop.webai_to_localagent.gemini"`

	MaxSendAttempts    = 3
	CircuitWindowSecs  = 720 // 12 minutes
	CircuitMaxSends    = 5
	InFlightTimeoutSec = 120

	DefaultReminderStartRound = 3
	DefaultReminderInterval   = 5
	DefaultAutoStopStreak     = 5
	DefaultShortReplyMaxChars = 150
	AutoStopMatchAND          = "and"
	AutoStopMatchOR           = "or"
)

// DefaultChitChatKeywords returns a fresh copy of built-in polite/closing chitchat keywords.
func DefaultChitChatKeywords() []string {
	return []string{
		"不客气", "合作愉快", "晚安", "早点休息",
		"随时找我", "辛苦了", "收队", "祝顺利",
		"再见", "拜拜", "回见", "不用谢",
	}
}

// SecurityConfig aggregates all editable security & anti-chitchat guardrail settings.
type SecurityConfig struct {
	CircuitDisabled        bool     `json:"circuit_disabled"`
	CircuitMaxSends        int      `json:"circuit_max_sends"`
	CircuitWindowMins      int      `json:"circuit_window_mins"`
	StopCommand            string   `json:"stop_command"`
	ReminderEnabled        bool     `json:"reminder_enabled"`
	ReminderStartRound     int      `json:"reminder_start_round"`
	ReminderInterval       int      `json:"reminder_interval"`
	ReminderBidirectional  bool     `json:"reminder_bidirectional"`
	AutoStopShortEnabled   bool     `json:"auto_stop_short_enabled"`
	AutoStopShortMaxChars  int      `json:"auto_stop_short_max_chars"`
	AutoStopKeywordEnabled bool     `json:"auto_stop_keyword_enabled"`
	AutoStopKeywords       []string `json:"auto_stop_keywords"`
	AutoStopStreakLimit    int      `json:"auto_stop_streak_limit"`
	AutoStopMatchMode      string   `json:"auto_stop_match_mode"`
}

// SecurityRuntime exposes live in-memory counters for the Security UI page.
type SecurityRuntime struct {
	AutoOutRounds int    `json:"auto_out_rounds"`
	AutoInRounds  int    `json:"auto_in_rounds"`
	OutStreak     int    `json:"out_streak"`
	InStreak      int    `json:"in_streak"`
	LastDetail    string `json:"last_detail,omitempty"`
}

// Message represents a persisted, tracked message flowing through the Go authority hub.
type Message struct {
	ID             string   `json:"id"`
	Direction      string   `json:"direction"`       // inbound | outbound
	Source         string   `json:"source"`          // gemini-web | workbuddy | doubao | codex | dsh | manual | legacy
	Target         string   `json:"target"`          // default-agent | gemini-web | ...
	SessionID      string   `json:"session_id,omitempty"`
	Text           string   `json:"text"`
	Files          []string `json:"files"`
	Links          []string `json:"links,omitempty"`
	ReplyCount     int      `json:"reply_count,omitempty"`
	PageURL        string   `json:"page_url,omitempty"`
	Status         string   `json:"status"`
	Attempts       int      `json:"attempts"`
	LastError      string   `json:"last_error,omitempty"`
	IdempotencyKey string   `json:"idempotency_key,omitempty"`
	CreatedAt      string   `json:"created_at"`
	UpdatedAt      string   `json:"updated_at"`
	AckedAt        string   `json:"acked_at,omitempty"`
}

// BridgeState holds durable global control state across restarts and browser refreshes.
type BridgeState struct {
	Bridging             bool    `json:"bridging"`
	AutoAck              bool    `json:"auto_ack"`
	AutoCleanDisabled    bool    `json:"auto_clean_disabled,omitempty"`
	RetentionDays        int     `json:"retention_days,omitempty"`
	CircuitDisabled      bool    `json:"circuit_disabled,omitempty"`
	CircuitMaxSends      int     `json:"circuit_max_sends,omitempty"`
	CircuitWindowMins    int     `json:"circuit_window_mins,omitempty"`
	CircuitBroken        bool    `json:"circuit_broken"`
	CircuitReason        string  `json:"circuit_reason,omitempty"`
	RecentOutboundTimes  []int64 `json:"recent_outbound_times,omitempty"`
	LastInboundHash      string  `json:"last_inbound_hash,omitempty"`
	ActiveTarget         string  `json:"active_target"`
	LockedSessionID      string  `json:"locked_session_id,omitempty"`
	LockedAgentSessionID string  `json:"locked_agent_session_id,omitempty"`
	LockedAgentTarget    string  `json:"locked_agent_target,omitempty"`
	PreferredClientID    string  `json:"preferred_client_id,omitempty"`
	DoubaoExePath        string   `json:"doubao_exe_path,omitempty"`
	DoubaoUserDataPath   string   `json:"doubao_user_data_path,omitempty"`
	DoubaoBridgeDataPath string   `json:"doubao_bridge_data_path,omitempty"`
	DoubaoCDPPort        int      `json:"doubao_cdp_port,omitempty"`
	TraeExePath          string   `json:"trae_exe_path,omitempty"`
	TraeCDPPort          int      `json:"trae_cdp_port,omitempty"`
	TraeAutoSwitch       bool     `json:"trae_auto_switch,omitempty"`

	CustomStopCommand       string   `json:"custom_stop_command,omitempty"`
	ReminderDisabled        bool     `json:"reminder_disabled,omitempty"`
	ReminderStartRound      int      `json:"reminder_start_round,omitempty"`
	ReminderInterval        int      `json:"reminder_interval,omitempty"`
	ReminderBidirectional   bool     `json:"reminder_bidirectional,omitempty"`
	AutoStopShortDisabled   bool     `json:"auto_stop_short_disabled,omitempty"`
	AutoStopShortMaxChars   int      `json:"auto_stop_short_max_chars,omitempty"`
	AutoStopKeywordDisabled bool     `json:"auto_stop_keyword_disabled,omitempty"`
	AutoStopKeywords        []string `json:"auto_stop_keywords,omitempty"`
	AutoStopKeywordsSet     bool     `json:"auto_stop_keywords_set,omitempty"`
	AutoStopStreakLimit     int      `json:"auto_stop_streak_limit,omitempty"`
	AutoStopMatchMode       string   `json:"auto_stop_match_mode,omitempty"`
}

// ExtensionSession describes a connected browser extension WebSocket client.
type ExtensionSession struct {
	ClientID    string `json:"client_id"`
	Browser     string `json:"browser"`
	TabID       int    `json:"tab_id"`
	PageURL     string `json:"page_url"`
	SessionID   string `json:"session_id,omitempty"`
	ConnectedAt string `json:"connected_at"`
	LastPingAt  string `json:"last_ping_at"`
	Active      bool   `json:"active"`
}

// WSFrame is the unified JSON envelope for WebSocket communication.
type WSFrame struct {
	Type           string   `json:"type"`
	ID             string   `json:"id,omitempty"`
	Text           string   `json:"text,omitempty"`
	ReplyCount     int      `json:"reply_count,omitempty"`
	Links          []string `json:"links,omitempty"`
	PageURL        string   `json:"page_url,omitempty"`
	SessionID      string   `json:"session_id,omitempty"`
	IdempotencyKey string   `json:"idempotency_key,omitempty"`
	OK             bool     `json:"ok,omitempty"`
	Error          string   `json:"error,omitempty"`
	Fatal          bool     `json:"fatal,omitempty"`
	Hold           bool     `json:"hold,omitempty"`
	Level          string   `json:"level,omitempty"`
	Event          string   `json:"event,omitempty"`
	Detail         string   `json:"detail,omitempty"`
	ClientID       string   `json:"client_id,omitempty"`
	Browser        string   `json:"browser,omitempty"`
	TabID          int      `json:"tab_id,omitempty"`
	Bridging       *bool    `json:"bridging,omitempty"`
	DiscardPending bool     `json:"discard_pending,omitempty"`
	Message        *Message `json:"message,omitempty"`
	Payload        any      `json:"payload,omitempty"`
	Timestamp      int64    `json:"ts,omitempty"`
}
