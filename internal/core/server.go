package core

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/websocket"
)

var wsUpgrader = websocket.Upgrader{
	ReadBufferSize:  16 * 1024,
	WriteBufferSize: 16 * 1024,
	CheckOrigin:     func(r *http.Request) bool { return true },
}

func writeJSON(w http.ResponseWriter, code int, obj any) {
	data, _ := json.Marshal(obj)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.WriteHeader(code)
	_, _ = w.Write(data)
}

func cors(logger *Logger, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "*")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		// Skip noisy polling endpoints from polluting persistent logs.
		if logger != nil && r.URL.Path != "/bridge/status" && r.URL.Path != "/api/status" && r.URL.Path != "/favicon.ico" {
			logger.FileOnly(fmt.Sprintf("[http] %s %s", r.Method, r.URL.RequestURI()))
		}
		h(w, r)
	}
}

func serveSafeFile(w http.ResponseWriter, baseRoot, rawID, rawName string, inFilesSubdir bool) {
	id := strings.Map(func(r rune) rune {
		if r == '/' || r == '\\' {
			return -1
		}
		return r
	}, rawID)
	name := SafeName(rawName)
	var full string
	if inFilesSubdir {
		full = filepath.Join(baseRoot, id, "files", name)
	} else {
		full = filepath.Join(baseRoot, id, name)
	}
	abs, err := filepath.Abs(full)
	rootAbs, _ := filepath.Abs(baseRoot)
	if err != nil || !strings.HasPrefix(abs, rootAbs+string(filepath.Separator)) {
		writeJSON(w, 404, map[string]any{"ok": false, "error": "not found"})
		return
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		writeJSON(w, 404, map[string]any{"ok": false, "error": "not found"})
		return
	}
	ctype := mime.TypeByExtension(filepath.Ext(abs))
	if ctype == "" {
		ctype = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.WriteHeader(200)
	_, _ = w.Write(data)
}

func SetupRoutes(hub *Hub, store *Store, logger *Logger) *http.ServeMux {
	mux := http.NewServeMux()

	// ---------- WebSocket endpoints ----------
	mux.HandleFunc("/ws/extension", func(w http.ResponseWriter, r *http.Request) {
		conn, err := wsUpgrader.Upgrade(w, r, nil)
		if err != nil {
			logger.Logf("ws extension upgrade err: %v", err)
			return
		}
		q := r.URL.Query()
		tabID, _ := strconv.Atoi(q.Get("tab_id"))
		client := hub.RegisterExtension(conn, q.Get("client_id"), q.Get("browser"), tabID, q.Get("page_url"))
		defer func() {
			hub.UnregisterExtension(client.id)
			_ = conn.Close()
		}()

		for {
			_, raw, err := conn.ReadMessage()
			if err != nil {
				break
			}
			hub.HandleExtensionFrame(client, raw)
		}
	})

	mux.HandleFunc("/ws/admin", func(w http.ResponseWriter, r *http.Request) {
		conn, err := wsUpgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		client := hub.RegisterAdmin(conn)
		defer func() {
			hub.UnregisterAdmin(client.id)
			_ = conn.Close()
		}()
		_ = client.sendJSON(WSFrame{Type: "queue_update", Payload: hub.AdminSnapshot(), Timestamp: time.Now().UnixMilli()})
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				break
			}
		}
	})

	// ---------- Bridge API ----------
	mux.HandleFunc("/bridge/status", cors(logger, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, hub.StatusSnapshot())
	}))

	mux.HandleFunc("/bridge/inbox", cors(logger, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			onlyPending := r.URL.Query().Get("pending") == "1"
			items := store.ListInbound()
			if onlyPending {
				filtered := make([]*Message, 0)
				for _, m := range items {
					if m.Status == StatusQueued || m.Status == StatusDispatched {
						filtered = append(filtered, m)
					}
				}
				items = filtered
			}
			writeJSON(w, 200, map[string]any{"ok": true, "items": items})
			return
		}
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]any{"ok": false, "error": "GET or POST only"})
			return
		}
		if !store.State().Bridging {
			writeJSON(w, 503, map[string]any{"ok": false, "paused": true, "error": "桥接已暂停"})
			return
		}
		var payload struct {
			Source         string              `json:"source"`
			Text           string              `json:"text"`
			ReplyCount     int                 `json:"reply_count"`
			Links          []string            `json:"links"`
			Files          []map[string]string `json:"files"`
			PageURL        string              `json:"page_url"`
			IdempotencyKey string              `json:"idempotency_key"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			writeJSON(w, 400, map[string]any{"ok": false, "error": "bad json"})
			return
		}
		decodedFiles := make(map[string][]byte)
		for _, f := range payload.Files {
			name := SafeName(f["name"])
			raw, err := base64.StdEncoding.DecodeString(f["data_b64"])
			if err != nil {
				logger.Logf("file decode failed: %s", name)
				continue
			}
			decodedFiles[name] = raw
		}
		src := strings.TrimSpace(payload.Source)
		if src == "" {
			src = "http"
		}
		m, stopped, dup := hub.HandleInbound(src, payload.Text, payload.ReplyCount, payload.Links, payload.PageURL, payload.IdempotencyKey, decodedFiles)
		if stopped {
			writeJSON(w, 200, map[string]any{"ok": true, "stopped": true})
			return
		}
		id := ""
		if m != nil {
			id = m.ID
		}
		writeJSON(w, 200, map[string]any{"ok": true, "id": id, "duplicate": dup})
	}))

	mux.HandleFunc("/bridge/inbox/ack", cors(logger, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]any{"ok": false, "error": "POST only"})
			return
		}
		var p struct {
			ID    string `json:"id"`
			OK    bool   `json:"ok"`
			Error string `json:"error"`
			Fatal bool   `json:"fatal"`
		}
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil || p.ID == "" {
			writeJSON(w, 400, map[string]any{"ok": false, "error": "id required"})
			return
		}
		m, ok := store.AckInbound(p.ID, p.OK, p.Error, p.Fatal)
		if !ok {
			writeJSON(w, 404, map[string]any{"ok": false, "error": "not found"})
			return
		}
		hub.BroadcastState()
		hub.BroadcastQueueUpdate()
		writeJSON(w, 200, map[string]any{"ok": true, "message": m})
	}))

	mux.HandleFunc("/bridge/outbox", cors(logger, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			var p struct {
				ID     string   `json:"id"`
				Source string   `json:"source"`
				Text   string   `json:"text"`
				Files  []string `json:"files"`
			}
			if err := json.NewDecoder(r.Body).Decode(&p); err != nil || strings.TrimSpace(p.Text) == "" {
				writeJSON(w, 400, map[string]any{"ok": false, "error": "empty text"})
				return
			}
			m := hub.EnqueueOutbound(p.ID, p.Source, p.Text, p.Files)
			writeJSON(w, 200, map[string]any{"ok": true, "id": m.ID, "message": m})
			return
		}
		newOut, _ := store.SyncLegacyDisk()
		if newOut > 0 {
			hub.TriggerOutbound()
		}
		after := r.URL.Query().Get("after")
		all := store.ListOutbound()
		out := make([]*Message, 0)
		for _, m := range all {
			if m.Status != StatusQueued && m.Status != StatusDispatched {
				continue
			}
			if after == "" || m.ID > after {
				out = append(out, m)
			}
		}
		writeJSON(w, 200, map[string]any{"ok": true, "items": out})
	}))

	mux.HandleFunc("/bridge/outbox/ack", cors(logger, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]any{"ok": false, "error": "POST only"})
			return
		}
		var p struct {
			ID    string `json:"id"`
			OK    bool   `json:"ok"`
			Error string `json:"error"`
			Fatal bool   `json:"fatal"`
			Hold  bool   `json:"hold"`
		}
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil || p.ID == "" {
			writeJSON(w, 400, map[string]any{"ok": false, "error": "id required"})
			return
		}
		m, found, _ := store.AckOutbound(p.ID, p.OK, p.Error, p.Fatal, p.Hold)
		if !found {
			writeJSON(w, 404, map[string]any{"ok": false, "error": "not found"})
			return
		}
		if p.OK {
			hub.TriggerOutbound()
		}
		hub.BroadcastState()
		hub.BroadcastQueueUpdate()
		writeJSON(w, 200, map[string]any{"ok": true, "message": m})
	}))

	mux.HandleFunc("/bridge/manual-send", cors(logger, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]any{"ok": false, "error": "POST only"})
			return
		}
		var p struct {
			Text   string   `json:"text"`
			Files  []string `json:"files"`
			Source string   `json:"source"`
		}
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil || strings.TrimSpace(p.Text) == "" {
			writeJSON(w, 400, map[string]any{"ok": false, "error": "empty text"})
			return
		}
		if p.Source == "" {
			p.Source = "manual"
		}
		m := hub.EnqueueOutbound("", p.Source, p.Text, p.Files)
		writeJSON(w, 200, map[string]any{"ok": true, "id": m.ID})
	}))

	// Multipart upload + enqueue for interactive agent workbench (synchronous file write avoids WS fetch race).
	mux.HandleFunc("/bridge/send-with-files", cors(logger, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]any{"ok": false, "error": "POST only"})
			return
		}
		if err := r.ParseMultipartForm(32 << 20); err != nil {
			writeJSON(w, 400, map[string]any{"ok": false, "error": "invalid multipart form: " + err.Error()})
			return
		}
		text := strings.TrimSpace(r.FormValue("text"))
		source := strings.TrimSpace(r.FormValue("source"))
		if source == "" {
			source = "agent-workbench"
		}
		ackInboxID := strings.TrimSpace(r.FormValue("ack_inbox_id"))

		id := store.ReserveID()
		outDir := filepath.Join(store.root, "outbox", id)
		var savedFiles []string

		if r.MultipartForm != nil {
			for _, fh := range r.MultipartForm.File["files"] {
				f, err := fh.Open()
				if err != nil {
					continue
				}
				raw, err := io.ReadAll(io.LimitReader(f, 32<<20))
				_ = f.Close()
				if err != nil {
					continue
				}
				safe := SafeName(fh.Filename)
				if err := os.MkdirAll(outDir, 0o755); err != nil {
					writeJSON(w, 500, map[string]any{"ok": false, "error": err.Error()})
					return
				}
				if err := os.WriteFile(filepath.Join(outDir, safe), raw, 0o644); err != nil {
					writeJSON(w, 500, map[string]any{"ok": false, "error": err.Error()})
					return
				}
				savedFiles = append(savedFiles, safe)
			}
		}

		if text == "" && len(savedFiles) == 0 {
			writeJSON(w, 400, map[string]any{"ok": false, "error": "empty text and files"})
			return
		}
		if ackInboxID != "" {
			store.AckInbound(ackInboxID, true, "", false)
		}
		m := hub.EnqueueOutbound(id, source, text, savedFiles)
		writeJSON(w, 200, map[string]any{"ok": true, "id": m.ID, "files": savedFiles})
	}))

	mux.HandleFunc("/bridge/inbox/discard-pending", cors(logger, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]any{"ok": false, "error": "POST only"})
			return
		}
		discarded := store.DiscardPendingInbound()
		logger.Logf("inbox discard-pending cleared=%d", discarded)
		hub.BroadcastState()
		hub.BroadcastQueueUpdate()
		writeJSON(w, 200, map[string]any{"ok": true, "discarded": discarded})
	}))

	mux.HandleFunc("/bridge/outbox/discard-pending", cors(logger, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]any{"ok": false, "error": "POST only"})
			return
		}
		cursor := r.URL.Query().Get("cursor")
		discarded := store.DiscardPendingOutbound(cursor)
		logger.Logf("discard-pending cursor=%q cleared=%d", cursor, discarded)
		if discarded > 0 {
			hub.CancelOutbound("")
		}
		hub.BroadcastState()
		hub.BroadcastQueueUpdate()
		writeJSON(w, 200, map[string]any{"ok": true, "discarded": discarded})
	}))

	mux.HandleFunc("/bridge/message/retry", cors(logger, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]any{"ok": false, "error": "POST only"})
			return
		}
		var p struct {
			Direction string `json:"direction"`
			ID        string `json:"id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil || p.ID == "" {
			writeJSON(w, 400, map[string]any{"ok": false, "error": "direction and id required"})
			return
		}
		if p.Direction == "" {
			p.Direction = DirOutbound
		}
		m, ok := store.RetryMessage(p.Direction, p.ID)
		if !ok {
			writeJSON(w, 404, map[string]any{"ok": false, "error": "not found"})
			return
		}
		logger.Logf("message retried: %s/%s", p.Direction, p.ID)
		if p.Direction == DirOutbound {
			hub.TriggerOutbound()
		} else {
			hub.TriggerInbound()
		}
		hub.BroadcastState()
		hub.BroadcastQueueUpdate()
		writeJSON(w, 200, map[string]any{"ok": true, "message": m})
	}))

	mux.HandleFunc("/bridge/message/discard", cors(logger, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]any{"ok": false, "error": "POST only"})
			return
		}
		var p struct {
			Direction string `json:"direction"`
			ID        string `json:"id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil || p.ID == "" {
			writeJSON(w, 400, map[string]any{"ok": false, "error": "direction and id required"})
			return
		}
		if p.Direction == "" {
			p.Direction = DirOutbound
		}
		m, ok := store.DiscardMessage(p.Direction, p.ID)
		if !ok {
			writeJSON(w, 404, map[string]any{"ok": false, "error": "not found"})
			return
		}
		logger.Logf("message discarded: %s/%s", p.Direction, p.ID)
		if p.Direction == DirOutbound {
			hub.CancelOutbound(p.ID)
		}
		hub.BroadcastState()
		hub.BroadcastQueueUpdate()
		writeJSON(w, 200, map[string]any{"ok": true, "message": m})
	}))

	mux.HandleFunc("/bridge/agent-log", cors(logger, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]any{"ok": false, "error": "POST only"})
			return
		}
		var p struct {
			Level  string `json:"level"`
			Event  string `json:"event"`
			Detail string `json:"detail"`
		}
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			writeJSON(w, 400, map[string]any{"ok": false, "error": "bad json"})
			return
		}
		logger.Logf("[%s] %s | %s", p.Level, p.Event, p.Detail)
		writeJSON(w, 200, map[string]any{"ok": true})
	}))

	mux.HandleFunc("/bridge/file", cors(logger, func(w http.ResponseWriter, r *http.Request) {
		serveSafeFile(w, filepath.Join(store.root, "outbox"), r.URL.Query().Get("id"), r.URL.Query().Get("name"), false)
	}))

	mux.HandleFunc("/bridge/inbox-file", cors(logger, func(w http.ResponseWriter, r *http.Request) {
		serveSafeFile(w, filepath.Join(store.root, "inbox"), r.URL.Query().Get("id"), r.URL.Query().Get("name"), true)
	}))

	// ---------- Admin & Control API ----------
	mux.HandleFunc("/api/status", cors(logger, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, hub.AdminSnapshot())
	}))

	mux.HandleFunc("/api/toggle_bridge", cors(logger, func(w http.ResponseWriter, r *http.Request) {
		st := store.ToggleBridging()
		logger.Logf("bridging toggled -> %v (api)", st.Bridging)
		hub.BroadcastState()
		hub.BroadcastQueueUpdate()
		if st.Bridging {
			hub.TriggerOutbound()
			hub.TriggerInbound()
		}
		writeJSON(w, 200, map[string]any{"ok": true, "bridging": st.Bridging})
	}))

	mux.HandleFunc("/api/set_bridging", cors(logger, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]any{"ok": false, "error": "POST only"})
			return
		}
		var p struct {
			Bridging bool `json:"bridging"`
		}
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			writeJSON(w, 400, map[string]any{"ok": false, "error": "bad json"})
			return
		}
		st := store.SetBridging(p.Bridging)
		logger.Logf("bridging set -> %v (api)", st.Bridging)
		hub.BroadcastState()
		hub.BroadcastQueueUpdate()
		if st.Bridging {
			hub.TriggerOutbound()
			hub.TriggerInbound()
		}
		writeJSON(w, 200, map[string]any{"ok": true, "bridging": st.Bridging})
	}))

	mux.HandleFunc("/api/toggle_ack", cors(logger, func(w http.ResponseWriter, r *http.Request) {
		st := store.ToggleAutoAck()
		logger.Logf("auto-ack toggled -> %v", st.AutoAck)
		hub.BroadcastState()
		writeJSON(w, 200, map[string]any{"ok": true, "auto_ack": st.AutoAck})
	}))

	mux.HandleFunc("/api/resume_circuit", cors(logger, func(w http.ResponseWriter, r *http.Request) {
		st := store.ResumeCircuit()
		logger.Logf("circuit breaker resumed (api)")
		hub.BroadcastState()
		hub.BroadcastQueueUpdate()
		hub.TriggerOutbound()
		hub.TriggerInbound()
		writeJSON(w, 200, map[string]any{"ok": true, "circuit_broken": st.CircuitBroken})
	}))

	mux.HandleFunc("/api/toggle_circuit", cors(logger, func(w http.ResponseWriter, r *http.Request) {
		st := store.ToggleCircuitGuard()
		logger.Logf("circuit guard disabled -> %v (api)", st.CircuitDisabled)
		hub.BroadcastState()
		hub.BroadcastQueueUpdate()
		if !st.CircuitBroken {
			hub.TriggerOutbound()
			hub.TriggerInbound()
		}
		writeJSON(w, 200, map[string]any{"ok": true, "circuit_disabled": st.CircuitDisabled})
	}))

	mux.HandleFunc("/api/circuit_config", cors(logger, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]any{"ok": false, "error": "POST only"})
			return
		}
		var p struct {
			MaxSends   int `json:"max_sends"`
			WindowMins int `json:"window_mins"`
		}
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil || p.MaxSends < 1 || p.WindowMins < 1 {
			writeJSON(w, 400, map[string]any{"ok": false, "error": "invalid max_sends or window_mins"})
			return
		}
		st := store.SetCircuitConfig(p.MaxSends, p.WindowMins)
		logger.Logf("circuit config updated -> %d条/%d分", st.CircuitMaxSends, st.CircuitWindowMins)
		hub.BroadcastState()
		hub.BroadcastQueueUpdate()
		writeJSON(w, 200, map[string]any{
			"ok":                  true,
			"circuit_max_sends":   st.CircuitMaxSends,
			"circuit_window_mins": st.CircuitWindowMins,
		})
	}))

	mux.HandleFunc("/api/security_config", cors(logger, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			writeJSON(w, 200, map[string]any{
				"ok":      true,
				"config":  store.SecurityConfig(),
				"runtime": store.SecurityRuntime(),
			})
			return
		}
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]any{"ok": false, "error": "GET or POST only"})
			return
		}
		var cfg SecurityConfig
		if err := json.NewDecoder(r.Body).Decode(&cfg); err != nil {
			writeJSON(w, 400, map[string]any{"ok": false, "error": "invalid security config json"})
			return
		}
		saved := store.SetSecurityConfig(cfg)
		logger.Logf("security config updated (api): circuit=%d/%dm reminder=%v(%d/+%d,bi=%v) autostop=streak:%d(short=%v<%d,kw=%v:%d,mode=%s)",
			saved.CircuitMaxSends, saved.CircuitWindowMins, saved.ReminderEnabled, saved.ReminderStartRound, saved.ReminderInterval, saved.ReminderBidirectional,
			saved.AutoStopStreakLimit, saved.AutoStopShortEnabled, saved.AutoStopShortMaxChars, saved.AutoStopKeywordEnabled, len(saved.AutoStopKeywords), saved.AutoStopMatchMode)
		hub.BroadcastState()
		hub.BroadcastQueueUpdate()
		if !store.State().CircuitBroken {
			hub.TriggerOutbound()
			hub.TriggerInbound()
		}
		writeJSON(w, 200, map[string]any{"ok": true, "config": saved, "runtime": store.SecurityRuntime()})
	}))

	mux.HandleFunc("/api/security_reset", cors(logger, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]any{"ok": false, "error": "POST only"})
			return
		}
		store.ResetGuardrailCounters()
		logger.Logf("guardrail counters reset (api)")
		hub.BroadcastState()
		writeJSON(w, 200, map[string]any{"ok": true, "runtime": store.SecurityRuntime()})
	}))

	mux.HandleFunc("/api/retention_config", cors(logger, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]any{"ok": false, "error": "POST only"})
			return
		}
		var p struct {
			Disabled bool `json:"disabled"`
			Days     int  `json:"days"`
		}
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil || p.Days < 1 {
			writeJSON(w, 400, map[string]any{"ok": false, "error": "invalid days"})
			return
		}
		st := store.SetRetentionConfig(p.Disabled, p.Days)
		logger.Logf("retention config updated -> disabled=%v days=%d", st.AutoCleanDisabled, st.RetentionDays)
		hub.BroadcastState()
		writeJSON(w, 200, map[string]any{
			"ok":                  true,
			"auto_clean_disabled": st.AutoCleanDisabled,
			"retention_days":      st.RetentionDays,
		})
	}))

	mux.HandleFunc("/api/cleanup_now", cors(logger, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]any{"ok": false, "error": "POST only"})
			return
		}
		inN, outN := hub.RunCleanup(true)
		writeJSON(w, 200, map[string]any{"ok": true, "inbox_removed": inN, "outbox_removed": outN})
	}))

	mux.HandleFunc("/api/bind_client", cors(logger, func(w http.ResponseWriter, r *http.Request) {
		var p struct {
			ClientID string `json:"client_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil || p.ClientID == "" {
			writeJSON(w, 400, map[string]any{"ok": false, "error": "client_id required"})
			return
		}
		if !hub.SetActiveExtension(p.ClientID) {
			writeJSON(w, 404, map[string]any{"ok": false, "error": "client not connected"})
			return
		}
		logger.Logf("active extension switched -> %s", p.ClientID)
		writeJSON(w, 200, map[string]any{"ok": true})
	}))

	mux.HandleFunc("/api/set_target", cors(logger, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]any{"ok": false, "error": "POST only"})
			return
		}
		var p struct {
			Target string `json:"target"`
		}
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil || strings.TrimSpace(p.Target) == "" {
			writeJSON(w, 400, map[string]any{"ok": false, "error": "target required"})
			return
		}
		st, err := hub.SetActiveTarget(p.Target)
		if err != nil {
			writeJSON(w, 404, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "active_target": st.ActiveTarget})
	}))

	mux.HandleFunc("/api/lock_session", cors(logger, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]any{"ok": false, "error": "POST only"})
			return
		}
		var p struct {
			SessionID string `json:"session_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			writeJSON(w, 400, map[string]any{"ok": false, "error": "bad json"})
			return
		}
		st := store.SetLockedSessionID(p.SessionID)
		logger.Logf("locked_session_id set -> %q (api)", st.LockedSessionID)
		hub.BroadcastState()
		hub.BroadcastQueueUpdate()
		hub.TriggerOutbound()
		writeJSON(w, 200, map[string]any{"ok": true, "locked_session_id": st.LockedSessionID})
	}))

	mux.HandleFunc("/api/lock_agent_session", cors(logger, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]any{"ok": false, "error": "POST only"})
			return
		}
		var p struct {
			SessionID string `json:"session_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			writeJSON(w, 400, map[string]any{"ok": false, "error": "bad json"})
			return
		}
		sid := strings.TrimSpace(p.SessionID)
		if sid == "new" {
			writeJSON(w, 400, map[string]any{"ok": false, "error": "请先在本地 Agent 发送一条消息生成有效会话 ID 后再锁定"})
			return
		}
		st := hub.SetLockedAgentSessionID(sid)
		writeJSON(w, 200, map[string]any{"ok": true, "locked_agent_session_id": st.LockedAgentSessionID})
	}))

	mux.HandleFunc("/", cors(logger, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			writeJSON(w, 404, map[string]any{"ok": false, "error": "unknown path"})
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "service": "webai-bridge-hub", "status_url": "/bridge/status"})
	}))

	return mux
}
