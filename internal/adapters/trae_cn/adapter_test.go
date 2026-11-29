package trae_cn

import (
	"reflect"
	"strings"
	"testing"
)

func TestIsTraeTargetURL(t *testing.T) {
	cases := map[string]bool{
		"vscode-file://vscode-app/e:/Programs/Trae%20CN/resources/app/out/vs/code/electron-browser/solo/solo-lite.html":           true,
		"vscode-file://vscode-app/e:/Programs/Trae%20CN/resources/app/out/vs/code/electron-browser/workbench/workbench.html":      true,
		"file:///E:/Programs/Trae%20CN/resources/app/out/vs/platform/iCubeFloatingChat/electron-main/media/floatingTaskStatus.html": false,
		"file:///E:/Programs/Trae%20CN/resources/app/out/vs/platform/iCubeFloatingChat/electron-main/media/floatingButton.html":   false,
		"": false,
	}
	for u, want := range cases {
		if got := IsTraeTargetURL(u); got != want {
			t.Fatalf("IsTraeTargetURL(%q) = %v, want %v", u, got, want)
		}
	}
}

func TestTraeReconcileLockedAndManualReplies(t *testing.T) {
	const sid = "6b0c1ba9eb3a590c6e7ce46b"
	a := NewAdapter(nil, "", nil, "")

	// 1. Cold start empty DOM waits for history.
	dec := a.reconcileDOMStateLocked(traeDOMState{
		SessionID:       sid,
		ActiveSessionID: sid,
		LockedMatched:   true,
		IsActiveVisible: true,
		SendCount:       0,
		RecvCount:       0,
	}, sid)
	if a.hasBaseline || dec.replyToForward != "" {
		t.Fatalf("cold start with empty DOM must wait before setting baseline")
	}

	// 2. Initial history mounts -> baseline snapshotted without forwarding.
	dec = a.reconcileDOMStateLocked(traeDOMState{
		SessionID:       sid,
		ActiveSessionID: sid,
		LockedMatched:   true,
		IsActiveVisible: true,
		SendCount:       1,
		RecvCount:       1,
		LastMsgID:       "m1",
		LastText:        "我是 DeepSeek-V4.1-Flash",
		LastHasCopy:     true,
	}, sid)
	if !a.hasBaseline || dec.replyToForward != "" {
		t.Fatalf("initial mount must only snapshot baseline, got forward=%q", dec.replyToForward)
	}

	// 3. User switches sidebar to another task while locked session stays cached (IsActiveVisible=false, LockedMatched=true).
	// Streaming reply does NOT forward early.
	dec = a.reconcileDOMStateLocked(traeDOMState{
		SessionID:       sid,
		ActiveSessionID: "other-session-id",
		LockedMatched:   true,
		IsActiveVisible: false,
		SendCount:       2,
		RecvCount:       2,
		LastMsgID:       "m2",
		LastText:        "正在分析中...",
		LastHasCopy:     false,
		IsStreaming:     true,
	}, sid)
	if dec.replyToForward != "" {
		t.Fatalf("streaming reply must not forward early")
	}

	// 4. Reply completes in cached locked session -> 2 stable ticks forward it!
	finalReply := "分析完毕，已修改 2 个文件并通过 go test。"
	dec1 := a.reconcileDOMStateLocked(traeDOMState{
		SessionID:       sid,
		ActiveSessionID: "other-session-id",
		LockedMatched:   true,
		IsActiveVisible: false,
		SendCount:       2,
		RecvCount:       2,
		LastMsgID:       "m2",
		LastText:        finalReply,
		LastHasCopy:     true,
		IsStreaming:     false,
	}, sid)
	if dec1.replyToForward != "" {
		t.Fatalf("first stable tick should wait for second tick")
	}
	dec2 := a.reconcileDOMStateLocked(traeDOMState{
		SessionID:       sid,
		ActiveSessionID: "other-session-id",
		LockedMatched:   true,
		IsActiveVisible: false,
		SendCount:       2,
		RecvCount:       2,
		LastMsgID:       "m2",
		LastText:        finalReply,
		LastHasCopy:     true,
		IsStreaming:     false,
	}, sid)
	if dec2.replyToForward != finalReply || dec2.forwardSessionID != sid {
		t.Fatalf("second stable tick = (%q, %q), want (%q, %q)", dec2.replyToForward, dec2.forwardSessionID, finalReply, sid)
	}
}

