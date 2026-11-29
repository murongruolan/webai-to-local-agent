package ui

import (
	"fmt"
	"image/color"
	"strconv"
	"strings"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/widget"

	"webAi-bridge/internal/core"
)

const (
	matchLabelAND = "同时满足 (AND · 推荐)"
	matchLabelOR  = "任一满足 (OR)"
)

type securityView struct {
	ui *DesktopUI

	// Live status banner
	statusTxt    *canvas.Text
	metricsTxt   *canvas.Text
	detailTxt    *canvas.Text
	saveHintTxt  *canvas.Text
	resumeBtn    *widget.Button
	saveBtn      *widget.Button

	// Circuit breaker & stop command
	circuitCheck *widget.Check
	winMinsEntry *widget.Entry
	maxSendEntry *widget.Entry
	stopCmdEntry *widget.Entry

	// Dynamic header reminder
	remCheck      *widget.Check
	remStartEntry *widget.Entry
	remEveryEntry *widget.Entry
	remBiCheck    *widget.Check
	remPreviewLbl *widget.Label

	// Auto-stop (short reply + keywords)
	streakEntry  *widget.Entry
	matchSelect  *widget.Select
	shortCheck   *widget.Check
	shortEntry   *widget.Entry
	kwCheck      *widget.Check
	kwAddEntry   *widget.Entry
	kwCountLbl   *canvas.Text
	kwChipsBox   *fyne.Container
	draftKWs     []string

	syncing bool
	dirty   bool
}

func sizedEntry(entry *widget.Entry, w float32) fyne.CanvasObject {
	spacer := canvas.NewRectangle(color.Transparent)
	spacer.SetMinSize(fyne.NewSize(w, 34))
	return container.NewStack(spacer, entry)
}

func vGap(h float32) fyne.CanvasObject {
	r := canvas.NewRectangle(color.Transparent)
	r.SetMinSize(fyne.NewSize(0, h))
	return r
}

func badgeText(text string, c color.Color) fyne.CanvasObject {
	lbl := coloredText(text, c, 11, true)
	bg := canvas.NewRectangle(color.NRGBA{R: 18, G: 24, B: 36, A: 255})
	bg.CornerRadius = 5
	bg.StrokeColor = c
	bg.StrokeWidth = 1
	return container.NewStack(bg, container.NewPadded(lbl))
}

