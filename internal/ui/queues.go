package ui

import (
	"fmt"
	"image/color"
	"strings"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/widget"

	"webAi-bridge/internal/core"
	"webAi-bridge/internal/platform"
)

type tappableArea struct {
	widget.BaseWidget
	content fyne.CanvasObject
	onTap   func()
}

func newTappableArea(content fyne.CanvasObject, onTap func()) *tappableArea {
	t := &tappableArea{content: content, onTap: onTap}
	t.ExtendBaseWidget(t)
	return t
}

func (t *tappableArea) CreateRenderer() fyne.WidgetRenderer {
	return widget.NewSimpleRenderer(t.content)
}

func (t *tappableArea) Tapped(_ *fyne.PointEvent) {
	if t.onTap != nil {
		t.onTap()
	}
}

type queuesView struct {
	ui *DesktopUI

	subTab    string // "in" | "out" | "log"
	inTabBtn  *widget.Button
	outTabBtn *widget.Button
	logTabBtn *widget.Button

	inListBox  *fyne.Container
	outListBox *fyne.Container
	logEntry   *widget.Entry
	contentBox *fyne.Container

	expanded   map[string]bool
	lastInSig  string
	lastOutSig string
	lastLog    string
}

func newQueuesView(ui *DesktopUI) fyne.CanvasObject {
	v := &queuesView{
		ui:       ui,
		subTab:   "in",
		expanded: make(map[string]bool),
	}
	ui.queues = v

	v.inTabBtn = widget.NewButton("入栈 (0)", func() { v.selectSubTab("in") })
	v.outTabBtn = widget.NewButton("出栈 (0)", func() { v.selectSubTab("out") })
	v.logTabBtn = widget.NewButton("日志", func() { v.selectSubTab("log") })

	openDirBtn := widget.NewButton("打开目录", func() {
		platform.OpenFolderInExplorer(ui.store.Root())
	})
	copyLogBtn := widget.NewButton("复制日志", func() {
		ui.win.Clipboard().SetContent(strings.Join(ui.logger.Recent(), "\n"))
	})

	v.inListBox = container.NewVBox()
	v.outListBox = container.NewVBox()
	v.logEntry = widget.NewMultiLineEntry()
	v.logEntry.TextStyle = fyne.TextStyle{Monospace: true}
	v.logEntry.Wrapping = fyne.TextWrapWord

	v.contentBox = container.NewMax(container.NewVScroll(v.inListBox))
	v.syncTabButtons()

	header := container.NewBorder(nil, nil,
		container.NewHBox(v.inTabBtn, v.outTabBtn, v.logTabBtn),
		container.NewHBox(copyLogBtn, openDirBtn),
	)
	return container.NewBorder(header, nil, nil, nil, v.contentBox)
}

func (v *queuesView) selectSubTab(tab string) {
	v.subTab = tab
	v.syncTabButtons()
	switch tab {
	case "in":
		v.contentBox.Objects = []fyne.CanvasObject{container.NewVScroll(v.inListBox)}
	case "out":
		v.contentBox.Objects = []fyne.CanvasObject{container.NewVScroll(v.outListBox)}
	case "log":
		v.contentBox.Objects = []fyne.CanvasObject{makeCard(colInputBg, colBorder, v.logEntry)}
	}
	v.contentBox.Refresh()
}

func (v *queuesView) syncTabButtons() {
	setImp := func(b *widget.Button, active bool) {
		if active {
			b.Importance = widget.HighImportance
		} else {
			b.Importance = widget.MediumImportance
		}
		b.Refresh()
	}
	setImp(v.inTabBtn, v.subTab == "in")
	setImp(v.outTabBtn, v.subTab == "out")
	setImp(v.logTabBtn, v.subTab == "log")
}

func queueStatusColor(status string) color.Color {
	switch status {
	case core.StatusQueued:
		return colAmber
	case core.StatusDispatched:
		return colBlue
	case core.StatusAcked:
		return colGreen
	case core.StatusDeadLetter:
		return colRed
	default:
		return colText2
	}
}

func formatQueueTime(createdAt string) string {
	s := strings.TrimSpace(createdAt)
	// Expected "2006-01-02 15:04:05" -> "11-26 23:40:12"
	if len(s) >= 19 && s[4] == '-' && s[10] == ' ' {
		return s[5:19]
	}
	if s == "" {
		return "-"
	}
	return s
}

// sanitizeFyneText strips Unicode variation selectors, ZWJ/zero-width marks, and control chars
// that trigger an upstream panic in go-text/typesetting@v0.3.5 shaping.cutRun (empty glyph run)
// when Fyne v2.8.3 wraps or truncates labels. Original text is always preserved for clipboard/storage.
func sanitizeFyneText(s string) string {
	if s == "" {
		return ""
	}
	var sb strings.Builder
	sb.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '\uFE0E' || r == '\uFE0F' || r == '\u200B' || r == '\u200C' || r == '\u200D' || r == '\uFEFF':
			continue
		case r >= 0xE0100 && r <= 0xE01EF: // Variation Selectors Supplement
			continue
		case r < 0x20 && r != '\n' && r != '\r' && r != '\t':
			continue
		default:
			sb.WriteRune(r)
		}
	}
	return sb.String()
}

func (v *queuesView) refresh(inPend, outPend int) {
	v.inTabBtn.SetText(fmt.Sprintf("入栈 (%d)", inPend))
	v.outTabBtn.SetText(fmt.Sprintf("出栈 (%d)", outPend))

	inItems := v.ui.store.ListInbound()
	v.renderQueueBox(core.DirInbound, inItems, v.inListBox, &v.lastInSig)

	outItems := v.ui.store.ListOutbound()
	v.renderQueueBox(core.DirOutbound, outItems, v.outListBox, &v.lastOutSig)

	logs := v.ui.logger.Recent()
	joined := strings.Join(logs, "\n")
	if joined != v.lastLog {
		v.lastLog = joined
		v.logEntry.SetText(joined)
		if len(logs) > 0 {
			v.logEntry.CursorRow = len(logs) - 1
		} else {
			v.logEntry.CursorRow = 0
		}
	}
}