func sampleTraeQuestions() []traeQuestion {
	return []traeQuestion{
		{
			ID:    "q-0",
			Type:  "single",
			Title: "你最常在什么场景下想远程控制 Trae？",
			Options: []traeQuestionOption{
				{ID: "o1", Label: "IM 机器人中转", Description: "微信/飞书发指令"},
				{ID: "o2", Label: "本地浏览器中控", Description: "网页直接操作"},
				{ID: "o3", Label: "手机端远程", Description: "移动访问"},
				{ID: "other", Label: "其他", IsOther: true},
			},
		},
		{
			ID:    "q-1",
			Type:  "multi",
			Title: "需要支持哪些附加能力？",
			Options: []traeQuestionOption{
				{ID: "m1", Label: "截图回传"},
				{ID: "m2", Label: "附件上传"},
				{ID: "m3", Label: "权限审批"},
				{ID: "other", Label: "其他", IsOther: true},
			},
		},
	}
}

func TestFormatTraeQuestions(t *testing.T) {
	qs := sampleTraeQuestions()
	got := formatTraeQuestions(qs)
	for _, want := range []string{
		"【中转桥 问题选择器 · 本地 Trae · 共 2 题，等待回复】",
		"跳过某题写 `Q1: 跳过`",
		"Q1（单选）：你最常在什么场景下想远程控制 Trae？",
		"1. IM 机器人中转 — 微信/飞书发指令",
		"4. 其他（可填写自定义说明）",
		"Q2（多选）：需要支持哪些附加能力？",
		"Q1: 1",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("formatTraeQuestions missing %q in:\n%s", want, got)
		}
	}
	if strings.Index(got, "回复格式提示") > strings.Index(got, "Q1（单选）") {
		t.Fatalf("expected format hint before Q1, got:\n%s", got)
	}
}

func TestParseQuestionAnswers(t *testing.T) {
	qs := sampleTraeQuestions()

	cases := []struct {
		name string
		text string
		qs   []traeQuestion
		want []questionAnswer
	}{
		{
			name: "explicit multiline Q1 Q2",
			text: "好的，我的选择如下：\nQ1: 1\nQ2: 1, 2",
			qs:   qs,
			want: []questionAnswer{
				{OptionIndices: []int{1}},
				{OptionIndices: []int{1, 2}},
			},
		},
		{
			name: "markdown bold and skip plus custom",
			text: "- **Q1**：跳过\n- **Q2**：只需要日志同步即可",
			qs:   qs,
			want: []questionAnswer{
				{Skip: true},
				{CustomText: "只需要日志同步即可"},
			},
		},
		{
			name: "inline Chinese markers with other prefix",
			text: "第1题：IM 机器人中转；第2题：其他：增加语音通知",
			qs:   qs,
			want: []questionAnswer{
				{OptionIndices: []int{1}},
				{CustomText: "增加语音通知"},
			},
		},
		{
			name: "global skip",
			text: "全部跳过！",
			qs:   qs,
			want: []questionAnswer{
				{Skip: true},
				{Skip: true},
			},
		},
		{
			name: "compact numbers",
			text: "2 3",
			qs:   qs,
			want: []questionAnswer{
				{OptionIndices: []int{2}},
				{OptionIndices: []int{3}},
			},
		},
		{
			name: "explicit other index with text",
			text: "Q1: 4: 我想通过桌面桥接直接控\nQ2: 截图回传和附件上传",
			qs:   qs,
			want: []questionAnswer{
				{CustomText: "我想通过桌面桥接直接控"},
				{OptionIndices: []int{1, 2}},
			},
		},
		{
			name: "single question plain reply",
			text: "选2",
			qs:   qs[:1],
			want: []questionAnswer{
				{OptionIndices: []int{2}},
			},
		},
		{
			name: "inline enumeration comma and slash between Q markers",
			text: "Q1: 1、Q2: 2",
			qs:   qs,
			want: []questionAnswer{
				{OptionIndices: []int{1}},
				{OptionIndices: []int{2}},
			},
		},
		{
			name: "inline slash between Q markers and Chinese colon",
			text: "Q1：1 / Q2：1,2",
			qs:   qs,
			want: []questionAnswer{
				{OptionIndices: []int{1}},
				{OptionIndices: []int{1, 2}},
			},
		},
		{
			name: "compact slash numbers",
			text: "1 / 2",
			qs:   qs,
			want: []questionAnswer{
				{OptionIndices: []int{1}},
				{OptionIndices: []int{2}},
			},
		},
		{
			name: "custom text with slashes and enumeration commas stays intact",
			text: "Q1: 用微信/飞书，或者A、B方案；都可以\nQ2: 2",
			qs:   qs,
			want: []questionAnswer{
				{CustomText: "用微信/飞书，或者A、B方案；都可以"},
				{OptionIndices: []int{2}},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseQuestionAnswers(tc.text, tc.qs)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("parseQuestionAnswers(%q) =\n%#v\nwant:\n%#v", tc.text, got, tc.want)
			}
		})
	}
}