func newSecurityView(ui *DesktopUI) fyne.CanvasObject {
	v := &securityView{ui: ui}
	ui.security = v

	// ---------- Top Status & Action Banner ----------
	v.statusTxt = coloredText("● 安全防护运行中", colGreen, 13.5, true)
	v.metricsTxt = coloredText("自动接力: 上行 0 轮 · 下行 0 轮   |   自动终止计数: 上行 0/5 · 下行 0/5", colText2, 11.5, false)
	v.detailTxt = coloredText("", colAmber, 11.5, false)
	v.saveHintTxt = coloredText("", colGreen, 11.5, true)

	resetBtn := widget.NewButton("重置计数", func() {
		ui.store.ResetGuardrailCounters()
		ui.logger.Logf("guardrail counters reset (desktop)")
		v.flashHint("计数已清零", colGreen)
		v.refreshLive(ui.store.State())
	})

	v.resumeBtn = widget.NewButton("解除熔断", func() {
		ui.store.ResumeCircuit()
		ui.logger.Logf("circuit breaker resumed (desktop security)")
		ui.hub.BroadcastState()
		ui.hub.BroadcastQueueUpdate()
		ui.hub.TriggerOutbound()
		ui.hub.TriggerInbound()
		v.flashHint("已解除熔断并恢复队列", colGreen)
		v.refreshLive(ui.store.State())
	})
	v.resumeBtn.Importance = widget.WarningImportance
	v.resumeBtn.Hide()

	v.saveBtn = widget.NewButton("保存设置", func() {
		v.saveToStore()
	})
	v.saveBtn.Importance = widget.HighImportance

	bannerCard := makeCard(colCardBg, colBorderHi, container.NewBorder(
		nil, nil,
		container.NewVBox(v.statusTxt, v.metricsTxt, v.detailTxt),
		container.NewCenter(container.NewHBox(v.saveHintTxt, resetBtn, v.resumeBtn, v.saveBtn)),
	))

	// ---------- Card 1 (Left): Frequency Circuit Breaker + Custom Stop Command ----------
	v.circuitCheck = widget.NewCheck("启用时间窗口频率熔断", func(bool) { v.markDirty() })
	v.winMinsEntry = widget.NewEntry()
	v.winMinsEntry.OnChanged = func(string) { v.markDirty() }
	v.maxSendEntry = widget.NewEntry()
	v.maxSendEntry.OnChanged = func(string) { v.markDirty() }

	circuitRow := container.NewHBox(
		widget.NewLabel("每"),
		sizedEntry(v.winMinsEntry, 60),
		widget.NewLabel("分钟内自动上行达"),
		sizedEntry(v.maxSendEntry, 60),
		widget.NewLabel("条触发熔断"),
	)
	circuitHint := widget.NewLabel("仅统计自动转发，手动发送不计入；触发后上下行均暂停，消息保留在待发送队列不丢失。")
	circuitHint.Wrapping = fyne.TextWrapWord

	circuitSub := makeCard(colInputBg, colBorder, container.NewVBox(
		v.circuitCheck,
		circuitRow,
		circuitHint,
	))

	v.stopCmdEntry = widget.NewEntry()
	v.stopCmdEntry.SetPlaceHolder(core.StopCommand)
	v.stopCmdEntry.OnChanged = func(string) {
		v.markDirty()
		v.updateReminderPreview()
	}
	restoreStopBtn := widget.NewButton("恢复默认", func() {
		v.stopCmdEntry.SetText(core.StopCommand)
		v.markDirty()
		v.updateReminderPreview()
	})
	stopHint := widget.NewLabel("Web 端或本地端任一方输出该口令立即暂停桥接；留空将自动回退默认口令，头部提醒自动同步。")
	stopHint.Wrapping = fyne.TextWrapWord

	stopSub := makeCard(colInputBg, colBorder, container.NewVBox(
		container.NewBorder(nil, nil, coloredText("自定义终止口令（上下行双向识别）", colText, 12.5, true), restoreStopBtn),
		v.stopCmdEntry,
		stopHint,
	))

	leftCard := makeCard(colCardBg, colBorder, container.NewVBox(
		container.NewBorder(nil, nil, coloredText("频率熔断与终止口令", colText, 13.5, true), badgeText("硬刹车兜底", colBlue)),
		vGap(2),
		circuitSub,
		vGap(2),
		stopSub,
	))

	// ---------- Card 2 (Right): Dynamic Header Reminder (Recency Injection) ----------
	v.remCheck = widget.NewCheck("启用动态头部提醒（防长上下文失忆）", func(bool) { v.markDirty() })
	v.remStartEntry = widget.NewEntry()
	v.remStartEntry.OnChanged = func(string) {
		v.markDirty()
		v.updateReminderPreview()
	}
	v.remEveryEntry = widget.NewEntry()
	v.remEveryEntry.OnChanged = func(string) { v.markDirty() }
	v.remBiCheck = widget.NewCheck("同时注入下行（同步提醒豆包/本地端，默认仅注入上行）", func(bool) { v.markDirty() })

	remRuleRow := container.NewHBox(
		widget.NewLabel("开始"),
		sizedEntry(v.remStartEntry, 56),
		widget.NewLabel("轮后，每"),
		sizedEntry(v.remEveryEntry, 56),
		widget.NewLabel("轮在消息头部注入"),
	)

	remRuleSub := makeCard(colInputBg, colBorder, container.NewVBox(
		v.remCheck,
		remRuleRow,
		v.remBiCheck,
	))

	v.remPreviewLbl = widget.NewLabel("")
	v.remPreviewLbl.Wrapping = fyne.TextWrapWord
	remPreviewSub := makeCard(colInputBg, colBorder, container.NewVBox(
		coloredText("实际注入预览（仅附在发出载荷头部，不污染对话页存档）", colText2, 11.5, false),
		v.remPreviewLbl,
	))

	rightCard := makeCard(colCardBg, colBorder, container.NewVBox(
		container.NewBorder(nil, nil, coloredText("动态头部提醒", colText, 13.5, true), badgeText("防失忆注入", colGreen)),
		vGap(2),
		remRuleSub,
		vGap(2),
		remPreviewSub,
	))

	row1 := container.NewGridWithColumns(2, leftCard, rightCard)

	// ---------- Card 3 (Bottom Full-Width): Auto-Stop (Short Reply + Keyword Guard) ----------
	v.streakEntry = widget.NewEntry()
	v.streakEntry.OnChanged = func(string) { v.markDirty() }

	v.matchSelect = widget.NewSelect([]string{matchLabelAND, matchLabelOR}, func(string) {
		v.markDirty()
	})

	autoTopControls := container.NewHBox(
		widget.NewLabel("单向连续"),
		sizedEntry(v.streakEntry, 56),
		widget.NewLabel("条触发"),
		widget.NewSeparator(),
		widget.NewLabel("两项同开判定:"),
		v.matchSelect,
	)

	// Left inner sub-card: Short reply detection
	v.shortCheck = widget.NewCheck("启用回复偏短检测", func(bool) { v.markDirty() })
	v.shortEntry = widget.NewEntry()
	v.shortEntry.OnChanged = func(string) { v.markDirty() }

	shortRuleRow := container.NewHBox(
		widget.NewLabel("纯文本字数少于"),
		sizedEntry(v.shortEntry, 66),
		widget.NewLabel("字视为偏短"),
	)
	shortNote1 := widget.NewLabel("• 携带文件/图片附件的消息自动豁免并清零计数，不误杀简短交付。")
	shortNote1.Wrapping = fyne.TextWrapWord
	shortNote2 := widget.NewLabel("• 上行与下行分别按单向独立计数；任一方向出现正常长回复即清零，触发后消息进待发送不丢失。")
	shortNote2.Wrapping = fyne.TextWrapWord

	shortSub := makeCard(colInputBg, colBorder, container.NewVBox(
		v.shortCheck,
		shortRuleRow,
		vGap(4),
		shortNote1,
		shortNote2,
	))

	// Right inner sub-card: Custom keyword detection with removable tag chips
	v.kwCheck = widget.NewCheck("启用常用关键词检测", func(bool) { v.markDirty() })
	v.kwCountLbl = coloredText("当前词库: 0 个（点击标签删除）", colText2, 11.5, false)

	restoreKWBtn := widget.NewButton("恢复默认词库", func() {
		v.draftKWs = core.DefaultChitChatKeywords()
		v.rebuildKeywordChips()
		v.markDirty()
	})

	v.kwAddEntry = widget.NewEntry()
	v.kwAddEntry.SetPlaceHolder("输入关键词（支持逗号分隔），回车或点添加…")
	addKeywordsFromInput := func() {
		raw := strings.TrimSpace(v.kwAddEntry.Text)
		if raw == "" {
			return
		}
		replacer := strings.NewReplacer("，", ",", "；", ",", ";", ",", "\n", ",")
		parts := strings.Split(replacer.Replace(raw), ",")
		added := 0
		exists := make(map[string]struct{}, len(v.draftKWs))
		for _, k := range v.draftKWs {
			exists[strings.ToLower(strings.TrimSpace(k))] = struct{}{}
		}
		for _, p := range parts {
			t := strings.TrimSpace(p)
			if t == "" {
				continue
			}
			low := strings.ToLower(t)
			if _, ok := exists[low]; ok {
				continue
			}
			exists[low] = struct{}{}
			v.draftKWs = append(v.draftKWs, t)
			added++
		}
		v.kwAddEntry.SetText("")
		if added > 0 {
			v.rebuildKeywordChips()
			v.markDirty()
		}
	}
	v.kwAddEntry.OnSubmitted = func(string) { addKeywordsFromInput() }
	kwAddBtn := widget.NewButton("添加", addKeywordsFromInput)

	v.kwChipsBox = container.NewGridWrap(fyne.NewSize(108, 30))

	kwSub := makeCard(colInputBg, colBorder, container.NewVBox(
		container.NewBorder(nil, nil, v.kwCheck, restoreKWBtn),
		container.NewBorder(nil, nil, nil, kwAddBtn, v.kwAddEntry),
		v.kwCountLbl,
		v.kwChipsBox,
	))

	autoStopCard := makeCard(colCardBg, colBorder, container.NewVBox(
		container.NewBorder(
			nil, nil,
			container.NewHBox(coloredText("闲聊自动终止", colText, 13.5, true), badgeText("消息进待发送不丢失", colAmber)),
			autoTopControls,
		),
		vGap(2),
		container.NewGridWithColumns(2, shortSub, kwSub),
	))

	body := container.NewVBox(
		bannerCard,
		vGap(4),
		row1,
		vGap(4),
		autoStopCard,
	)

	v.loadFromStore()
	return container.NewVScroll(body)
}

