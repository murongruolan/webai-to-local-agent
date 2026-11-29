package core

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func newTestEnv(t *testing.T) (string, *Logger, *Store, *Hub) {
	t.Helper()
	dir := t.TempDir()
	logger := NewLogger("")
	store := NewStore(dir, logger)
	hub := NewHub(store, logger)
	return dir, logger, store, hub
}

func TestDiscardPendingNoDeadlock(t *testing.T) {
	_, _, store, _ := newTestEnv(t)
	defer store.Close()

	m1 := store.EnqueueOutbound("", "manual", "msg1", nil)
	m2 := store.EnqueueOutbound("", "manual", "msg2", nil)
	m3 := store.EnqueueOutbound("", "manual", "msg3", nil)

	// Ack m1 so only m2 and m3 remain pending.
	claimed, ok := store.ClaimNextOutbound(time.Now())
	if !ok || claimed.ID != m1.ID {
		t.Fatalf("expected %s first, got %+v", m1.ID, claimed)
	}
	store.AckOutbound(m1.ID, true, "", false, false)

	done := make(chan int, 1)
	go func() {
		done <- store.DiscardPendingOutbound("")
	}()

	select {
	case n := <-done:
		if n != 2 {
			t.Fatalf("expected 2 discarded (m2, m3), got %d (m2=%s m3=%s)", n, m2.ID, m3.ID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("DiscardPendingOutbound deadlocked")
	}
}

func TestStrictFIFOSingleFlightAndRetryDeadLetter(t *testing.T) {
	_, _, store, _ := newTestEnv(t)
	defer store.Close()

	m1 := store.EnqueueOutbound("", "agent", "first", nil)
	m2 := store.EnqueueOutbound("", "agent", "second", nil)

	c1, ok := store.ClaimNextOutbound(time.Now())
	if !ok || c1.ID != m1.ID {
		t.Fatalf("expected m1 claimed, got %v", c1)
	}

	// While m1 is in-flight, m2 must NOT be claimed (no skipping!).
	if c2, ok2 := store.ClaimNextOutbound(time.Now()); ok2 || c2 != nil {
		t.Fatalf("expected single-flight block while m1 dispatched, got %+v", c2)
	}

	// Fail m1 MaxSendAttempts times -> transitions to dead_letter, unblocking m2.
	for i := 0; i < MaxSendAttempts; i++ {
		if i > 0 {
			cRetry, okR := store.ClaimNextOutbound(time.Now())
			if !okR || cRetry.ID != m1.ID {
				t.Fatalf("expected m1 retry %d, got %+v", i, cRetry)
			}
		}
		updated, found, _ := store.AckOutbound(m1.ID, false, "timeout", false, false)
		if !found {
			t.Fatal("m1 not found")
		}
		if i < MaxSendAttempts-1 && updated.Status != StatusQueued {
			t.Fatalf("expected queued before max attempts, got %s", updated.Status)
		}
		if i == MaxSendAttempts-1 && updated.Status != StatusDeadLetter {
			t.Fatalf("expected dead_letter at max attempts, got %s", updated.Status)
		}
	}

	c2, ok := store.ClaimNextOutbound(time.Now())
	if !ok || c2.ID != m2.ID {
		t.Fatalf("expected m2 claimed after m1 dead-lettered, got %+v", c2)
	}
}

func TestLeaseExpiryPreservesFIFOOrder(t *testing.T) {
	_, _, store, _ := newTestEnv(t)
	defer store.Close()

	m1 := store.EnqueueOutbound("", "agent", "first", nil)
	_ = store.EnqueueOutbound("", "agent", "second", nil)

	c1, ok := store.ClaimNextOutbound(time.Now())
	if !ok || c1.ID != m1.ID {
		t.Fatalf("expected m1 first, got %+v", c1)
	}

	// Simulate lease expiry (> InFlightTimeoutSec later): m1 must be re-claimed BEFORE m2.
	future := time.Now().Add((InFlightTimeoutSec + 5) * time.Second)
	recovered, ok2 := store.ClaimNextOutbound(future)
	if !ok2 || recovered.ID != m1.ID {
		t.Fatalf("expected expired m1 re-claimed in FIFO order before m2, got %+v", recovered)
	}
}

func TestLegacyBootstrapAndExternalIndexSync(t *testing.T) {
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, "outbox"), 0o755)
	_ = os.MkdirAll(filepath.Join(dir, "inbox", "20261126-000001-000"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "inbox", "20261126-000001-000", "message.json"),
		[]byte(`{"id":"20261126-000001-000","text":"old","created":"2026-11-26"}`), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "inbox", "20261126-000001-000", ".done"), []byte("1"), 0o644)

	oldIndex := []legacyOutboxItem{{ID: "20261126-000002-000", Text: "already sent"}}
	raw, _ := json.Marshal(oldIndex)
	idxPath := filepath.Join(dir, "outbox", "index.json")
	_ = os.WriteFile(idxPath, raw, 0o644)

	logger := NewLogger("")
	store := NewStore(dir, logger)
	defer store.Close()

	// Historical item must be imported as acked, NOT re-queued!
	if _, ok := store.ClaimNextOutbound(time.Now()); ok {
		t.Fatal("pre-v3 historical outbox item should not be re-queued")
	}

	// Simulate an external legacy script appending a new entry to index.json.
	time.Sleep(20 * time.Millisecond)
	newIndex := append(oldIndex, legacyOutboxItem{
		ID: "20261126-150000-001", Text: "new external reply", Files: []string{"report.json"},
	})
	raw2, _ := json.Marshal(newIndex)
	_ = os.WriteFile(idxPath, raw2, 0o644)

	added, _ := store.SyncLegacyDisk()
	if added != 1 {
		t.Fatalf("expected 1 externally added item synced, got %d", added)
	}
	claimed, ok := store.ClaimNextOutbound(time.Now())
	if !ok || claimed.ID != "20261126-150000-001" {
		t.Fatalf("expected external item claimed, got %+v", claimed)
	}
}