func (v *queuesView) renderQueueBox(dir string, items []*core.Message, box *fyne.Container, lastSig *string) {
	start := 0
	if len(items) > 25 {
		start = len(items) - 25
	}
	slice := items[start:]

	var sb strings.Builder
	for i := len(slice) - 1; i >= 0; i-- {
		m := slice[i]
		sb.WriteString(m.ID)
		sb.WriteByte('|')
		sb.WriteString(m.Status)
		sb.WriteByte('|')
		sb.WriteString(m.UpdatedAt)
		sb.WriteByte(';')
	}
	sig := sb.String()
	if sig == *lastSig {
		return
	}
	*lastSig = sig

	box.RemoveAll()
	if len(slice) == 0 {
		box.Add(coloredText("暂无记录", colText2, 12.5, false))
		box.Refresh()
		return
	}

	for i := len(slice) - 1; i >= 0; i-- {
		m := slice[i]
		msgID := m.ID
		key := dir + ":" + msgID

		summary := sanitizeFyneText(strings.ReplaceAll(strings.TrimSpace(m.Text), "\n", " "))
		if len([]rune(summary)) > 48 {
			runes := []rune(summary)
			summary = string(runes[:48]) + "…"
		}
		if len(m.Files) > 0 {
			summary = fmt.Sprintf("[%d附件] %s", len(m.Files), summary)
		}
		sumLbl := widget.NewLabel(summary)
		sumLbl.Truncation = fyne.TextTruncateOff

		var actions []fyne.CanvasObject
		if dir == core.DirInbound {
			if m.Status != core.StatusAcked && m.Status != core.StatusDiscarded {
				actions = append(actions, widget.NewButton("完成", func() {
					v.ui.store.AckInbound(msgID, true, "", false)
					v.ui.hub.BroadcastState()
					v.ui.hub.BroadcastQueueUpdate()
				}))
			}
			if m.Status == core.StatusDeadLetter {
				actions = append(actions, widget.NewButton("重试", func() {
					v.ui.store.RetryMessage(core.DirInbound, msgID)
					v.ui.hub.TriggerInbound()
					v.ui.hub.BroadcastState()
					v.ui.hub.BroadcastQueueUpdate()
				}))
			}
		} else {
			if m.Status == core.StatusDeadLetter || m.Status == core.StatusDiscarded {
				actions = append(actions, widget.NewButton("重发", func() {
					v.ui.store.RetryMessage(core.DirOutbound, msgID)
					v.ui.hub.TriggerOutbound()
					v.ui.hub.BroadcastState()
					v.ui.hub.BroadcastQueueUpdate()
				}))
			}
			if m.Status == core.StatusQueued || m.Status == core.StatusDispatched || m.Status == core.StatusDeadLetter {
				discBtn := widget.NewButton("丢弃", func() {
					v.ui.store.DiscardMessage(core.DirOutbound, msgID)
					v.ui.hub.CancelOutbound(msgID)
					v.ui.hub.BroadcastState()
					v.ui.hub.BroadcastQueueUpdate()
				})
				discBtn.Importance = widget.DangerImportance
				actions = append(actions, discBtn)
			}
		}

		// Time on the left of ID, followed by status
		leftMeta := container.NewHBox(
			coloredText(formatQueueTime(m.CreatedAt), colText, 11.5, false),
			coloredText(m.ID, colText2, 11.5, false),
			coloredText(m.Status, queueStatusColor(m.Status), 11.5, true),
		)

		// Expandable drawer showing full message text, metadata, attachments, and copy button
		fullLbl := widget.NewLabel(sanitizeFyneText(m.Text))
		fullLbl.Wrapping = fyne.TextWrapWord

		metaLine := fmt.Sprintf("来源: %s   目标: %s   尝试: %d", m.Source, m.Target, m.Attempts)
		if len(m.Files) > 0 {
			metaLine += "   附件: " + strings.Join(m.Files, ", ")
		}
		copyFullText := m.Text
		copyBtn := widget.NewButton("复制全文", func() {
			v.ui.win.Clipboard().SetContent(copyFullText)
		})

		drawerItems := []fyne.CanvasObject{
			widget.NewSeparator(),
			container.NewBorder(nil, nil, coloredText(metaLine, colText2, 11.5, false), copyBtn),
			fullLbl,
		}
		if m.LastError != "" {
			drawerItems = append(drawerItems, coloredText("错误: "+m.LastError, colRed, 11.5, false))
		}
		drawer := makeCard(colInputBg, colBorder, container.NewVBox(drawerItems...))
		if !v.expanded[key] {
			drawer.Hide()
		}

		var cardWrapper fyne.CanvasObject
		clickableHeader := newTappableArea(container.NewBorder(nil, nil, leftMeta, nil, sumLbl), func() {
			next := !v.expanded[key]
			v.expanded[key] = next
			if next {
				drawer.Show()
			} else {
				drawer.Hide()
			}
			if cardWrapper != nil {
				cardWrapper.Refresh()
			}
			box.Refresh()
		})

		rowHeader := container.NewBorder(
			nil, nil,
			nil,
			container.NewHBox(actions...),
			clickableHeader,
		)
		cardWrapper = makeCard(colCardBg, colBorder, container.NewVBox(rowHeader, drawer))
		box.Add(cardWrapper)
	}
	box.Refresh()
}