func TestResolveTraePanelAnswers(t *testing.T) {
	skipAll, _ := resolveTraePanelAnswers([]questionAnswer{{Skip: true}, {Skip: true}})
	if !skipAll {
		t.Fatalf("expected skipAll=true when all questions are skipped")
	}

	skipAll, resolved := resolveTraePanelAnswers([]questionAnswer{
		{OptionIndices: []int{1}},
		{Skip: true},
		{OptionIndices: []int{2}},
	})
	if skipAll {
		t.Fatalf("expected skipAll=false when some questions have answers")
	}
	want := []questionAnswer{
		{OptionIndices: []int{1}},
		{CustomText: traeSingleSkipCustomText},
		{OptionIndices: []int{2}},
	}
	if !reflect.DeepEqual(resolved, want) {
		t.Fatalf("resolved =\n%#v\nwant:\n%#v", resolved, want)
	}
}

func TestTraeReconcileQuestionPanelForwardAndFollowUp(t *testing.T) {
	const sid = "6b0c1ba9eb3a590c6e7ce46b"
	a := NewAdapter(nil, "", nil, "")
	qs := sampleTraeQuestions()

	// 1. Initial baseline mount.
	a.reconcileDOMStateLocked(traeDOMState{
		SessionID:       sid,
		ActiveSessionID: sid,
		LockedMatched:   true,
		IsActiveVisible: true,
		SendCount:       1,
		RecvCount:       1,
		LastMsgID:       "m1",
		LastText:        "你好",
		LastHasCopy:     true,
	}, sid)

	// 2. Trae asks 2 questions via AskUserQuestion (no copy button, HasQuestionPanel=true).
	qState := traeDOMState{
		SessionID:        sid,
		ActiveSessionID:  sid,
		LockedMatched:    true,
		IsActiveVisible:  true,
		SendCount:        2,
		RecvCount:        2,
		LastMsgID:        "m2",
		LastText:         "请先确认两个问题：",
		LastHasCopy:      false,
		HasQuestionPanel: true,
		Questions:        qs,
	}
	dec1 := a.reconcileDOMStateLocked(qState, sid)
	if dec1.replyToForward != "" {
		t.Fatalf("first tick of question panel should wait for stability")
	}
	dec2 := a.reconcileDOMStateLocked(qState, sid)
	if !strings.Contains(dec2.replyToForward, "请先确认两个问题：") || !strings.Contains(dec2.replyToForward, "Q2（多选）") {
		t.Fatalf("expected packaged question panel reply, got %q", dec2.replyToForward)
	}

	// 3. No duplicate forward on subsequent idle ticks while panel remains open.
	dec3 := a.reconcileDOMStateLocked(qState, sid)
	if dec3.replyToForward != "" {
		t.Fatalf("must not duplicate question panel forward, got %q", dec3.replyToForward)
	}

	// 4. After answering, panel disappears and Trae finishes replying in the same LastMsgID.
	doneState := traeDOMState{
		SessionID:        sid,
		ActiveSessionID:  sid,
		LockedMatched:    true,
		IsActiveVisible:  true,
		SendCount:        2,
		RecvCount:        2,
		LastMsgID:        "m2",
		LastText:         "收到你的选择，开始为你生成方案！",
		LastHasCopy:      true,
		HasQuestionPanel: false,
	}
	_ = a.reconcileDOMStateLocked(doneState, sid)
	decDone := a.reconcileDOMStateLocked(doneState, sid)
	if decDone.replyToForward != "收到你的选择，开始为你生成方案！" {
		t.Fatalf("expected follow-up reply after answering panel, got %q", decDone.replyToForward)
	}
}