func TestStopCommandAndCircuitBreaker(t *testing.T) {
	_, _, store, hub := newTestEnv(t)
	defer store.Close()

	// Stop command pauses bridging centrally without queuing.
	m, stopped, _ := hub.HandleInbound("ext", `停止吧 "stop.webai_to_localagent.gemini"`, 1, nil, "", "", nil)
	if !stopped || m != nil {
		t.Fatalf("expected stop command to halt without enqueuing")
	}
	if store.State().Bridging {
		t.Fatal("expected bridging=false after stop command")
	}

	store.SetBridging(true)
	// Manual/workbench sends must NOT trip the automatic loop circuit breaker.
	for i := 0; i < CircuitMaxSends+2; i++ {
		msg := store.EnqueueOutbound("", "agent-workbench", "manual hi", nil)
		c, ok := store.ClaimNextOutbound(time.Now())
		if !ok || c.ID != msg.ID {
			t.Fatalf("expected manual claim %d", i)
		}
		store.AckOutbound(msg.ID, true, "", false, false)
	}
	if store.State().CircuitBroken {
		t.Fatal("manual/workbench sends must not trip automatic circuit breaker")
	}

	// Automated agent sends trip circuit breaker at CircuitMaxSends.
	for i := 0; i < CircuitMaxSends; i++ {
		msg := store.EnqueueOutbound("", "workbuddy", "hi", nil)
		c, ok := store.ClaimNextOutbound(time.Now())
		if !ok || c.ID != msg.ID {
			t.Fatalf("expected claim %d", i)
		}
		store.AckOutbound(msg.ID, true, "", false, false)
	}
	if !store.State().CircuitBroken {
		t.Fatal("expected circuit breaker to trip after CircuitMaxSends")
	}
	extra := store.EnqueueOutbound("", "agent", "blocked", nil)
	if c, ok := store.ClaimNextOutbound(time.Now()); ok || c != nil {
		t.Fatalf("expected outbound blocked by circuit breaker, got %+v (extra=%s)", c, extra.ID)
	}

	store.ResumeCircuit()
	if store.State().CircuitBroken {
		t.Fatal("expected circuit breaker cleared after resume")
	}
	if c, ok := store.ClaimNextOutbound(time.Now()); !ok || c.ID != extra.ID {
		t.Fatalf("expected extra claimed after circuit resume")
	}
}

func TestWebSocketEndToEnd(t *testing.T) {
	_, logger, store, hub := newTestEnv(t)
	defer store.Close()
	hub.Start()
	defer hub.Stop()

	srv := httptest.NewServer(SetupRoutes(hub, store, logger))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws/extension?client_id=test-ext&browser=chrome&tab_id=42"
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("ws dial failed: %v", err)
	}
	defer conn.Close()

	// 1. Read initial state frame.
	var first WSFrame
	if err := conn.ReadJSON(&first); err != nil || first.Type != "state" {
		t.Fatalf("expected initial state frame, got %+v err=%v", first, err)
	}

	// 2. Enqueue outbound -> extension receives dispatch_outbound immediately.
	out := hub.EnqueueOutbound("", "manual", "hello gemini", nil)
	var disp WSFrame
	dispDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(dispDeadline) {
		_ = conn.SetReadDeadline(dispDeadline)
		if err := conn.ReadJSON(&disp); err != nil {
			t.Fatalf("read failed waiting for dispatch_outbound: %v", err)
		}
		if disp.Type == "dispatch_outbound" {
			break
		}
	}
	if disp.Type != "dispatch_outbound" || disp.ID != out.ID {
		t.Fatalf("expected dispatch_outbound for %s, got %+v", out.ID, disp)
	}

	// 3. Extension sends outbound_ack.
	if err := conn.WriteJSON(WSFrame{Type: "outbound_ack", ID: out.ID, OK: true}); err != nil {
		t.Fatal(err)
	}

	// 4. Extension sends inbound_reply -> receives inbound_ack.
	if err := conn.WriteJSON(WSFrame{
		Type:           "inbound_reply",
		Text:           "gemini answer",
		ReplyCount:     2,
		IdempotencyKey: "k-1",
	}); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(2 * time.Second)
	gotInboundAck := false
	for time.Now().Before(deadline) {
		var f WSFrame
		_ = conn.SetReadDeadline(deadline)
		if err := conn.ReadJSON(&f); err != nil {
			break
		}
		if f.Type == "inbound_ack" && f.IdempotencyKey == "k-1" && f.OK {
			gotInboundAck = true
			break
		}
	}
	if !gotInboundAck {
		t.Fatal("did not receive inbound_ack")
	}

	// Verify file endpoint traversal guard still works.
	resp, err := http.Get(srv.URL + "/bridge/file?id=..&name=etc")
	if err != nil || resp.StatusCode != 404 {
		t.Fatalf("expected 404 on traversal check, got %v %v", resp, err)
	}
}

