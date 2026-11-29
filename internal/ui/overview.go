package ui

import (
	"fmt"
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

type overviewView struct {
	ui *DesktopUI

	kpiBridgeVal *widget.Label
	kpiExtVal    *widget.Label
	kpiQueueVal  *widget.Label
	kpiTargetVal *widget.Label

	adaptersBox *fyne.Container

	curExtLbl    *widget.Label
	extSelect    *widget.Select
	extSaveBtn   *widget.Button
	webLockBtn   *widget.Button
	extOptionIDs    map[string]string
	draftExtID      string
	activeExtID     string
	lastActiveExtID string
	syncingExt      bool

	ackBtn         *widget.Button
	cirTitleLbl    *widget.Label
	cirToggleBtn   *widget.Button
	cirResumeBtn   *widget.Button
	cleanTitleLbl  *widget.Label
	cleanToggleBtn *widget.Button
	clearInBtn     *widget.Button
	clearOutBtn    *widget.Button

	miniLogBox    *fyne.Container
	miniLogScroll *container.Scroll
	logCopyHint   *canvas.Text
	lastLogHash   string
}

func newOverviewView(ui *DesktopUI) fyne.CanvasObject {
	v := &overviewView{
		ui:           ui,
		extOptionIDs: make(map[string]string),
	}
	ui.overview = v

	v.kpiBridgeVal = widget.NewLabel("-")
	v.kpiBridgeVal.TextStyle = fyne.TextStyle{Bold: true}
	v.kpiExtVal = widget.NewLabel("-")
	v.kpiExtVal.TextStyle = fyne.TextStyle{Bold: true}
	v.kpiExtVal.Truncation = fyne.TextTruncateEllipsis
	v.kpiQueueVal = widget.NewLabel("-")
	v.kpiQueueVal.TextStyle = fyne.TextStyle{Bold: true}
	v.kpiTargetVal = widget.NewLabel("-")
	v.kpiTargetVal.TextStyle = fyne.TextStyle{Bold: true}
	v.kpiTargetVal.Truncation = fyne.TextTruncateEllipsis

	kpis := container.NewGridWithColumns(4,
		makeCard(colCardBg, colBorder, container.NewVBox(coloredText("桥接", colText2, 11.5, false), v.kpiBridgeVal)),
		makeCard(colCardBg, colBorder, container.NewVBox(coloredText("主控扩展", colText2, 11.5, false), v.kpiExtVal)),
		makeCard(colCardBg, colBorder, container.NewVBox(coloredText("待处理 (入栈 / 出栈)", colText2, 11.5, false), v.kpiQueueVal)),
		makeCard(colCardBg, colBorder, container.NewVBox(coloredText("本地目标", colText2, 11.5, false), v.kpiTargetVal)),
	)

	// Uniform 34px card header height so middle-left ("扩展与开关") and middle-right ("实时日志") align horizontally.
	newHeaderRow := func(left, right fyne.CanvasObject, center ...fyne.CanvasObject) fyne.CanvasObject {
		spacer := canvas.NewRectangle(colCardBg)
		spacer.SetMinSize(fyne.NewSize(0, 34))
		var mid fyne.CanvasObject
		if len(center) > 0 {
			mid = center[0]
		}
		return container.NewStack(spacer, container.NewBorder(nil, nil, left, right, mid))
	}

	// Middle-left panel: extensions & switches
	v.curExtLbl = widget.NewLabel("· 等待连接…")

	v.extSelect = widget.NewSelect(nil, func(choice string) {
		if v.syncingExt {
			return
		}
		if id, ok := v.extOptionIDs[choice]; ok {
			v.draftExtID = id
		}
		v.syncExtSaveButton()
	})
	v.extSelect.PlaceHolder = "暂无其他可切换扩展"

	v.extSaveBtn = widget.NewButton("保存", func() {
		if v.draftExtID == "" || v.draftExtID == v.activeExtID {
			return
		}
		if ui.hub.SetActiveExtension(v.draftExtID) {
			ui.logger.Logf("active extension switched -> %s (desktop)", v.draftExtID)
			v.draftExtID = ""
		}
	})
	v.extSaveBtn.Disable()

	v.webLockBtn = widget.NewButton("锁定 Web 会话", func() {
		st := ui.store.State()
		if st.LockedSessionID != "" {
			ui.store.SetLockedSessionID("")
			ui.logger.Logf("locked_session_id cleared (desktop)")
		} else {
			sessions := ui.hub.Sessions()
			var targetSID string
			for _, s := range sessions {
				if s.Active && s.SessionID != "" {
					targetSID = s.SessionID
					break
				}
			}
			if targetSID == "" {
				dialog.ShowInformation("提示", "当前主控扩展未打开具体的 Web 会话页面，无法锁定。", ui.win)
				return
			}
			ui.store.SetLockedSessionID(targetSID)
			ui.logger.Logf("locked_session_id set -> %q (desktop)", targetSID)
		}
		ui.hub.BroadcastState()
		ui.hub.BroadcastQueueUpdate()
		ui.hub.TriggerOutbound()
	})

	syncBtn := widget.NewButton("同步", func() {
		ui.hub.BroadcastState()
		ui.hub.TriggerOutbound()
	})

	extRow := makeCard(colInputBg, colBorder,
		container.NewBorder(nil, nil, coloredText("主控:", colText2, 12, false), v.extSaveBtn, v.extSelect),
	)

	v.ackBtn = widget.NewButton("开", func() {
		st := ui.store.ToggleAutoAck()
		ui.logger.Logf("auto-ack toggled -> %v (desktop)", st.AutoAck)
		ui.hub.BroadcastState()
	})
	ackRow := makeCard(colInputBg, colBorder, container.NewBorder(nil, nil,
		widget.NewLabel("Auto-Ack 握手"), container.NewCenter(v.ackBtn),
	))

	v.cirTitleLbl = widget.NewLabel("熔断 (5条 / 12分)")
	cirCfgBtn := widget.NewButton("安全设置", func() {
		ui.switchTab("security")
	})
	v.cirToggleBtn = widget.NewButton("开", func() {
		st := ui.store.ToggleCircuitGuard()
		ui.logger.Logf("circuit guard disabled -> %v (desktop)", st.CircuitDisabled)
		ui.hub.BroadcastState()
		ui.hub.BroadcastQueueUpdate()
		if !st.CircuitBroken {
			ui.hub.TriggerOutbound()
			ui.hub.TriggerInbound()
		}
	})
	v.cirResumeBtn = widget.NewButton("已触发熔断 — 点击解除", func() {
		ui.store.ResumeCircuit()
		ui.logger.Logf("circuit breaker resumed (desktop)")
		ui.hub.BroadcastState()
		ui.hub.BroadcastQueueUpdate()
		ui.hub.TriggerOutbound()
		ui.hub.TriggerInbound()
	})
	v.cirResumeBtn.Importance = widget.WarningImportance
	v.cirResumeBtn.Hide()

	cirRow := makeCard(colInputBg, colBorder, container.NewVBox(
		container.NewBorder(nil, nil, v.cirTitleLbl, container.NewCenter(container.NewHBox(cirCfgBtn, v.cirToggleBtn))),
		v.cirResumeBtn,
	))

	v.cleanTitleLbl = widget.NewLabel("历史清理 (7天前)")
	cleanCfgBtn := widget.NewButton("设置", v.openRetentionDialog)
	v.cleanToggleBtn = widget.NewButton("开", func() {
		st := ui.store.ToggleAutoClean()
		ui.logger.Logf("auto-clean toggled -> disabled=%v days=%d (desktop)", st.AutoCleanDisabled, st.RetentionDays)
		ui.hub.BroadcastState()
	})
	cleanRow := makeCard(colInputBg, colBorder, container.NewBorder(
		nil, nil,
		v.cleanTitleLbl,
		container.NewCenter(container.NewHBox(cleanCfgBtn, v.cleanToggleBtn)),
	))

	v.clearInBtn = widget.NewButton("清空入栈 (0条)", func() {
		n := ui.store.DiscardPendingInbound()
		ui.logger.Logf("inbox discard-pending cleared=%d (desktop)", n)
		ui.hub.BroadcastState()
		ui.hub.BroadcastQueueUpdate()
	})
	v.clearInBtn.Importance = widget.DangerImportance

	v.clearOutBtn = widget.NewButton("清空出栈 (0条)", func() {
		n := ui.store.DiscardPendingOutbound("")
		ui.logger.Logf("outbox discard-pending cleared=%d (desktop)", n)
		if n > 0 {
			ui.hub.CancelOutbound("")
		}
		ui.hub.BroadcastState()
		ui.hub.BroadcastQueueUpdate()
	})
	v.clearOutBtn.Importance = widget.DangerImportance

	leftControlsHeader := newHeaderRow(
		coloredText("扩展与开关", colText2, 12.5, true),
		container.NewHBox(v.webLockBtn, syncBtn),
		v.curExtLbl,
	)

	leftControlsCard := makeCard(colCardBg, colBorder, container.NewVBox(
		leftControlsHeader,
		extRow,
		ackRow,
		cirRow,
		cleanRow,
		container.NewGridWithColumns(2, v.clearInBtn, v.clearOutBtn),
	))

	// Middle-right panel: live logs with hanging timestamp indent, click-to-copy, and auto-scroll
	v.miniLogBox = container.NewVBox()
	v.miniLogScroll = container.NewVScroll(v.miniLogBox)
	v.logCopyHint = coloredText("", colGreen, 11.5, false)

	copyLogBtn := widget.NewButton("复制", func() {
		logs := ui.logger.Recent()
		ui.win.Clipboard().SetContent(strings.Join(logs, "\n"))
		v.flashLogHint("已复制全部日志")
	})
	fullLogBtn := widget.NewButton("完整日志", func() {
		ui.switchTab("queues")
		ui.queues.selectSubTab("log")
	})
	rightLogCard := makeCard(colCardBg, colBorder, container.NewBorder(
		newHeaderRow(
			container.NewHBox(coloredText("实时日志", colText2, 12.5, true), v.logCopyHint),
			container.NewHBox(copyLogBtn, fullLogBtn),
		),
		nil, nil, nil,
		makeCard(colInputBg, colBorder, v.miniLogScroll),
	))

	midGrid := container.NewGridWithColumns(2, leftControlsCard, rightLogCard)

	// Bottom full-width panel: wrapping card grid for local adapters
	v.adaptersBox = container.NewGridWrap(fyne.NewSize(415, 152))
	bottomAdaptersCard := makeCard(colCardBg, colBorder, container.NewBorder(
		coloredText("本地适配器", colText2, 12.5, true),
		nil, nil, nil,
		container.NewVScroll(v.adaptersBox),
	))

	return container.NewBorder(
		container.NewVBox(kpis, midGrid),
		nil, nil, nil,
		bottomAdaptersCard,
	)
}

func (v *overviewView) syncExtSaveButton() {
	dirty := v.draftExtID != "" && v.draftExtID != v.activeExtID
	if dirty {
		v.extSaveBtn.Enable()
		v.extSaveBtn.Importance = widget.HighImportance
	} else {
		v.extSaveBtn.Disable()
		v.extSaveBtn.Importance = widget.MediumImportance
	}
	v.extSaveBtn.Refresh()
}

func (v *overviewView) openCircuitDialog() {
	st := v.ui.store.State()
	curMax := st.CircuitMaxSends
	if curMax <= 0 {
		curMax = core.CircuitMaxSends
	}
	curMin := st.CircuitWindowMins
	if curMin <= 0 {
		curMin = core.CircuitWindowSecs / 60
	}
	minEnt := widget.NewEntry()
	minEnt.SetText(strconv.Itoa(curMin))
	maxEnt := widget.NewEntry()
	maxEnt.SetText(strconv.Itoa(curMax))

	form := container.NewVBox(
		widget.NewLabel("时间窗口（分钟）："),
		minEnt,
		widget.NewLabel("窗口内最大自动发送条数："),
		maxEnt,
	)
	dialog.ShowCustomConfirm("自定义熔断阈值", "保存", "取消", form, func(ok bool) {
		if !ok {
			return
		}
		m, err1 := strconv.Atoi(strings.TrimSpace(minEnt.Text))
		c, err2 := strconv.Atoi(strings.TrimSpace(maxEnt.Text))
		if err1 != nil || err2 != nil || m < 1 || c < 1 {
			dialog.ShowError(fmt.Errorf("请输入大于 0 的整数"), v.ui.win)
			return
		}
		updated := v.ui.store.SetCircuitConfig(c, m)
		v.ui.logger.Logf("circuit config updated -> %d条/%d分 (desktop)", updated.CircuitMaxSends, updated.CircuitWindowMins)
		v.ui.hub.BroadcastState()
		v.ui.hub.BroadcastQueueUpdate()
	}, v.ui.win)
}

func (v *overviewView) openRetentionDialog() {
	st := v.ui.store.State()
	days := st.RetentionDays
	if days <= 0 {
		days = 7
	}
	daysEnt := widget.NewEntry()
	daysEnt.SetText(strconv.Itoa(days))

	var dlg dialog.Dialog
	runNowBtn := widget.NewButton("立即清理一次", func() {
		d, err := strconv.Atoi(strings.TrimSpace(daysEnt.Text))
		if err != nil || d < 1 {
			dialog.ShowError(fmt.Errorf("保留天数必须为大于 0 的整数"), v.ui.win)
			return
		}
		v.ui.store.SetRetentionConfig(st.AutoCleanDisabled, d)
		inN, outN := v.ui.hub.RunCleanup(true)
		if dlg != nil {
			dlg.Hide()
		}
		dialog.ShowInformation("清理完成", fmt.Sprintf("已清理 %d 天前的已完结历史记录：\n入栈 %d 条，出栈 %d 条。", d, inN, outN), v.ui.win)
	})

	form := container.NewVBox(
		widget.NewLabel("自动清理多少天前的已完结历史（acked / discarded）："),
		daysEnt,
		widget.NewLabel("注：待处理（queued/dispatched）与死信（dead_letter）不会自动删除。"),
		runNowBtn,
	)
	dlg = dialog.NewCustomConfirm("历史数据保留设置", "保存", "取消", form, func(ok bool) {
		if !ok {
			return
		}
		d, err := strconv.Atoi(strings.TrimSpace(daysEnt.Text))
		if err != nil || d < 1 {
			dialog.ShowError(fmt.Errorf("请输入大于 0 的整数"), v.ui.win)
			return
		}
		updated := v.ui.store.SetRetentionConfig(v.ui.store.State().AutoCleanDisabled, d)
		v.ui.logger.Logf("retention days updated -> %d天 (desktop)", updated.RetentionDays)
		v.ui.hub.BroadcastState()
		v.ui.hub.RunCleanup(false)
	}, v.ui.win)
	dlg.Show()
}

func formatSessionOption(s core.ExtensionSession) string {
	tabTxt := "待机"
	if s.TabID > 0 {
		tabTxt = fmt.Sprintf("#%d", s.TabID)
	}
	sidTxt := ""
	if s.SessionID != "" {
		short := s.SessionID
		if len(short) > 6 {
			short = short[:6]
		}
		sidTxt = " · " + short
	}
	return fmt.Sprintf("%s · %s%s [%s]", s.Browser, tabTxt, sidTxt, s.ClientID)
}

func (v *overviewView) refresh(st core.BridgeState, sessions []core.ExtensionSession, adapters []core.AdapterInfo, inPend, outPend int) {
	if st.Bridging {
		v.kpiBridgeVal.SetText("运行中")
	} else {
		v.kpiBridgeVal.SetText("已暂停")
	}

	var activeSess *core.ExtensionSession
	for i := range sessions {
		if sessions[i].Active {
			activeSess = &sessions[i]
			break
		}
	}
	startingUp := time.Since(v.ui.hub.StartTime()) < 8*time.Second
	if activeSess != nil {
		if activeSess.TabID > 0 {
			v.kpiExtVal.SetText(fmt.Sprintf("%s #%d", activeSess.Browser, activeSess.TabID))
		} else {
			v.kpiExtVal.SetText(fmt.Sprintf("%s (待机)", activeSess.Browser))
		}
	} else if startingUp {
		v.kpiExtVal.SetText("等待重连…")
	} else {
		v.kpiExtVal.SetText("未连接")
	}

	v.kpiQueueVal.SetText(fmt.Sprintf("%d / %d", inPend, outPend))

	var activeAdapter *core.AdapterInfo
	for i := range adapters {
		if adapters[i].Name == st.ActiveTarget {
			activeAdapter = &adapters[i]
			break
		}
	}
	if activeAdapter != nil {
		stateTxt := "未连接"
		if activeAdapter.Connected {
			stateTxt = "在线"
		}
		v.kpiTargetVal.SetText(fmt.Sprintf("%s · %s", activeAdapter.Name, stateTxt))
	} else {
		v.kpiTargetVal.SetText(st.ActiveTarget)
	}

	// Rebuild wrapping adapter cards: 4 clean rows per card with ellipsis truncation
	v.adaptersBox.RemoveAll()
	for _, a := range adapters {
		ad := a
		isCur := ad.Name == st.ActiveTarget
		bgCol := colInputBg
		borderCol := colBorder
		if isCur {
			bgCol = colBubbleOut
			borderCol = colBlue
		}
		statusTxt := "○ 未连接"
		statusCol := colAmber
		if ad.Connected {
			statusTxt = "● 在线"
			statusCol = colGreen
		}

		modeLabel := "推送模式：主动推送"
		if ad.Mode == "passive_file" {
			modeLabel = "推送模式：被动文件队列"
		}
		sidVal := ad.SessionID
		if sidVal == "" {
			sidVal = "无"
		}
		detailVal := ad.Detail
		if detailVal == "" {
			detailVal = "-"
		}

		nameLbl := widget.NewLabel(ad.Label)
		nameLbl.TextStyle = fyne.TextStyle{Bold: true}
		nameLbl.Truncation = fyne.TextTruncateEllipsis

		modeLbl := widget.NewLabel(modeLabel)
		modeLbl.Truncation = fyne.TextTruncateEllipsis

		sidLbl := widget.NewLabel("会话ID：" + sidVal)
		sidLbl.Truncation = fyne.TextTruncateEllipsis

		detailClean := sanitizeFyneText(detailVal)
		if r := []rune(detailClean); len(r) > 28 {
			detailClean = string(r[:28]) + "…"
		}
		detailLbl := widget.NewLabel("会话详情：" + detailClean)
		detailLbl.Truncation = fyne.TextTruncateOff

		var btns []fyne.CanvasObject
		if isCur && ad.Mode == "active_push" {
			if st.LockedAgentSessionID != "" {
				unlockBtn := widget.NewButton("解除锁定", func() {
					v.ui.hub.SetLockedAgentSessionID("")
				})
				unlockBtn.Importance = widget.WarningImportance
				btns = append(btns, unlockBtn)
			} else if ad.SessionID != "" && ad.SessionID != "new" {
				sid := ad.SessionID
				lockBtn := widget.NewButton("锁定会话", func() {
					v.ui.hub.SetLockedAgentSessionID(sid)
				})
				btns = append(btns, lockBtn)
			}
		}
		if isCur {
			btns = append(btns, coloredText("当前目标", colBlue, 12, true))
		} else {
			swBtn := widget.NewButton("切换", func() {
				if _, err := v.ui.hub.SetActiveTarget(ad.Name); err != nil {
					dialog.ShowError(err, v.ui.win)
				}
			})
			swBtn.Importance = widget.HighImportance
			btns = append(btns, swBtn)
		}

		line1 := container.NewBorder(nil, nil, nil, container.NewHBox(btns...), nameLbl)
		line2 := container.NewBorder(nil, nil, nil, coloredText(statusTxt, statusCol, 11.5, false), modeLbl)

		card := makeCard(bgCol, borderCol, container.NewVBox(
			line1,
			line2,
			sidLbl,
			detailLbl,
		))
		v.adaptersBox.Add(card)
	}
	v.adaptersBox.Refresh()

	// Sync extension selector: show ALL connected extensions and mark the active one with [当前主控].
	v.syncingExt = true
	v.extOptionIDs = make(map[string]string)
	allOpts := make([]string, 0, len(sessions))
	var activeLabel, draftLabel string
	v.activeExtID = ""
	if activeSess != nil {
		v.activeExtID = activeSess.ClientID
		v.curExtLbl.SetText(fmt.Sprintf("· %d 在线", len(sessions)))
	} else if startingUp {
		v.curExtLbl.SetText("· 重连中…")
	} else {
		v.curExtLbl.SetText("· 0 在线")
	}

	// If active master changed externally (e.g. reconnect or browser popup promotion), reset stale draft.
	if v.activeExtID != v.lastActiveExtID {
		v.lastActiveExtID = v.activeExtID
		v.draftExtID = v.activeExtID
	}

	for _, s := range sessions {
		label := formatSessionOption(s)
		if s.Active {
			label += " [当前主控]"
			activeLabel = label
		}
		v.extOptionIDs[label] = s.ClientID
		allOpts = append(allOpts, label)
		if s.ClientID == v.draftExtID {
			draftLabel = label
		}
	}
	v.extSelect.Options = allOpts
	if len(allOpts) == 0 {
		v.draftExtID = ""
		v.extSelect.ClearSelected()
		if startingUp {
			v.extSelect.PlaceHolder = "正在等待扩展连接…"
		} else {
			v.extSelect.PlaceHolder = "暂无在线浏览器扩展"
		}
		v.extSelect.Disable()
	} else {
		v.extSelect.Enable()
		if draftLabel != "" && v.draftExtID != v.activeExtID {
			v.extSelect.SetSelected(draftLabel)
		} else if activeLabel != "" {
			v.draftExtID = v.activeExtID
			v.extSelect.SetSelected(activeLabel)
		} else {
			v.draftExtID = v.extOptionIDs[allOpts[0]]
			v.extSelect.SetSelected(allOpts[0])
		}
	}
	v.extSelect.Refresh()
	v.syncingExt = false
	v.syncExtSaveButton()

	if st.LockedSessionID != "" {
		v.webLockBtn.SetText("解锁 Web")
		v.webLockBtn.Importance = widget.WarningImportance
	} else {
		v.webLockBtn.SetText("锁定 Web")
		v.webLockBtn.Importance = widget.MediumImportance
	}
	v.webLockBtn.Refresh()

	if st.AutoAck {
		v.ackBtn.SetText("开")
		v.ackBtn.Importance = widget.SuccessImportance
	} else {
		v.ackBtn.SetText("关")
		v.ackBtn.Importance = widget.MediumImportance
	}
	v.ackBtn.Refresh()

	cMax := st.CircuitMaxSends
	if cMax <= 0 {
		cMax = core.CircuitMaxSends
	}
	cMin := st.CircuitWindowMins
	if cMin <= 0 {
		cMin = core.CircuitWindowSecs / 60
	}
	v.cirTitleLbl.SetText(fmt.Sprintf("熔断 (%d条 / %d分)", cMax, cMin))
	if st.CircuitDisabled {
		v.cirToggleBtn.SetText("关")
		v.cirToggleBtn.Importance = widget.MediumImportance
	} else {
		v.cirToggleBtn.SetText("开")
		v.cirToggleBtn.Importance = widget.SuccessImportance
	}
	v.cirToggleBtn.Refresh()

	if st.CircuitBroken {
		v.cirResumeBtn.SetText("已触发熔断（" + st.CircuitReason + "）— 点击解除")
		v.cirResumeBtn.Show()
	} else {
		v.cirResumeBtn.Hide()
	}

	rDays := st.RetentionDays
	if rDays <= 0 {
		rDays = 7
	}
	v.cleanTitleLbl.SetText(fmt.Sprintf("历史清理 (%d天前)", rDays))
	if st.AutoCleanDisabled {
		v.cleanToggleBtn.SetText("关")
		v.cleanToggleBtn.Importance = widget.MediumImportance
	} else {
		v.cleanToggleBtn.SetText("开")
		v.cleanToggleBtn.Importance = widget.SuccessImportance
	}
	v.cleanToggleBtn.Refresh()

	v.clearInBtn.SetText(fmt.Sprintf("清空入栈 (%d条)", inPend))
	if inPend == 0 {
		v.clearInBtn.Disable()
	} else {
		v.clearInBtn.Enable()
	}
	v.clearOutBtn.SetText(fmt.Sprintf("清空出栈 (%d条)", outPend))
	if outPend == 0 {
		v.clearOutBtn.Disable()
	} else {
		v.clearOutBtn.Enable()
	}

	logs := v.ui.logger.Recent()
	if len(logs) > 30 {
		logs = logs[len(logs)-30:]
	}
	joined := strings.Join(logs, "\n")
	if joined != v.lastLogHash {
		v.lastLogHash = joined
		v.miniLogBox.RemoveAll()
		for _, line := range logs {
			ln := line
			v.miniLogBox.Add(newTappableLogRow(ln, func() {
				v.ui.win.Clipboard().SetContent(ln)
				v.flashLogHint("已复制该行")
			}))
		}
		v.miniLogBox.Refresh()
		v.miniLogScroll.ScrollToBottom()
		// Re-run after Fyne finishes word-wrap layout so content MinSize().Height is up to date.
		time.AfterFunc(45*time.Millisecond, func() {
			fyne.Do(func() {
				v.miniLogScroll.ScrollToBottom()
			})
		})
	}
}

func (v *overviewView) flashLogHint(msg string) {
	if v.logCopyHint == nil {
		return
	}
	v.logCopyHint.Text = "· " + msg
	v.logCopyHint.Refresh()
	time.AfterFunc(1500*time.Millisecond, func() {
		fyne.Do(func() {
			if v.logCopyHint.Text == "· "+msg {
				v.logCopyHint.Text = ""
				v.logCopyHint.Refresh()
			}
		})
	})
}

type tappableLogRow struct {
	widget.BaseWidget
	content fyne.CanvasObject
	onTap   func()
}

func newTappableLogRow(line string, onTap func()) *tappableLogRow {
	var row fyne.CanvasObject
	if len(line) >= 9 && line[2] == ':' && line[5] == ':' && line[8] == ' ' {
		tsLbl := widget.NewLabel(line[:8])
		tsLbl.TextStyle = fyne.TextStyle{Monospace: true}
		tsLbl.Importance = widget.LowImportance
		msgLbl := widget.NewLabel(line[9:])
		msgLbl.Wrapping = fyne.TextWrapWord
		row = container.NewBorder(nil, nil, tsLbl, nil, msgLbl)
	} else {
		lbl := widget.NewLabel(line)
		lbl.Wrapping = fyne.TextWrapWord
		row = lbl
	}
	t := &tappableLogRow{content: row, onTap: onTap}
	t.ExtendBaseWidget(t)
	return t
}

func (t *tappableLogRow) CreateRenderer() fyne.WidgetRenderer {
	return widget.NewSimpleRenderer(t.content)
}

func (t *tappableLogRow) Tapped(_ *fyne.PointEvent) {
	if t.onTap != nil {
		t.onTap()
	}
}
