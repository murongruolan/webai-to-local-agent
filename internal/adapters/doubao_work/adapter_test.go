package doubao_work

import "testing"

func TestExtractSessionID(t *testing.T) {
	cases := map[string]string{
		"doubaowork://doubaowork-chat/chat/38456630283655682": "38456630283655682",
		"chrome://doubaowork-chat/chat/38456630283655682?a=1": "38456630283655682",
		"chrome://doubaowork-chat/chat":                       "new",
		"doubaowork://doubaowork-chat/chat/":                  "new",
		"doubaowork://doubaowork-chat/chat/workbench":         "",
		"doubaowork://doubaowork-chat/chat/skills":            "",
	}
	for u, want := range cases {
		if got := ExtractSessionID(u); got != want {
			t.Fatalf("ExtractSessionID(%q) = %q, want %q", u, got, want)
		}
	}
}

func TestBackgroundHandoffPreservesAwaitingReply(t *testing.T) {
	const lockedID = "38456630283655682"
	a := NewAdapter(nil, "", nil, "")
	a.currentTargetID = "fg-1"
	a.pageURL = "doubaowork://doubaowork-chat/chat/" + lockedID
	a.hasBaseline = true
	a.baselineHref = a.pageURL
	a.baselineRecvCount = 12
	a.baselineLastText = "old reply before dispatch"
	a.awaitingReply = true

	// 1. User switches visible foreground tab to another conversation while reply is in flight.
	dec := a.reconcileDOMStateLocked(doubaoDOMState{
		Href:        "doubaowork://doubaowork-chat/chat/38454775094916866",
		RecvCount:   3,
		LastText:    "other chat message",
		LastHasCopy: true,
	}, lockedID)
	if !dec.switchToBG {
		t.Fatalf("expected switchToBG=true when foreground navigated away")
	}
	if !a.awaitingReply {
		t.Fatalf("awaitingReply must remain true across background handoff")
	}
	if a.baselineLastText != "old reply before dispatch" || a.baselineRecvCount != 12 {
		t.Fatalf("baseline was clobbered by other chat: count=%d text=%q", a.baselineRecvCount, a.baselineLastText)
	}

	// 2. Adapter attaches to background tab (notice chrome:// scheme instead of doubaowork://).
	a.currentTargetID = "bg-2"
	a.managedTargetID = "bg-2"
	a.pageURL = "chrome://doubaowork-chat/chat/" + lockedID

	// 2a. Background tab initially mounts before history renders (RecvCount=0): must NOT forward.
	dec = a.reconcileDOMStateLocked(doubaoDOMState{
		Href:        a.pageURL,
		RecvCount:   0,
		LastText:    "",
		LastHasCopy: false,
	}, lockedID)
	if dec.replyToForward != "" || !a.awaitingReply {
		t.Fatalf("empty background mount should keep awaitingReply without forwarding")
	}

	// 2b. Background tab loads old history before new reply renders (same LastText): must NOT falsely re-forward old reply.
	dec = a.reconcileDOMStateLocked(doubaoDOMState{
		Href:        a.pageURL,
		RecvCount:   10,
		LastText:    "old reply before dispatch",
		LastHasCopy: true,
	}, lockedID)
	if dec.replyToForward != "" || !a.awaitingReply {
		t.Fatalf("old history load must not falsely forward baseline reply")
	}

	// 2c. New reply finishes in background tab (even with smaller paginated RecvCount=11): 2 stable ticks forward it.
	newReply := "PDF 验收全绿通过，SHA256 一致！"
	dec1 := a.reconcileDOMStateLocked(doubaoDOMState{
		Href:        a.pageURL,
		RecvCount:   11,
		LastText:    newReply,
		LastHasCopy: true,
	}, lockedID)
	if dec1.replyToForward != "" {
		t.Fatalf("first stable tick should wait for second tick")
	}
	dec2 := a.reconcileDOMStateLocked(doubaoDOMState{
		Href:        a.pageURL,
		RecvCount:   11,
		LastText:    newReply,
		LastHasCopy: true,
	}, lockedID)
	if dec2.replyToForward != newReply {
		t.Fatalf("second stable tick replyToForward = %q, want %q", dec2.replyToForward, newReply)
	}
	if a.awaitingReply {
		t.Fatalf("awaitingReply should clear after forwarding")
	}
}

func TestManualPromptAndColdStartSafety(t *testing.T) {
	const lockedID = "38456630283655682"
	a := NewAdapter(nil, "", nil, "")
	a.currentTargetID = "fg-1"

	// 1. Cold start on existing chat before DOM history loads (RecvCount=0): must NOT snapshot empty baseline.
	dec := a.reconcileDOMStateLocked(doubaoDOMState{
		Href:      "doubaowork://doubaowork-chat/chat/" + lockedID,
		SendCount: 0,
		RecvCount: 0,
	}, lockedID)
	if a.hasBaseline || dec.replyToForward != "" {
		t.Fatalf("cold start with empty DOM must wait for history before setting baseline")
	}

	// 2. History mounts: snapshot baseline, must NOT forward old history.
	dec = a.reconcileDOMStateLocked(doubaoDOMState{
		Href:        "doubaowork://doubaowork-chat/chat/" + lockedID,
		SendCount:   10,
		RecvCount:   10,
		LastText:    "historical reply",
		LastHasCopy: true,
	}, lockedID)
	if !a.hasBaseline || dec.replyToForward != "" {
		t.Fatalf("initial history mount should only set baseline, got forward=%q", dec.replyToForward)
	}

	// 3. Scrolling up loads older paginated messages (SendCount & RecvCount both rise, LastText identical): must NOT forward even across multiple ticks.
	for i := 0; i < 3; i++ {
		dec = a.reconcileDOMStateLocked(doubaoDOMState{
			Href:        "doubaowork://doubaowork-chat/chat/" + lockedID,
			SendCount:   20,
			RecvCount:   20,
			LastText:    "historical reply",
			LastHasCopy: true,
		}, lockedID)
		if dec.replyToForward != "" {
			t.Fatalf("pagination scroll tick %d should not trigger forward, got %q", i+1, dec.replyToForward)
		}
	}

	// 4. User manually prompts DoubaoWork directly (awaitingReply=false), then switches away mid-reply.
	dec = a.reconcileDOMStateLocked(doubaoDOMState{
		Href:        "doubaowork://doubaowork-chat/chat/38454775094916866",
		SendCount:   3,
		RecvCount:   3,
		LastText:    "other chat",
		LastHasCopy: true,
	}, lockedID)
	if !dec.switchToBG {
		t.Fatalf("expected switchToBG=true")
	}

	// 5. Background tab opens and Doubao finishes the manually-triggered reply -> forwards after 2 stable ticks.
	a.currentTargetID = "bg-2"
	a.managedTargetID = "bg-2"
	bgURL := "chrome://doubaowork-chat/chat/" + lockedID
	reply := "手动触发的回复也应该正常上行"
	dec1 := a.reconcileDOMStateLocked(doubaoDOMState{
		Href:        bgURL,
		SendCount:   11,
		RecvCount:   11,
		LastText:    reply,
		LastHasCopy: true,
	}, lockedID)
	if dec1.replyToForward != "" {
		t.Fatalf("first tick should wait")
	}
	dec2 := a.reconcileDOMStateLocked(doubaoDOMState{
		Href:        bgURL,
		SendCount:   11,
		RecvCount:   11,
		LastText:    reply,
		LastHasCopy: true,
	}, lockedID)
	if dec2.replyToForward != reply {
		t.Fatalf("manual prompt reply in background tab = %q, want %q", dec2.replyToForward, reply)
	}
}