func TestWorkbenchMultipartSendAndFileDownload(t *testing.T) {
	_, logger, store, hub := newTestEnv(t)
	defer store.Close()

	inMsg, _, _ := store.EnqueueInbound("from gemini", 1, nil, "", "k-wb", nil)
	srv := httptest.NewServer(SetupRoutes(hub, store, logger))
	defer srv.Close()

	respWb, err := http.Get(srv.URL + "/bridge/status")
	if err != nil || respWb.StatusCode != 200 {
		t.Fatalf("expected /bridge/status 200, got %v %v", respWb, err)
	}
	_ = respWb.Body.Close()

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("text", "reply with attachment")
	_ = mw.WriteField("ack_inbox_id", inMsg.ID)
	fw, err := mw.CreateFormFile("files", "sample.txt")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fw.Write([]byte("hello attachment content"))
	_ = mw.Close()

	resp, err := http.Post(srv.URL+"/bridge/send-with-files", mw.FormDataContentType(), &buf)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("send-with-files failed: %v %v", resp, err)
	}
	var res struct {
		OK    bool     `json:"ok"`
		ID    string   `json:"id"`
		Files []string `json:"files"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil || !res.OK || len(res.Files) != 1 {
		t.Fatalf("unexpected send-with-files response: %+v err=%v", res, err)
	}
	_ = resp.Body.Close()

	// Attachment must already exist on disk synchronously for immediate WS download.
	fResp, err := http.Get(srv.URL + "/bridge/file?id=" + res.ID + "&name=sample.txt")
	if err != nil || fResp.StatusCode != 200 {
		t.Fatalf("expected file download 200, got %v %v", fResp, err)
	}
	raw, _ := io.ReadAll(fResp.Body)
	_ = fResp.Body.Close()
	if string(raw) != "hello attachment content" {
		t.Fatalf("unexpected file bytes: %q", string(raw))
	}

	// Verify inbound message was marked acked.
	for _, m := range store.ListInbound() {
		if m.ID == inMsg.ID && m.Status != StatusAcked {
			t.Fatalf("expected inbound %s acked, got %s", inMsg.ID, m.Status)
		}
	}
}

func TestLockedSessionHoldAndDeduplication(t *testing.T) {
	_, logger, store, hub := newTestEnv(t)
	defer store.Close()
	hub.Start()
	defer hub.Stop()

	srv := httptest.NewServer(SetupRoutes(hub, store, logger))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws/extension?client_id=lock-ext&browser=Edge&tab_id=7&page_url=" +
		"https://gemini.google.com/u/0/app/other_session_999"
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	// Drain initial state frame.
	var initF WSFrame
	_ = conn.ReadJSON(&initF)

	// Lock session to c561109c8028f24a while browser is on other_session_999.
	if err := conn.WriteJSON(WSFrame{Type: "set_locked_session", SessionID: "c561109c8028f24a"}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)

	// Outbound must be HELD in queued, NOT dispatched to other_session_999.
	out := hub.EnqueueOutbound("", "agent-workbench", "only for locked chat", nil)
	time.Sleep(100 * time.Millisecond)
	for _, m := range store.ListOutbound() {
		if m.ID == out.ID && m.Status != StatusQueued {
			t.Fatalf("expected held outbound status=queued, got %s", m.Status)
		}
	}

	// Inbound from other_session_999 must be rejected as session_mismatch.
	if err := conn.WriteJSON(WSFrame{
		Type:           "inbound_reply",
		Text:           "noise from wrong chat",
		PageURL:        "https://gemini.google.com/u/0/app/other_session_999",
		IdempotencyKey: "noise-1",
	}); err != nil {
		t.Fatal(err)
	}

	gotMismatch := false
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		var f WSFrame
		_ = conn.SetReadDeadline(deadline)
		if err := conn.ReadJSON(&f); err != nil {
			break
		}
		if f.Type == "inbound_ack" && f.IdempotencyKey == "noise-1" && f.Detail == "session_mismatch" {
			gotMismatch = true
			break
		}
	}
	if !gotMismatch {
		t.Fatal("expected session_mismatch ack for unlocked session")
	}

	// Now switch back to locked session -> held outbound must dispatch immediately!
	if err := conn.WriteJSON(WSFrame{
		Type:    "session_changed",
		PageURL: "https://gemini.google.com/u/0/app/c561109c8028f24a?pli=1",
	}); err != nil {
		t.Fatal(err)
	}

	gotDisp := false
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		var f WSFrame
		_ = conn.SetReadDeadline(deadline)
		if err := conn.ReadJSON(&f); err != nil {
			break
		}
		if f.Type == "dispatch_outbound" && f.ID == out.ID {
			gotDisp = true
			break
		}
	}
	if !gotDisp {
		t.Fatal("expected held outbound to dispatch immediately upon returning to locked session")
	}
}

func TestInboundImageUploadAndServe(t *testing.T) {
	_, logger, store, hub := newTestEnv(t)
	defer store.Close()

	srv := httptest.NewServer(SetupRoutes(hub, store, logger))
	defer srv.Close()

	imgBytes := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 1, 2, 3}
	body, _ := json.Marshal(map[string]any{
		"source":          "extension:test",
		"text":            "画好了猫猫",
		"idempotency_key": "img-key-1",
		"files": []map[string]string{
			{"name": "gemini-image-1.png", "data_b64": base64.StdEncoding.EncodeToString(imgBytes)},
		},
	})
	resp, err := http.Post(srv.URL+"/bridge/inbox", "application/json", bytes.NewReader(body))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("POST /bridge/inbox failed: %v %v", resp, err)
	}
	var res struct {
		OK bool   `json:"ok"`
		ID string `json:"id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil || !res.OK || res.ID == "" {
		t.Fatalf("unexpected /bridge/inbox resp: %+v err=%v", res, err)
	}
	_ = resp.Body.Close()

	fResp, err := http.Get(srv.URL + "/bridge/inbox-file?id=" + res.ID + "&name=gemini-image-1.png")
	if err != nil || fResp.StatusCode != 200 {
		t.Fatalf("GET /bridge/inbox-file failed: %v %v", fResp, err)
	}
	got, _ := io.ReadAll(fResp.Body)
	_ = fResp.Body.Close()
	if !bytes.Equal(got, imgBytes) {
		t.Fatalf("downloaded bytes mismatch: %v", got)
	}
	if ct := fResp.Header.Get("Content-Type"); !strings.Contains(ct, "image/png") {
		t.Fatalf("expected image/png content-type, got %q", ct)
	}
}

type mockActiveAdapter struct {
	hub         *Hub
	mu          sync.Mutex
	activated   int
	deactivated int
	dispatched  []string
	lockedIDs   []string
}

func (m *mockActiveAdapter) Name() string { return "mock_agent" }
func (m *mockActiveAdapter) Mode() string { return "active_push" }
func (m *mockActiveAdapter) OnLockedSessionChanged(sessionID string) {
	m.mu.Lock()
	m.lockedIDs = append(m.lockedIDs, sessionID)
	m.mu.Unlock()
}
func (m *mockActiveAdapter) Info() AdapterInfo {
	m.mu.Lock()
	defer m.mu.Unlock()
	return AdapterInfo{
		Name:      m.Name(),
		Label:     "Mock Agent",
		Mode:      m.Mode(),
		Connected: m.activated > m.deactivated,
	}
}
func (m *mockActiveAdapter) Activate() {
	m.mu.Lock()
	m.activated++
	m.mu.Unlock()
}
func (m *mockActiveAdapter) Deactivate() {
	m.mu.Lock()
	m.deactivated++
	m.mu.Unlock()
}
func (m *mockActiveAdapter) Dispatch(_ context.Context, msg *Message) error {
	m.mu.Lock()
	m.dispatched = append(m.dispatched, msg.Text)
	m.mu.Unlock()
	m.hub.EnqueueAdapterReply(m.Name(), "reply to: "+msg.Text, nil)
	return nil
}