func TestTraeBackgroundQuestionForwardAndSwitchBackTrigger(t *testing.T) {
	const sid = "6b0c1ba9eb3a590c6e7ce46b"
	a := NewAdapter(nil, "", nil, "")
	qs := sampleTraeQuestions()

	// 1. Baseline while visible.
	a.reconcileDOMStateLocked(traeDOMState{
		SessionID:       sid,
		ActiveSessionID: sid,
		LockedMatched:   true,
		IsActiveVisible: true,
		SendCount:       1,
		RecvCount:       1,
		LastMsgID:       "m1",
		LastText:        "你好",
		LastHasCopy:     true,
	}, sid)

	// 2. User switches away to another session (IsActiveVisible=false); locked session pops AskUserQuestion in background.
	bgQ := traeDOMState{
		SessionID:        sid,
		ActiveSessionID:  "other-task-id",
		LockedMatched:    true,
		IsActiveVisible:  false,
		SendCount:        2,
		RecvCount:        2,
		LastMsgID:        "m2",
		LastText:         "后台先确认一下方向：",
		LastHasCopy:      false,
		HasQuestionPanel: true,
		Questions:        qs,
	}
	dec1 := a.reconcileDOMStateLocked(bgQ, sid)
	if !dec1.stateChanged || dec1.lockedBecameVisible {
		t.Fatalf("switching away should mark stateChanged=true, lockedBecameVisible=false, got %+v", dec1)
	}
	dec2 := a.reconcileDOMStateLocked(bgQ, sid)
	if !strings.Contains(dec2.replyToForward, "后台先确认一下方向：") || !strings.Contains(dec2.replyToForward, "【中转桥 问题选择器 · 本地 Trae · 共 2 题，等待回复】") {
		t.Fatalf("background AskUserQuestion must forward immediately without switching window, got %q", dec2.replyToForward)
	}

	// 3. User switches back to locked session -> lockedBecameVisible=true triggers held inbound dispatch!
	bgQ.ActiveSessionID = sid
	bgQ.IsActiveVisible = true
	decBack := a.reconcileDOMStateLocked(bgQ, sid)
	if !decBack.lockedBecameVisible || !decBack.stateChanged {
		t.Fatalf("expected lockedBecameVisible=true when switching back to locked session, got %+v", decBack)
	}
}

func TestParseQuestionAnswersMultiSelectOrderPreserved(t *testing.T) {
	qs := []traeQuestion{
		{
			ID:    "q1",
			Type:  "multiple_choice",
			Title: "Color",
			Options: []traeQuestionOption{
				{ID: "1", Label: "Red"},
				{ID: "2", Label: "Green"},
				{ID: "3", Label: "Blue"},
				{ID: "4", Label: "Yellow"},
				{ID: "5", Label: "其他", IsOther: true},
			},
		},
	}
	got := parseQuestionAnswers("Q1: 3,1", qs)
	want := []questionAnswer{{OptionIndices: []int{3, 1}}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
}
