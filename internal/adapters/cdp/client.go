package cdp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

// CDPTarget describes a debuggable page/worker exposed by /json on a Chromium/Electron CDP port.
type CDPTarget struct {
	ID                   string `json:"id"`
	Type                 string `json:"type"`
	Title                string `json:"title"`
	URL                  string `json:"url"`
	WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
}

// DiscoverCDPTargets fetches target metadata from a Chromium/Electron remote-debugging HTTP endpoint.
func DiscoverCDPTargets(ctx context.Context, baseURL string) ([]CDPTarget, error) {
	u := strings.TrimRight(strings.TrimSpace(baseURL), "/") + "/json"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("cdp /json status %d", resp.StatusCode)
	}
	var targets []CDPTarget
	if err := json.NewDecoder(resp.Body).Decode(&targets); err != nil {
		return nil, err
	}
	return targets, nil
}

// FindCDPTarget returns the first target matching the predicate.
func FindCDPTarget(ctx context.Context, baseURL string, match func(CDPTarget) bool) (*CDPTarget, error) {
	targets, err := DiscoverCDPTargets(ctx, baseURL)
	if err != nil {
		return nil, err
	}
	for i := range targets {
		if match(targets[i]) && targets[i].WebSocketDebuggerURL != "" {
			return &targets[i], nil
		}
	}
	return nil, fmt.Errorf("matching CDP target not found at %s", baseURL)
}

// DiscoverBrowserWS fetches the browser-level WebSocket debugger URL from /json/version.
func DiscoverBrowserWS(ctx context.Context, baseURL string) (string, error) {
	u := strings.TrimRight(strings.TrimSpace(baseURL), "/") + "/json/version"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("cdp /json/version status %d", resp.StatusCode)
	}
	var meta struct {
		WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&meta); err != nil {
		return "", err
	}
	if meta.WebSocketDebuggerURL == "" {
		return "", errors.New("empty webSocketDebuggerUrl in /json/version")
	}
	return meta.WebSocketDebuggerURL, nil
}