func TestAdapterRegistryLifecycleAndSetTarget(t *testing.T) {
	_, logger, store, hub := newTestEnv(t)
	defer store.Close()

	mock := &mockActiveAdapter{hub: hub}
	hub.RegisterAdapter(mock)
	hub.Start()
	defer hub.Stop()

	srv := httptest.NewServer(SetupRoutes(hub, store, logger))
	defer srv.Close()

	// Unknown target returns 404.
	r404, err := http.Post(srv.URL+"/api/set_target", "application/json", strings.NewReader(`{"target":"nonexistent"}`))
	if err != nil || r404.StatusCode != 404 {
		t.Fatalf("expected 404 on unknown target, got %v %v", r404, err)
	}
	_ = r404.Body.Close()

	// Switch to mock_agent via /api/set_target.
	r200, err := http.Post(srv.URL+"/api/set_target", "application/json", strings.NewReader(`{"target":"mock_agent"}`))
	if err != nil || r200.StatusCode != 200 {
		t.Fatalf("expected 200 on set_target, got %v %v", r200, err)
	}
	_ = r200.Body.Close()

	// Verify active adapter info and activation count.
	infos := hub.AdaptersInfo()
	if len(infos) != 2 || infos[0].Name != "file_queue" || infos[1].Name != "mock_agent" || !infos[1].Connected {
		t.Fatalf("unexpected adapters info: %+v", infos)
	}

	// Send inbound -> mock_agent dispatches synchronously and queues reply in outbox.
	inMsg, stopped, dup := hub.HandleInbound("test", "hello agent", 1, nil, "", "mock-k-1", nil)
	if stopped || dup || inMsg == nil {
		t.Fatalf("unexpected inbound result: msg=%+v stopped=%v dup=%v", inMsg, stopped, dup)
	}

	deadline := time.Now().Add(2 * time.Second)
	var outText string
	for time.Now().Before(deadline) {
		for _, om := range store.ListOutbound() {
			if om.Source == "mock_agent" {
				outText = om.Text
				break
			}
		}
		if outText != "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if outText != "reply to: hello agent" {
		t.Fatalf("expected reply in outbox, got %q", outText)
	}

	// Switch back to file_queue and verify Deactivate called, plus inbox discard-pending works.
	rBack, err := http.Post(srv.URL+"/api/set_target", "application/json", strings.NewReader(`{"target":"file_queue"}`))
	if err != nil || rBack.StatusCode != 200 {
		t.Fatalf("expected 200 switching back, got %v %v", rBack, err)
	}
	_ = rBack.Body.Close()
	mock.mu.Lock()
	deact := mock.deactivated
	mock.mu.Unlock()
	if deact != 1 {
		t.Fatalf("expected 1 Deactivate call, got %d", deact)
	}

	_, _, _ = store.EnqueueInbound("stale task", 1, nil, "", "stale-1", nil)
	rDisc, err := http.Post(srv.URL+"/bridge/inbox/discard-pending", "application/json", nil)
	if err != nil || rDisc.StatusCode != 200 {
		t.Fatalf("expected 200 on inbox discard-pending, got %v %v", rDisc, err)
	}
	_ = rDisc.Body.Close()
	_, inPend, _, _, _ := store.Counts()
	if inPend != 0 {
		t.Fatalf("expected 0 pending inbound after discard, got %d", inPend)
	}
}

func TestAgentSessionLockAndDoubaoURLParser(t *testing.T) {
	_, logger, store, hub := newTestEnv(t)
	defer store.Close()

	mock := &mockActiveAdapter{hub: hub}
	hub.RegisterAdapter(mock)
	hub.Start()
	defer hub.Stop()

	srv := httptest.NewServer(SetupRoutes(hub, store, logger))
	defer srv.Close()

	// Switch to mock_agent and test /api/lock_agent_session.
	rSet, err := http.Post(srv.URL+"/api/set_target", "application/json", strings.NewReader(`{"target":"mock_agent"}`))
	if err != nil || rSet.StatusCode != 200 {
		t.Fatalf("set_target failed: %v %v", rSet, err)
	}
	_ = rSet.Body.Close()

	rNew, err := http.Post(srv.URL+"/api/lock_agent_session", "application/json", strings.NewReader(`{"session_id":"new"}`))
	if err != nil || rNew.StatusCode != 400 {
		t.Fatalf("expected 400 locking 'new', got %v %v", rNew, err)
	}
	_ = rNew.Body.Close()

	rLock, err := http.Post(srv.URL+"/api/lock_agent_session", "application/json", strings.NewReader(`{"session_id":"38456630283655682"}`))
	if err != nil || rLock.StatusCode != 200 {
		t.Fatalf("lock_agent_session failed: %v %v", rLock, err)
	}
	_ = rLock.Body.Close()

	if got := hub.LockedAgentSessionID(); got != "38456630283655682" {
		t.Fatalf("expected locked agent session 38456630283655682, got %q", got)
	}
	mock.mu.Lock()
	lockedCalls := append([]string(nil), mock.lockedIDs...)
	mock.mu.Unlock()
	if len(lockedCalls) != 1 || lockedCalls[0] != "38456630283655682" {
		t.Fatalf("expected OnLockedSessionChanged notified, got %+v", lockedCalls)
	}


}