func (v *securityView) markDirty() {
	if v.syncing {
		return
	}
	v.dirty = true
	v.saveHintTxt.Text = "• 有未保存修改"
	v.saveHintTxt.Color = colAmber
	v.saveHintTxt.Refresh()
}

func (v *securityView) flashHint(msg string, c color.Color) {
	v.saveHintTxt.Text = msg
	v.saveHintTxt.Color = c
	v.saveHintTxt.Refresh()
	go func(expected string) {
		time.Sleep(2500 * time.Millisecond)
		fyne.Do(func() {
			if !v.dirty && v.saveHintTxt.Text == expected {
				v.saveHintTxt.Text = ""
				v.saveHintTxt.Refresh()
			}
		})
	}(msg)
}

func (v *securityView) loadFromStore() {
	v.syncing = true
	defer func() { v.syncing = false }()

	cfg := v.ui.store.SecurityConfig()
	v.circuitCheck.SetChecked(!cfg.CircuitDisabled)
	v.winMinsEntry.SetText(strconv.Itoa(cfg.CircuitWindowMins))
	v.maxSendEntry.SetText(strconv.Itoa(cfg.CircuitMaxSends))
	v.stopCmdEntry.SetText(cfg.StopCommand)

	v.remCheck.SetChecked(cfg.ReminderEnabled)
	v.remStartEntry.SetText(strconv.Itoa(cfg.ReminderStartRound))
	v.remEveryEntry.SetText(strconv.Itoa(cfg.ReminderInterval))
	v.remBiCheck.SetChecked(cfg.ReminderBidirectional)

	v.streakEntry.SetText(strconv.Itoa(cfg.AutoStopStreakLimit))
	if cfg.AutoStopMatchMode == core.AutoStopMatchOR {
		v.matchSelect.SetSelected(matchLabelOR)
	} else {
		v.matchSelect.SetSelected(matchLabelAND)
	}
	v.shortCheck.SetChecked(cfg.AutoStopShortEnabled)
	v.shortEntry.SetText(strconv.Itoa(cfg.AutoStopShortMaxChars))
	v.kwCheck.SetChecked(cfg.AutoStopKeywordEnabled)
	v.draftKWs = append([]string(nil), cfg.AutoStopKeywords...)
	v.rebuildKeywordChips()
	v.updateReminderPreview()

	v.dirty = false
	v.refreshLive(v.ui.store.State())
}