// CreateBackgroundTarget spawns a hidden background page target inside the running Chromium/Electron instance.
func CreateBackgroundTarget(ctx context.Context, baseURL, targetURL string) (string, error) {
	bws, err := DiscoverBrowserWS(ctx, baseURL)
	if err != nil {
		return "", err
	}
	sess, err := DialCDP(ctx, bws)
	if err != nil {
		return "", err
	}
	defer sess.Close()
	raw, err := sess.Call(ctx, "Target.createTarget", map[string]any{
		"url":        targetURL,
		"background": true,
	})
	if err != nil {
		return "", err
	}
	var res struct {
		TargetID string `json:"targetId"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return "", err
	}
	if res.TargetID == "" {
		return "", errors.New("Target.createTarget returned empty targetId")
	}
	return res.TargetID, nil
}

// CloseTarget closes a CDP page target by ID.
func CloseTarget(ctx context.Context, baseURL, targetID string) error {
	if strings.TrimSpace(targetID) == "" {
		return nil
	}
	bws, err := DiscoverBrowserWS(ctx, baseURL)
	if err != nil {
		return err
	}
	sess, err := DialCDP(ctx, bws)
	if err != nil {
		return err
	}
	defer sess.Close()
	_, err = sess.Call(ctx, "Target.closeTarget", map[string]any{
		"targetId": targetID,
	})
	return err
}

type cdpRequest struct {
	ID     int64  `json:"id"`
	Method string `json:"method"`
	Params any    `json:"params,omitempty"`
}

type cdpResponse struct {
	ID     int64           `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// CDPSession manages a multiplexed WebSocket session to one Chrome DevTools Protocol target.
type CDPSession struct {
	wsURL   string
	conn    *websocket.Conn
	writeMu sync.Mutex
	pendMu  sync.Mutex
	pending map[int64]chan cdpResponse
	nextID  atomic.Int64
	closed  chan struct{}
	once    sync.Once
}

// DialCDP opens a CDP WebSocket session.
func DialCDP(ctx context.Context, wsURL string) (*CDPSession, error) {
	dialer := websocket.Dialer{HandshakeTimeout: 4 * time.Second}
	conn, _, err := dialer.DialContext(ctx, wsURL, nil)
	if err != nil {
		return nil, err
	}
	s := &CDPSession{
		wsURL:   wsURL,
		conn:    conn,
		pending: make(map[int64]chan cdpResponse),
		closed:  make(chan struct{}),
	}
	go s.readLoop()
	return s, nil
}

func (s *CDPSession) Close() {
	s.once.Do(func() {
		close(s.closed)
		_ = s.conn.Close()
		s.pendMu.Lock()
		for id, ch := range s.pending {
			close(ch)
			delete(s.pending, id)
		}
		s.pendMu.Unlock()
	})
}

func (s *CDPSession) IsClosed() bool {
	select {
	case <-s.closed:
		return true
	default:
		return false
	}
}

func (s *CDPSession) readLoop() {
	defer s.Close()
	for {
		_, raw, err := s.conn.ReadMessage()
		if err != nil {
			return
		}
		var resp cdpResponse
		if err := json.Unmarshal(raw, &resp); err != nil || resp.ID == 0 {
			continue
		}
		s.pendMu.Lock()
		ch, ok := s.pending[resp.ID]
		if ok {
			delete(s.pending, resp.ID)
		}
		s.pendMu.Unlock()
		if ok {
			ch <- resp
		}
	}
}

// Call executes a CDP method and awaits its correlated response.
func (s *CDPSession) Call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if s.IsClosed() {
		return nil, errors.New("cdp session closed")
	}
	id := s.nextID.Add(1)
	ch := make(chan cdpResponse, 1)

	s.pendMu.Lock()
	if s.IsClosed() {
		s.pendMu.Unlock()
		return nil, errors.New("cdp session closed")
	}
	s.pending[id] = ch
	s.pendMu.Unlock()

	cleanupPending := func() {
		s.pendMu.Lock()
		delete(s.pending, id)
		s.pendMu.Unlock()
	}

	s.writeMu.Lock()
	_ = s.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	err := s.conn.WriteJSON(cdpRequest{ID: id, Method: method, Params: params})
	s.writeMu.Unlock()
	if err != nil {
		cleanupPending()
		s.Close()
		return nil, err
	}

	select {
	case <-ctx.Done():
		cleanupPending()
		return nil, ctx.Err()
	case <-s.closed:
		return nil, errors.New("cdp session closed")
	case resp, ok := <-ch:
		if !ok {
			return nil, errors.New("cdp session closed")
		}
		if resp.Error != nil {
			return nil, fmt.Errorf("cdp %s error (%d): %s", method, resp.Error.Code, resp.Error.Message)
		}
		return resp.Result, nil
	}
}

// Eval runs JavaScript inside the target page and unmarshals the JSON value into out (if non-nil).
func (s *CDPSession) Eval(ctx context.Context, expression string, out any) error {
	raw, err := s.Call(ctx, "Runtime.evaluate", map[string]any{
		"expression":    expression,
		"returnByValue": true,
		"awaitPromise":  true,
	})
	if err != nil {
		return err
	}
	var envelope struct {
		Result struct {
			Type        string          `json:"type"`
			Subtype     string          `json:"subtype"`
			Description string          `json:"description"`
			Value       json.RawMessage `json:"value"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text      string `json:"text"`
			Exception *struct {
				Description string `json:"description"`
			} `json:"exception"`
		} `json:"exceptionDetails"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return err
	}
	if envelope.ExceptionDetails != nil {
		msg := envelope.ExceptionDetails.Text
		if envelope.ExceptionDetails.Exception != nil && envelope.ExceptionDetails.Exception.Description != "" {
			msg = envelope.ExceptionDetails.Exception.Description
		}
		return fmt.Errorf("js exception: %s", msg)
	}
	if out == nil {
		return nil
	}
	if len(envelope.Result.Value) == 0 || string(envelope.Result.Value) == "null" {
		return nil
	}
	return json.Unmarshal(envelope.Result.Value, out)
}

// InsertText inserts text into the currently focused editable element without firing Enter keydown.
func (s *CDPSession) InsertText(ctx context.Context, text string) error {
	_, err := s.Call(ctx, "Input.insertText", map[string]any{"text": text})
	return err
}

// SetFileInputFiles attaches local disk file paths directly onto an <input type="file"> element via CDP DOM domain.
func (s *CDPSession) SetFileInputFiles(ctx context.Context, selector string, files []string) error {
	if len(files) == 0 {
		return nil
	}
	docRaw, err := s.Call(ctx, "DOM.getDocument", map[string]any{"depth": 1})
	if err != nil {
		return fmt.Errorf("DOM.getDocument: %w", err)
	}
	var docRes struct {
		Root struct {
			NodeID int `json:"nodeId"`
		} `json:"root"`
	}
	if err := json.Unmarshal(docRaw, &docRes); err != nil || docRes.Root.NodeID == 0 {
		return fmt.Errorf("invalid DOM root node")
	}
	qRaw, err := s.Call(ctx, "DOM.querySelector", map[string]any{
		"nodeId":   docRes.Root.NodeID,
		"selector": selector,
	})
	if err != nil {
		return fmt.Errorf("DOM.querySelector(%s): %w", selector, err)
	}
	var qRes struct {
		NodeID int `json:"nodeId"`
	}
	if err := json.Unmarshal(qRaw, &qRes); err != nil || qRes.NodeID == 0 {
		return fmt.Errorf("file input %q not found", selector)
	}
	_, err = s.Call(ctx, "DOM.setFileInputFiles", map[string]any{
		"nodeId": qRes.NodeID,
		"files":  files,
	})
	return err
}