func TestCustomCircuitConfigAndSendLocalWithFiles(t *testing.T) {
	dir, logger, store, hub := newTestEnv(t)
	defer store.Close()

	srv := httptest.NewServer(SetupRoutes(hub, store, logger))
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/api/circuit_config", "application/json", strings.NewReader(`{"max_sends":3,"window_mins":5}`))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("circuit_config failed: %v %v", resp, err)
	}
	_ = resp.Body.Close()

	for i := 0; i < 3; i++ {
		m := store.EnqueueOutbound("", "doubao_work", "auto", nil)
		c, ok := store.ClaimNextOutbound(time.Now())
		if !ok || c.ID != m.ID {
			t.Fatalf("claim %d failed", i)
		}
		store.AckOutbound(m.ID, true, "", false, false)
	}
	if !store.State().CircuitBroken {
		t.Fatal("expected circuit breaker to trip at custom threshold 3")
	}

	// SendLocalWithFiles saves attachment and does not fail on desktop-workbench source.
	tmpFile := filepath.Join(dir, "sample.png")
	_ = os.WriteFile(tmpFile, []byte{0x89, 'P', 'N', 'G'}, 0o644)
	sent, err := hub.SendLocalWithFiles("hello from desktop", []string{tmpFile}, false)
	if err != nil {
		t.Fatalf("SendLocalWithFiles failed: %v", err)
	}
	if len(sent.Files) != 1 || sent.Files[0] != "sample.png" {
		t.Fatalf("unexpected saved files: %+v", sent.Files)
	}
	outPath := filepath.Join(dir, "outbox", sent.ID, "sample.png")
	if _, err := os.Stat(outPath); err != nil {
		t.Fatalf("expected attachment copied to %s: %v", outPath, err)
	}
}

func TestRetentionCleanupSafety(t *testing.T) {
	dir, _, store, hub := newTestEnv(t)
	defer store.Close()

	// Create 4 messages: old acked (with files), old dead_letter, old queued, recent acked.
	oldTime := time.Now().AddDate(0, 0, -10).Format(time.RFC3339)

	inOldAcked, _, _ := store.EnqueueInbound("old acked", 1, nil, "", "ret-in-1", map[string][]byte{"a.png": {1, 2}})
	store.AckInbound(inOldAcked.ID, true, "", false)

	outOldAcked := store.EnqueueOutbound("", "doubao_work", "old out", []string{"out.txt"})
	_ = os.MkdirAll(filepath.Join(dir, "outbox", outOldAcked.ID), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "outbox", outOldAcked.ID, "out.txt"), []byte("x"), 0o644)
	store.AckOutbound(outOldAcked.ID, true, "", false, false)

	outOldDead := store.EnqueueOutbound("", "doubao_work", "old dead", nil)
	store.ClaimNextOutbound(time.Now())
	store.AckOutbound(outOldDead.ID, false, "err", true, false)

	inRecentAcked, _, _ := store.EnqueueInbound("recent acked", 1, nil, "", "ret-in-2", nil)
	store.AckInbound(inRecentAcked.ID, true, "", false)

	// Age the three old messages in-memory under lock.
	store.mu.Lock()
	store.inbound[inOldAcked.ID].UpdatedAt = oldTime
	store.outbound[outOldAcked.ID].UpdatedAt = oldTime
	store.outbound[outOldDead.ID].UpdatedAt = oldTime
	store.mu.Unlock()

	// Disabled auto-clean with force=false removes nothing.
	store.SetRetentionConfig(true, 7)
	inR, outR := store.CleanupExpired(time.Now(), false)
	if inR != 0 || outR != 0 {
		t.Fatalf("expected 0 removed when disabled, got %d/%d", inR, outR)
	}

	// Enabled auto-clean (7 days) removes old acked inbox+outbox + attachment folders, preserves dead_letter and recent acked.
	store.SetRetentionConfig(false, 7)
	inR, outR = hub.RunCleanup(false)
	if inR != 1 || outR != 1 {
		t.Fatalf("expected 1/1 expired removed, got %d/%d", inR, outR)
	}
	if _, err := os.Stat(filepath.Join(dir, "inbox", inOldAcked.ID)); !os.IsNotExist(err) {
		t.Fatalf("expected old inbox dir removed, err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "outbox", outOldAcked.ID)); !os.IsNotExist(err) {
		t.Fatalf("expected old outbox dir removed, err=%v", err)
	}
	// Dead letter & recent acked must remain intact.
	foundDead, foundRecent := false, false
	for _, m := range store.ListOutbound() {
		if m.ID == outOldDead.ID {
			foundDead = true
		}
	}
	for _, m := range store.ListInbound() {
		if m.ID == inRecentAcked.ID {
			foundRecent = true
		}
	}
	if !foundDead || !foundRecent {
		t.Fatalf("expected dead_letter (%v) and recent (%v) preserved", foundDead, foundRecent)
	}
}

func TestEnqueueAdapterReplyWithAttachments(t *testing.T) {
	dir, _, store, hub := newTestEnv(t)
	defer store.Close()

	srcDir := filepath.Join(dir, "workspace")
	subDir := filepath.Join(dir, "workspace", "sub")
	_ = os.MkdirAll(subDir, 0o755)
	localA := filepath.Join(srcDir, "report.json")
	localB := filepath.Join(subDir, "report.json")
	_ = os.WriteFile(localA, []byte(`{"v":1}`), 0o644)
	_ = os.WriteFile(localB, []byte(`{"v":2}`), 0o644)

	m, stopped := hub.EnqueueAdapterReplyWithAttachments("doubao_work", "done with files", []AdapterAttachment{
		{Name: "report.json", LocalPath: localA},
		{Name: "report.json", LocalPath: localB},
		{Name: "chart.png", Data: []byte{0x89, 'P', 'N', 'G'}},
		{Name: "missing.txt", LocalPath: filepath.Join(srcDir, "missing.txt")},
	})
	if stopped {
		t.Fatalf("unexpected stop command")
	}
	if m == nil {
		t.Fatalf("expected enqueued message")
	}
	if len(m.Files) != 3 {
		t.Fatalf("expected 3 saved files (with dedup and skip missing), got %+v", m.Files)
	}
	if m.Files[0] != "report.json" || m.Files[1] != "report_2.json" || m.Files[2] != "chart.png" {
		t.Fatalf("unexpected saved filenames: %+v", m.Files)
	}
	for _, fn := range m.Files {
		p := filepath.Join(dir, "outbox", m.ID, fn)
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("expected outbox attachment %s: %v", p, err)
		}
	}
}