func (v *securityView) syncIfClean() {
	if !v.dirty {
		v.loadFromStore()
	} else {
		v.refreshLive(v.ui.store.State())
	}
}

func (v *securityView) updateReminderPreview() {
	startRound, err := strconv.Atoi(strings.TrimSpace(v.remStartEntry.Text))
	if err != nil || startRound < 1 {
		startRound = core.DefaultReminderStartRound
	}
	v.remPreviewLbl.SetText(core.FormatReminderHeader(startRound, v.stopCmdEntry.Text))
}

func (v *securityView) rebuildKeywordChips() {
	v.kwChipsBox.Objects = nil
	for idx, kw := range v.draftKWs {
		i := idx
		label := kw + "  ×"
		btn := widget.NewButton(label, func() {
			if i >= 0 && i < len(v.draftKWs) {
				v.draftKWs = append(v.draftKWs[:i], v.draftKWs[i+1:]...)
				v.rebuildKeywordChips()
				v.markDirty()
			}
		})
		v.kwChipsBox.Add(btn)
	}
	if len(v.draftKWs) == 0 {
		v.kwCountLbl.Text = "当前词库: 0 个（点击“恢复默认词库”或上方添加）"
	} else {
		v.kwCountLbl.Text = fmt.Sprintf("当前词库: %d 个（点击任意标签即可删除）", len(v.draftKWs))
	}
	v.kwCountLbl.Refresh()
	v.kwChipsBox.Refresh()
}

func parsePositiveInt(s string, fieldName string, minVal int) (int, error) {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || n < minVal {
		return 0, fmt.Errorf("“%s”请输入不小于 %d 的整数", fieldName, minVal)
	}
	return n, nil
}

