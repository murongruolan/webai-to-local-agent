package doubao_work

import (
	"reflect"
	"strings"
	"testing"
)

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

func sampleDoubaoQuestions() []doubaoQuestion {
	return []doubaoQuestion{
		{
			ID:        "question_1",
			Type:      "single_choice",
			Title:     "下行附件接收情况？",
			AllowText: true,
			Options: []doubaoQuestionOption{
				{ID: "option_1", Label: "两个都到了且哈希全对", Description: "下行判 PASS"},
				{ID: "option_2", Label: "只到了链接没到文件", Description: "记 FAIL"},
				{ID: "option_3", Label: "只到一个"},
			},
		},
		{
			ID:        "question_2",
			Type:      "multiple_choice",
			Title:     "下一轮优先测哪些桥接能力？",
			AllowText: true,
			Options: []doubaoQuestionOption{
				{ID: "option_1", Label: "图片附件"},
				{ID: "option_2", Label: "文档附件"},
				{ID: "option_3", Label: "长文本分段"},
				{ID: "option_4", Label: "并发与顺序"},
			},
		},
		{
			ID:        "question_3",
			Type:      "single_choice",
			Title:     "结果落在哪里？",
			AllowText: true,
			Options: []doubaoQuestionOption{
				{ID: "option_1", Label: "只在本会话口头报"},
				{ID: "option_2", Label: "写成 Markdown 报告"},
			},
		},
	}
}

func TestDoubaoQuestionFormatAndParse(t *testing.T) {
	qs := sampleDoubaoQuestions()
	txt := formatDoubaoQuestions(qs)
	for _, want := range []string{
		"【中转桥 问题选择器 · 豆包工作版 · 共 3 题，等待回复】",
		"Q1（单选）：下行附件接收情况？",
		"Q2（多选）：下一轮优先测哪些桥接能力？",
		"Q3（单选）：结果落在哪里？",
		"1. 两个都到了且哈希全对 — 下行判 PASS",
		"（或直接填写自定义说明）",
	} {
		if !strings.Contains(txt, want) {
			t.Fatalf("formatted questions missing %q:\n%s", want, txt)
		}
	}

	got := parseDoubaoQuestionAnswers("Q1: 1\nQ2: 4,2\nQ3: 自定义：放桌面 tmp 目录即可", qs)
	want := []doubaoQuestionAnswer{
		{OptionIndices: []int{1}},
		{OptionIndices: []int{4, 2}},
		{CustomText: "放桌面 tmp 目录即可"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("parsed =\n%#v\nwant:\n%#v", got, want)
	}

	// All skip vs partial skip
	skipAll, _ := resolveDoubaoPanelAnswers(parseDoubaoQuestionAnswers("跳过", qs))
	if !skipAll {
		t.Fatalf("expected skipAll=true for global skip")
	}
	skipAll2, resolved := resolveDoubaoPanelAnswers(parseDoubaoQuestionAnswers("Q1: 2\nQ2: 跳过\nQ3: 1", qs))
	if skipAll2 {
		t.Fatalf("expected skipAll=false when some questions answered")
	}
	wantResolved := []doubaoQuestionAnswer{
		{OptionIndices: []int{2}},
		{CustomText: doubaoSingleSkipCustomText},
		{OptionIndices: []int{1}},
	}
	if !reflect.DeepEqual(resolved, wantResolved) {
		t.Fatalf("resolved =\n%#v\nwant:\n%#v", resolved, wantResolved)
	}
}

func TestDoubaoReconcileQuestionPanelAndFollowUp(t *testing.T) {
	const sid = "38456630283655682"
	url := "doubaowork://doubaowork-chat/chat/" + sid
	a := NewAdapter(nil, "", nil, "")
	a.currentTargetID = "fg-1"
	qs := sampleDoubaoQuestions()

	// 1. Initial baseline
	a.reconcileDOMStateLocked(doubaoDOMState{
		Href:        url,
		SendCount:   1,
		RecvCount:   1,
		LastText:    "收到，开始出题",
		LastHasCopy: true,
		LastHasBar:  true,
	}, sid)

	// 2. Doubao pops 3-question panel (LastHasCopy=false, LastText="")
	qState := doubaoDOMState{
		Href:             url,
		SendCount:        2,
		RecvCount:        2,
		LastText:         "",
		LastHasCopy:      false,
		LastHasBar:       true,
		HasQuestionPanel: true,
		QuestionID:       "clarify-001",
		Questions:        qs,
	}
	dec1 := a.reconcileDOMStateLocked(qState, sid)
	if dec1.replyToForward != "" {
		t.Fatalf("first tick should wait for stability")
	}
	dec2 := a.reconcileDOMStateLocked(qState, sid)
	if !strings.Contains(dec2.replyToForward, "【中转桥 问题选择器 · 豆包工作版 · 共 3 题，等待回复】") || !strings.Contains(dec2.replyToForward, "Q2（多选）") {
		t.Fatalf("expected packaged question panel, got %q", dec2.replyToForward)
	}

	// 3. No duplicate forward while panel stays open
	dec3 := a.reconcileDOMStateLocked(qState, sid)
	if dec3.replyToForward != "" {
		t.Fatalf("must not duplicate forward while question panel open, got %q", dec3.replyToForward)
	}

	// 4. After answering, panel closes and Doubao finishes follow-up reply in the same RecvCount
	doneState := doubaoDOMState{
		Href:             url,
		SendCount:        2,
		RecvCount:        2,
		LastText:         "已收到你的三项确认，下面开始执行。",
		LastHasCopy:      true,
		LastHasBar:       true,
		HasQuestionPanel: false,
	}
	_ = a.reconcileDOMStateLocked(doneState, sid)
	decDone := a.reconcileDOMStateLocked(doneState, sid)
	if decDone.replyToForward != "已收到你的三项确认，下面开始执行。" {
		t.Fatalf("expected follow-up reply, got %q", decDone.replyToForward)
	}
}