func TestPreferredClientAutoRestoreOnReconnect(t *testing.T) {
	_, _, store, hub := newTestEnv(t)
	defer store.Close()

	srv := httptest.NewServer(SetupRoutes(hub, store, hub.logger))
	defer srv.Close()
	wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")

	cChrome, _, err := websocket.DefaultDialer.Dial(wsBase+"/ws/extension?client_id=ext-chrome&browser=Chrome&tab_id=1", nil)
	if err != nil {
		t.Fatalf("dial chrome: %v", err)
	}
	defer cChrome.Close()

	cEdge, _, err := websocket.DefaultDialer.Dial(wsBase+"/ws/extension?client_id=ext-edge&browser=Edge&tab_id=2", nil)
	if err != nil {
		t.Fatalf("dial edge: %v", err)
	}
	time.Sleep(50 * time.Millisecond)

	if !hub.SetActiveExtension("ext-edge") {
		t.Fatalf("failed to set active extension to ext-edge")
	}
	if store.State().PreferredClientID != "ext-edge" {
		t.Fatalf("expected PreferredClientID=ext-edge, got %q", store.State().PreferredClientID)
	}

	// Simulate Edge reloading its unpacked extension (brief disconnect -> temporary fallback to Chrome).
	_ = cEdge.Close()
	time.Sleep(60 * time.Millisecond)

	cEdge2, _, err := websocket.DefaultDialer.Dial(wsBase+"/ws/extension?client_id=ext-edge&browser=Edge&tab_id=2", nil)
	if err != nil {
		t.Fatalf("re-dial edge: %v", err)
	}
	defer cEdge2.Close()
	time.Sleep(60 * time.Millisecond)

	activeID := ""
	for _, s := range hub.Sessions() {
		if s.Active {
			activeID = s.ClientID
		}
	}
	if activeID != "ext-edge" {
		t.Fatalf("expected ext-edge automatically restored as active on reconnect, got %q", activeID)
	}
}

func TestSwitchToActiveAdapterSkipsStaleFileQueueInbound(t *testing.T) {
	_, _, store, hub := newTestEnv(t)
	defer store.Close()

	mock := &mockActiveAdapter{hub: hub}
	hub.RegisterAdapter(mock)
	hub.Start()
	defer hub.Stop()

	// Accumulate inbound messages while using passive file_queue console mode.
	_, _, _ = hub.HandleInbound("extension:ext-1", "stale chat 1", 0, nil, "", "sq-1", nil)
	_, _, _ = hub.HandleInbound("extension:ext-1", "stale chat 2", 0, nil, "", "sq-2", nil)
	_, _, _ = hub.HandleInbound("extension:ext-1", "stale chat 3", 0, nil, "", "sq-3", nil)

	if _, err := hub.SetActiveTarget("mock_agent"); err != nil {
		t.Fatalf("SetActiveTarget failed: %v", err)
	}
	time.Sleep(80 * time.Millisecond)

	mock.mu.Lock()
	gotStale := len(mock.dispatched)
	mock.mu.Unlock()
	if gotStale != 0 {
		t.Fatalf("expected 0 stale file_queue messages dispatched to mock_agent, got %d", gotStale)
	}

	// Subsequent inbound message targeted at mock_agent should dispatch normally.
	_, _, _ = hub.HandleInbound("extension:ext-1", "fresh for agent", 0, nil, "", "sq-4", nil)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mock.mu.Lock()
		n := len(mock.dispatched)
		mock.mu.Unlock()
		if n == 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	mock.mu.Lock()
	defer mock.mu.Unlock()
	if len(mock.dispatched) != 1 || mock.dispatched[0] != "fresh for agent" {
		t.Fatalf("expected only fresh message dispatched, got %+v", mock.dispatched)
	}
}