func (v *securityView) saveToStore() {
	winMins, err := parsePositiveInt(v.winMinsEntry.Text, "熔断时间窗口(分钟)", 1)
	if err != nil {
		dialog.ShowError(err, v.ui.win)
		return
	}
	maxSends, err := parsePositiveInt(v.maxSendEntry.Text, "熔断触发条数", 1)
	if err != nil {
		dialog.ShowError(err, v.ui.win)
		return
	}
	remStart, err := parsePositiveInt(v.remStartEntry.Text, "头部提醒起始轮数", 1)
	if err != nil {
		dialog.ShowError(err, v.ui.win)
		return
	}
	remEvery, err := parsePositiveInt(v.remEveryEntry.Text, "头部提醒间隔轮数", 1)
	if err != nil {
		dialog.ShowError(err, v.ui.win)
		return
	}
	streakLimit, err := parsePositiveInt(v.streakEntry.Text, "自动终止单向连续条数", 1)
	if err != nil {
		dialog.ShowError(err, v.ui.win)
		return
	}
	shortMax, err := parsePositiveInt(v.shortEntry.Text, "回复偏短字数阈值", 10)
	if err != nil {
		dialog.ShowError(err, v.ui.win)
		return
	}

	mode := core.AutoStopMatchAND
	if v.matchSelect.Selected == matchLabelOR {
		mode = core.AutoStopMatchOR
	}

	cfg := core.SecurityConfig{
		CircuitDisabled:        !v.circuitCheck.Checked,
		CircuitMaxSends:        maxSends,
		CircuitWindowMins:      winMins,
		StopCommand:            strings.TrimSpace(v.stopCmdEntry.Text),
		ReminderEnabled:        v.remCheck.Checked,
		ReminderStartRound:     remStart,
		ReminderInterval:       remEvery,
		ReminderBidirectional:  v.remBiCheck.Checked,
		AutoStopShortEnabled:   v.shortCheck.Checked,
		AutoStopShortMaxChars:  shortMax,
		AutoStopKeywordEnabled: v.kwCheck.Checked,
		AutoStopKeywords:       append([]string(nil), v.draftKWs...),
		AutoStopStreakLimit:    streakLimit,
		AutoStopMatchMode:      mode,
	}

	saved := v.ui.store.SetSecurityConfig(cfg)
	v.ui.logger.Logf("security config saved (desktop): circuit=%d/%dm(on=%v) stop=%s reminder=%v(%d/+%d,bi=%v) autostop=%d(short=%v<%d,kw=%v:%d,mode=%s)",
		saved.CircuitMaxSends, saved.CircuitWindowMins, !saved.CircuitDisabled, saved.StopCommand,
		saved.ReminderEnabled, saved.ReminderStartRound, saved.ReminderInterval, saved.ReminderBidirectional,
		saved.AutoStopStreakLimit, saved.AutoStopShortEnabled, saved.AutoStopShortMaxChars, saved.AutoStopKeywordEnabled, len(saved.AutoStopKeywords), saved.AutoStopMatchMode)

	v.loadFromStore()
	v.ui.hub.BroadcastState()
	v.ui.hub.BroadcastQueueUpdate()
	if !v.ui.store.State().CircuitBroken {
		v.ui.hub.TriggerOutbound()
		v.ui.hub.TriggerInbound()
	}
	v.flashHint("✓ 已保存并生效", colGreen)
}

func (v *securityView) refreshLive(st core.BridgeState) {
	cfg := v.ui.store.SecurityConfig()
	rt := v.ui.store.SecurityRuntime()

	if st.CircuitBroken {
		reason := st.CircuitReason
		if reason == "" {
			reason = "已触发保护"
		}
		v.statusTxt.Text = "● 已触发拦截：" + reason
		v.statusTxt.Color = colRed
		v.resumeBtn.Show()
	} else if cfg.CircuitDisabled && !cfg.ReminderEnabled && !cfg.AutoStopShortEnabled && !cfg.AutoStopKeywordEnabled {
		v.statusTxt.Text = "● 所有自动防护均已关闭"
		v.statusTxt.Color = colAmber
		v.resumeBtn.Hide()
	} else {
		v.statusTxt.Text = fmt.Sprintf("● 安全防护运行中（熔断 %d条/%d分 · 提醒 第%d轮起每%d轮 · 自动终止 连续%d条）",
			cfg.CircuitMaxSends, cfg.CircuitWindowMins, cfg.ReminderStartRound, cfg.ReminderInterval, cfg.AutoStopStreakLimit)
		v.statusTxt.Color = colGreen
		v.resumeBtn.Hide()
	}
	v.statusTxt.Refresh()

	v.metricsTxt.Text = fmt.Sprintf("自动接力轮次: 上行 %d 轮 · 下行 %d 轮    |    自动终止连续计数: 上行 %d/%d · 下行 %d/%d",
		rt.AutoOutRounds, rt.AutoInRounds, rt.OutStreak, cfg.AutoStopStreakLimit, rt.InStreak, cfg.AutoStopStreakLimit)
	v.metricsTxt.Refresh()

	if rt.LastDetail != "" {
		v.detailTxt.Text = "最近命中记录: " + rt.LastDetail
	} else {
		v.detailTxt.Text = "最近命中记录: 暂无"
	}
	v.detailTxt.Refresh()
}