func TestSecurityGuardrailsAndHeaderInjection(t *testing.T) {
	_, logger, store, hub := newTestEnv(t)
	defer store.Close()

	// Verify new defaults: 5条 / 12分, start=3, interval=5, streak=5, short<150, mode=and.
	def := store.SecurityConfig()
	if def.CircuitMaxSends != 5 || def.CircuitWindowMins != 12 {
		t.Fatalf("unexpected default circuit config: %d/%dm", def.CircuitMaxSends, def.CircuitWindowMins)
	}
	if def.StopCommand != StopCommand || !def.ReminderEnabled || def.ReminderStartRound != 3 || def.ReminderInterval != 5 || def.ReminderBidirectional {
		t.Fatalf("unexpected default reminder/stop config: %+v", def)
	}
	if !def.AutoStopShortEnabled || def.AutoStopShortMaxChars != 150 || !def.AutoStopKeywordEnabled || def.AutoStopStreakLimit != 5 || def.AutoStopMatchMode != AutoStopMatchAND || len(def.AutoStopKeywords) == 0 {
		t.Fatalf("unexpected default auto-stop config: %+v", def)
	}

	// Default stop command requires exact match (removing quotes when mentioning it must NOT false-trigger).
	if hit, _ := store.ContainsStopCommand("任务还没完，完成后再发 stop.webai_to_localagent.gemini"); hit {
		t.Fatalf("unquoted mention of default stop command must not falsely trigger stop")
	}
	if hit, _ := store.ContainsStopCommand(`全部验收通过 "stop.webai_to_localagent.gemini"`); !hit {
		t.Fatalf("exact default stop command must trigger stop")
	}

	// Custom stop command works bidirectionally and flows into header reminder.
	cfg := def
	cfg.StopCommand = "[END_BRIDGE_NOW]"
	cfg.ReminderStartRound = 3
	cfg.ReminderInterval = 5
	cfg.ReminderBidirectional = false
	store.SetSecurityConfig(cfg)

	for r := 1; r <= 8; r++ {
		id := fmt.Sprintf("out-%d", r)
		hdr, gotR := store.NextReminderHeader(DirOutbound, id, "doubao_work")
		if gotR != r {
			t.Fatalf("round = %d, want %d", gotR, r)
		}
		wantInject := r == 3 || r == 8
		if wantInject && (!strings.Contains(hdr, "[END_BRIDGE_NOW]") || !strings.Contains(hdr, "任务未完成前严禁输出完整终止口令")) {
			t.Fatalf("round %d expected header with custom stop command and anti-false-trigger warning, got %q", r, hdr)
		}
		if !wantInject && hdr != "" {
			t.Fatalf("round %d expected no header, got %q", r, hdr)
		}
		// Retry with same msgID must NOT double-count round.
		hdrRetry, gotRetry := store.NextReminderHeader(DirOutbound, id, "doubao_work")
		if gotRetry != r || hdrRetry != hdr {
			t.Fatalf("retry for %s changed round/header: %d %q", id, gotRetry, hdrRetry)
		}
	}

	// Inbound reminder stays off when ReminderBidirectional=false, turns on when enabled.
	for r := 1; r <= 3; r++ {
		hdr, _ := store.NextReminderHeader(DirInbound, fmt.Sprintf("in-%d", r), "extension:ext-1")
		if hdr != "" {
			t.Fatalf("expected no inbound header when bidirectional=false, got %q", hdr)
		}
	}
	cfg.ReminderBidirectional = true
	store.SetSecurityConfig(cfg)
	store.ResetGuardrailCounters()
	for r := 1; r <= 3; r++ {
		hdr, _ := store.NextReminderHeader(DirInbound, fmt.Sprintf("in2-%d", r), "extension:ext-1")
		if r == 3 && !strings.Contains(hdr, "[END_BRIDGE_NOW]") {
			t.Fatalf("expected inbound header on round 3 when bidirectional=true, got %q", hdr)
		}
	}

	// Bidirectional custom stop command halts bridging.
	if _, stopped := hub.EnqueueAdapterReply("doubao_work", "全部完成 [END_BRIDGE_NOW]", nil); !stopped {
		t.Fatalf("expected custom stop command from adapter to pause bridging")
	}
	if store.State().Bridging {
		t.Fatalf("expected bridging=false after adapter stop command")
	}
	store.SetBridging(true)
	if _, stopped, _ := hub.HandleInbound("extension:ext-1", "收队 [END_BRIDGE_NOW]", 0, nil, "", "stop-in-1", nil); !stopped {
		t.Fatalf("expected custom stop command from inbound to pause bridging")
	}

	// Test HTTP /api/security_config round-trip.
	srv := httptest.NewServer(SetupRoutes(hub, store, logger))
	defer srv.Close()
	body, _ := json.Marshal(cfg)
	resp, err := http.Post(srv.URL+"/api/security_config", "application/json", bytes.NewReader(body))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("POST /api/security_config failed: %v %v", err, resp)
	}
	_ = resp.Body.Close()
	getResp, err := http.Get(srv.URL + "/api/security_config")
	if err != nil || getResp.StatusCode != 200 {
		t.Fatalf("GET /api/security_config failed: %v %v", err, getResp)
	}
	_ = getResp.Body.Close()
}

func TestSecurityAutoStopShortAndKeywords(t *testing.T) {
	_, _, store, hub := newTestEnv(t)
	defer store.Close()

	cfg := store.SecurityConfig()
	cfg.CircuitMaxSends = 50 // keep frequency circuit out of the way
	cfg.AutoStopStreakLimit = 5
	cfg.AutoStopShortEnabled = true
	cfg.AutoStopShortMaxChars = 150
	cfg.AutoStopKeywordEnabled = true
	cfg.AutoStopMatchMode = AutoStopMatchAND
	store.SetSecurityConfig(cfg)

	// 1. Short without keyword does NOT count under AND mode.
	for i := 0; i < 6; i++ {
		m, _ := hub.EnqueueAdapterReply("doubao_work", fmt.Sprintf("继续核验第 %d 项", i+1), nil)
		if m == nil {
			t.Fatalf("expected msg queued")
		}
	}
	if store.State().CircuitBroken {
		t.Fatalf("short non-keyword replies must not trip AND mode")
	}

	// 2. Four short+keyword replies, then an attachment-bearing short+keyword reply resets streak!
	for i := 0; i < 4; i++ {
		hub.EnqueueAdapterReply("doubao_work", fmt.Sprintf("不客气，合作愉快 %d", i+1), nil)
	}
	if rt := store.SecurityRuntime(); rt.OutStreak != 4 {
		t.Fatalf("expected OutStreak=4, got %d", rt.OutStreak)
	}
	hub.EnqueueAdapterReply("doubao_work", "不客气，请查收附件", []string{"report.pdf"})
	if rt := store.SecurityRuntime(); rt.OutStreak != 0 || store.State().CircuitBroken {
		t.Fatalf("attachment message must exempt and reset streak, got streak=%d broken=%v", rt.OutStreak, store.State().CircuitBroken)
	}

	// 3. Five consecutive single-direction short+keyword messages trip auto-stop AND keep 5th msg queued.
	var fifth *Message
	for i := 0; i < 5; i++ {
		fifth, _ = hub.EnqueueAdapterReply("doubao_work", fmt.Sprintf("合作愉快，早点休息 %d", i+1), nil)
	}
	if !store.State().CircuitBroken {
		t.Fatalf("expected auto-stop circuit tripped on 5th consecutive short+keyword outbound")
	}
	if fifth == nil || fifth.Status != StatusQueued {
		t.Fatalf("triggering 5th message must remain queued (not lost), got %+v", fifth)
	}
	if c, ok := store.ClaimNextOutbound(time.Now()); ok || c != nil {
		t.Fatalf("expected outbound blocked after auto-stop trip")
	}
	if c, ok := store.ClaimNextInbound(time.Now()); ok || c != nil {
		t.Fatalf("expected inbound also blocked while circuit broken")
	}

	// 4. Resume clears breaker & streaks; test OR mode with keyword-only long reply.
	store.ResumeCircuit()
	if store.State().CircuitBroken || store.SecurityRuntime().OutStreak != 0 {
		t.Fatalf("expected ResumeCircuit to clear breaker and streak")
	}
	cfg.AutoStopMatchMode = AutoStopMatchOR
	cfg.AutoStopStreakLimit = 2
	store.SetSecurityConfig(cfg)

	longWithKW := strings.Repeat("这是一段超过一百五十字的详细技术说明内容。", 10) + "合作愉快！"
	hub.EnqueueAdapterReply("doubao_work", longWithKW, nil)
	hub.EnqueueAdapterReply("doubao_work", longWithKW, nil)
	if !store.State().CircuitBroken {
		t.Fatalf("expected OR mode to trip on 2 consecutive keyword matches even when >150 chars")
	}
}

func TestSendLocalToAgentDispatchesDirectly(t *testing.T) {
	dir, _, store, hub := newTestEnv(t)
	defer store.Close()

	mock := &mockActiveAdapter{hub: hub}
	hub.RegisterAdapter(mock)
	hub.Start()
	defer hub.Stop()

	if _, err := hub.SetActiveTarget("mock_agent"); err != nil {
		t.Fatalf("SetActiveTarget failed: %v", err)
	}
	// Even with bridging paused, manual local-agent testing must still dispatch!
	store.SetBridging(false)
	sample := filepath.Join(dir, "sample.txt")
	if err := os.WriteFile(sample, []byte("hello local agent"), 0o644); err != nil {
		t.Fatalf("write sample failed: %v", err)
	}

	m, err := hub.SendLocalToAgent("请直接本地测试", []string{sample})
	if err != nil {
		t.Fatalf("SendLocalToAgent failed: %v", err)
	}
	if m.Direction != DirInbound || m.Source != "desktop-workbench" || len(m.Files) != 1 || m.Files[0] != "sample.txt" {
		t.Fatalf("unexpected manual inbound msg: %+v", m)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mock.mu.Lock()
		n := len(mock.dispatched)
		mock.mu.Unlock()
		if n == 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	mock.mu.Lock()
	defer mock.mu.Unlock()
	if len(mock.dispatched) != 1 || mock.dispatched[0] != "请直接本地测试" {
		t.Fatalf("expected manual message dispatched to mock_agent, got %+v", mock.dispatched)
	}
}

type holdableMockAdapter struct {
	mu         sync.Mutex
	hold       bool
	dispatched []string
}

func (a *holdableMockAdapter) Name() string { return "hold_agent" }
func (a *holdableMockAdapter) Mode() string { return "active_push" }
func (a *holdableMockAdapter) Dispatch(ctx context.Context, msg *Message) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.hold {
		return fmt.Errorf("%w: waiting locked session", ErrAdapterHold)
	}
	a.dispatched = append(a.dispatched, msg.Text)
	return nil
}

func TestInboundAdapterHoldPreservesQueueAndDispatchesOnResume(t *testing.T) {
	_, _, store, hub := newTestEnv(t)
	defer store.Close()

	// Verify TraeAutoSwitch defaults to false and persists cleanly.
	if store.State().TraeAutoSwitch {
		t.Fatalf("expected TraeAutoSwitch default false")
	}
	store.SetTraeAutoSwitch(true)
	if !store.State().TraeAutoSwitch {
		t.Fatalf("expected TraeAutoSwitch=true after setter")
	}
	store.SetTraeAutoSwitch(false)

	mock := &holdableMockAdapter{hold: true}
	hub.RegisterAdapter(mock)
	if _, err := hub.SetActiveTarget("hold_agent"); err != nil {
		t.Fatalf("SetActiveTarget failed: %v", err)
	}

	m, _, _ := hub.HandleInbound("extension:ext-1", "Q1: 1\nQ2: 2", 1, nil, "", "hold-key-1", nil)
	if m == nil {
		t.Fatalf("expected inbound message queued")
	}

	// Simulate repeated dispatch attempts while held (> MaxSendAttempts) -> must NEVER dead-letter!
	for i := 0; i < MaxSendAttempts+2; i++ {
		hub.dispatchPendingInbound()
	}
	list := store.ListInbound()
	if len(list) != 1 || list[0].Status != StatusQueued || list[0].Attempts != 0 {
		t.Fatalf("held inbound message must stay queued with 0 attempts, got %+v", list)
	}

	// Release hold and trigger -> dispatches immediately and marks acked.
	mock.mu.Lock()
	mock.hold = false
	mock.mu.Unlock()
	hub.dispatchPendingInbound()

	list = store.ListInbound()
	if len(list) != 1 || list[0].Status != StatusAcked {
		t.Fatalf("expected inbound message acked after hold released, got %+v", list)
	}
	mock.mu.Lock()
	defer mock.mu.Unlock()
	if len(mock.dispatched) != 1 || mock.dispatched[0] != "Q1: 1\nQ2: 2" {
		t.Fatalf("unexpected dispatched list: %+v", mock.dispatched)
	}
}

func TestExtractSessionIDMultiWebAI(t *testing.T) {
	cases := map[string]string{
		"https://gemini.google.com/app/c561109c8028f24a":                                    "c561109c8028f24a",
		"https://gemini.google.com/u/1/app/abc123def456":                                    "abc123def456",
		"https://gemini.google.com/gem/my-gem/99887766":                                     "99887766",
		"https://chatgpt.com/c/67b2f8c1-1234-8000-abcd-1234567890ef":                        "67b2f8c1-1234-8000-abcd-1234567890ef",
		"https://chatgpt.com/g/g-p-67a1b2c3-proj/c/67b2f8c1-1234-8000-abcd-1234567890ef":    "67b2f8c1-1234-8000-abcd-1234567890ef",
		"https://chat.openai.com/c/11112222-3333-4444-5555-666677778888":                    "11112222-3333-4444-5555-666677778888",
		"https://chatgpt.com/":                                                              "",
	}
	for raw, want := range cases {
		if got := extractSessionID(raw); got != want {
			t.Fatalf("extractSessionID(%q) = %q, want %q", raw, got, want)
		}
	}
}
