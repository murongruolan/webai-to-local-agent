package ui

import (
	"fmt"
	"image"
	"image/color"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/widget"
	xdraw "golang.org/x/image/draw"

	"webAi-bridge/internal/core"
	"webAi-bridge/internal/platform"
)

type tappableThumb struct {
	widget.BaseWidget
	img   *canvas.Image
	onTap func()
}

func newTappableThumb(w, h float32, onTap func()) *tappableThumb {
	img := canvas.NewImageFromImage(nil)
	img.FillMode = canvas.ImageFillContain
	img.SetMinSize(fyne.NewSize(w, h))
	t := &tappableThumb{img: img, onTap: onTap}
	t.ExtendBaseWidget(t)
	return t
}

func (t *tappableThumb) CreateRenderer() fyne.WidgetRenderer {
	rect := canvas.NewRectangle(colInputBg)
	rect.CornerRadius = 6
	rect.StrokeColor = colBorder
	rect.StrokeWidth = 1
	c := container.NewStack(rect, container.NewPadded(t.img))
	return widget.NewSimpleRenderer(c)
}

func (t *tappableThumb) Tapped(_ *fyne.PointEvent) {
	if t.onTap != nil {
		t.onTap()
	}
}

func isImageFile(name string) bool {
	ext := strings.ToLower(filepath.Ext(name))
	switch ext {
	case ".png", ".jpg", ".jpeg", ".gif", ".bmp":
		return true
	}
	return false
}

type chatItemHandle struct {
	card       fyne.CanvasObject
	statusTxt  *canvas.Text
	errTxt     *canvas.Text
	actionsBox *fyne.Container
	sig        string
}

type chatView struct {
	ui *DesktopUI

	timelineBox    *fyne.Container
	timelineScroll *container.Scroll
	loadMoreBtn    *widget.Button

	visibleLimit int
	renderedIDs  []string
	items        map[string]*chatItemHandle
	emptyLbl     fyne.CanvasObject

	thumbMu    sync.Mutex
	thumbCache map[string]image.Image
	thumbOrder []string

	pendingFiles    []string
	pendingFilesBox *fyne.Container
	inputEntry      *imeEntry
	autoAckCheck    *widget.Check
	sendTarget      string // "browser" | "local"
	targetWebBtn    *widget.Button
	targetLocalBtn  *widget.Button
	sendBtn         *widget.Button
}

func newChatView(ui *DesktopUI) fyne.CanvasObject {
	v := &chatView{
		ui:           ui,
		visibleLimit: 15,
		items:        make(map[string]*chatItemHandle),
		thumbCache:   make(map[string]image.Image),
		sendTarget:   "browser",
	}
	ui.chat = v

	v.loadMoreBtn = widget.NewButton("加载更早消息", func() {
		v.visibleLimit += 20
		v.renderedIDs = nil // expand window while reusing existing items in v.items
		v.refresh()
	})
	v.loadMoreBtn.Hide()

	v.emptyLbl = container.NewCenter(coloredText("暂无对话消息", colText2, 13, false))
	v.timelineBox = container.NewVBox(v.loadMoreBtn, v.emptyLbl)
	v.timelineScroll = container.NewVScroll(v.timelineBox)

	v.pendingFilesBox = container.NewHBox()
	v.inputEntry = newIMEMultiLineEntry(ui.win, v.send)
	v.inputEntry.SetPlaceHolder("输入消息发送给 Web 端（Enter 发送，Shift+Enter 换行）…")
	v.inputEntry.SetMinRowsVisible(3)

	v.autoAckCheck = widget.NewCheck("自动 ACK", nil)
	v.autoAckCheck.SetChecked(true)

	v.targetWebBtn = widget.NewButton("浏览器", func() { v.setSendTarget("browser") })
	v.targetLocalBtn = widget.NewButton("本地", func() { v.setSendTarget("local") })
	v.syncSendTargetUI()

	attachBtn := widget.NewButton("+ 附件/图片", v.pickAttachment)
	v.sendBtn = widget.NewButton("发送", v.send)
	v.sendBtn.Importance = widget.HighImportance

	composer := makeCard(colInputBg, colBorder, container.NewVBox(
		v.pendingFilesBox,
		v.inputEntry,
		container.NewBorder(nil, nil,
			container.NewHBox(
				attachBtn,
				v.autoAckCheck,
				widget.NewSeparator(),
				coloredText("目标:", colText2, 12, false),
				v.targetWebBtn,
				v.targetLocalBtn,
			),
			v.sendBtn,
		),
	))

	return container.NewBorder(nil, composer, nil, nil, v.timelineScroll)
}

func (v *chatView) setSendTarget(target string) {
	if target != "local" {
		target = "browser"
	}
	v.sendTarget = target
	v.syncSendTargetUI()
}

func (v *chatView) syncSendTargetUI() {
	if v.sendTarget == "local" {
		v.targetWebBtn.Importance = widget.MediumImportance
		v.targetLocalBtn.Importance = widget.HighImportance
		v.autoAckCheck.Disable()
		v.inputEntry.SetPlaceHolder("输入消息发送给当前本地 Agent（Enter 发送，Shift+Enter 换行）…")
	} else {
		v.targetWebBtn.Importance = widget.HighImportance
		v.targetLocalBtn.Importance = widget.MediumImportance
		v.autoAckCheck.Enable()
		v.inputEntry.SetPlaceHolder("输入消息发送给 Web 端（Enter 发送，Shift+Enter 换行）…")
	}
	v.targetWebBtn.Refresh()
	v.targetLocalBtn.Refresh()
	v.inputEntry.Refresh()
}

func (v *chatView) pickAttachment() {
	go func() {
		paths, err := platform.PickOpenFiles("选择要发送的附件（支持 Ctrl/Shift 多选与按修改时间排序）", nil, true)
		if err != nil {
			fyne.Do(func() {
				dialog.ShowError(err, v.ui.win)
			})
			return
		}
		if len(paths) == 0 {
			return
		}
		fyne.Do(func() {
			v.pendingFiles = append(v.pendingFiles, paths...)
			v.renderPendingFiles()
		})
	}()
}

func (v *chatView) renderPendingFiles() {
	v.pendingFilesBox.RemoveAll()
	for idx, p := range v.pendingFiles {
		i := idx
		name := filepath.Base(p)
		chip := widget.NewButton("× "+name, func() {
			v.pendingFiles = append(v.pendingFiles[:i], v.pendingFiles[i+1:]...)
			v.renderPendingFiles()
		})
		v.pendingFilesBox.Add(chip)
	}
	v.pendingFilesBox.Refresh()
}

func (v *chatView) send() {
	txt := v.inputEntry.Text
	files := append([]string(nil), v.pendingFiles...)
	if strings.TrimSpace(txt) == "" && len(files) == 0 {
		return
	}
	v.sendBtn.Disable()
	defer v.sendBtn.Enable()

	var err error
	if v.sendTarget == "local" {
		_, err = v.ui.hub.SendLocalToAgent(txt, files)
	} else {
		_, err = v.ui.hub.SendLocalWithFiles(txt, files, v.autoAckCheck.Checked)
	}
	if err != nil {
		dialog.ShowError(err, v.ui.win)
		return
	}
	v.inputEntry.SetText("")
	v.pendingFiles = nil
	v.renderPendingFiles()
	v.ui.triggerRefresh()
}

func (v *chatView) openImagePreview(title, path string) {
	img := canvas.NewImageFromFile(path)
	img.FillMode = canvas.ImageFillContain
	img.SetMinSize(fyne.NewSize(580, 420))
	d := dialog.NewCustom(title, "关闭", container.NewPadded(img), v.ui.win)
	d.Resize(fyne.NewSize(640, 500))
	d.Show()
}

func (v *chatView) loadThumbnailAsync(path string, target *tappableThumb) {
	v.thumbMu.Lock()
	if cached, ok := v.thumbCache[path]; ok {
		v.thumbMu.Unlock()
		target.img.Image = cached
		target.img.Refresh()
		return
	}
	v.thumbMu.Unlock()

	go func() {
		f, err := os.Open(path)
		if err != nil {
			return
		}
		src, _, err := image.Decode(f)
		_ = f.Close()
		if err != nil || src == nil {
			return
		}
		b := src.Bounds()
		w, h := b.Dx(), b.Dy()
		const maxW, maxH = 440, 300
		var scaled image.Image = src
		if w > maxW || h > maxH {
			rw := float64(maxW) / float64(w)
			rh := float64(maxH) / float64(h)
			ratio := rw
			if rh < ratio {
				ratio = rh
			}
			nw := int(float64(w) * ratio)
			nh := int(float64(h) * ratio)
			if nw < 1 {
				nw = 1
			}
			if nh < 1 {
				nh = 1
			}
			dst := image.NewNRGBA(image.Rect(0, 0, nw, nh))
			xdraw.ApproxBiLinear.Scale(dst, dst.Bounds(), src, b, xdraw.Over, nil)
			scaled = dst
		}

		v.thumbMu.Lock()
		if len(v.thumbOrder) >= 24 {
			evict := v.thumbOrder[0]
			v.thumbOrder = v.thumbOrder[1:]
			delete(v.thumbCache, evict)
		}
		if _, exists := v.thumbCache[path]; !exists {
			v.thumbOrder = append(v.thumbOrder, path)
		}
		v.thumbCache[path] = scaled
		v.thumbMu.Unlock()

		fyne.Do(func() {
			target.img.Image = scaled
			target.img.Refresh()
		})
	}()
}

func (v *chatView) resetWindow() {
	if v.visibleLimit != 15 {
		v.visibleLimit = 15
		v.renderedIDs = nil
	}
}

func (v *chatView) scrollBottomDeferred() {
	v.timelineScroll.ScrollToBottom()
	time.AfterFunc(45*time.Millisecond, func() {
		fyne.Do(func() {
			v.timelineScroll.ScrollToBottom()
		})
	})
}

func chatStatusMeta(m *core.Message) (string, color.Color) {
	if m.Direction == core.DirInbound {
		switch m.Status {
		case core.StatusQueued:
			return "待本地处理", colAmber
		case core.StatusDispatched:
			return "推送中…", colBlue
		case core.StatusAcked:
			return "已转发", colGreen
		case core.StatusDeadLetter:
			return "投递失败", colRed
		default:
			return m.Status, colText2
		}
	}
	switch m.Status {
	case core.StatusQueued:
		return "待发往 Web", colAmber
	case core.StatusDispatched:
		return "注入中…", colBlue
	case core.StatusAcked:
		return "已回传", colGreen
	case core.StatusDeadLetter:
		return "发送失败", colRed
	default:
		return m.Status, colText2
	}
}

func (v *chatView) buildMessageItem(m *core.Message, root string) *chatItemHandle {
	stLabel, stCol := chatStatusMeta(m)

	who := "Web 端"
	bgCol := colBubbleIn
	if m.Direction == core.DirInbound && m.Source == "desktop-workbench" {
		if m.Target != "" {
			who = "控制台 → " + m.Target
		} else {
			who = "控制台 → 本地"
		}
		bgCol = colBubbleOut
	} else if m.Direction == core.DirOutbound {
		who = "本地"
		if m.Source != "" {
			who = m.Source
		}
		bgCol = colBubbleOut
	}

	statusTxt := coloredText(stLabel, stCol, 11, true)
	actionsBox := container.NewHBox()
	errTxt := coloredText("", colRed, 11.5, false)
	if m.LastError != "" {
		errTxt.Text = "错误: " + m.LastError
	} else {
		errTxt.Hide()
	}

	bodyText := widget.NewLabel(sanitizeFyneText(m.Text))
	bodyText.Wrapping = fyne.TextWrapWord

	var attachObjects []fyne.CanvasObject
	for _, fname := range m.Files {
		fn := fname
		var fullPath string
		if m.Direction == core.DirInbound {
			fullPath = filepath.Join(root, "inbox", m.ID, "files", core.SafeName(fn))
		} else {
			fullPath = filepath.Join(root, "outbox", m.ID, core.SafeName(fn))
		}
		if _, err := os.Stat(fullPath); err == nil && isImageFile(fn) {
			thumb := newTappableThumb(220, 145, func() {
				v.openImagePreview(fn, fullPath)
			})
			v.loadThumbnailAsync(fullPath, thumb)
			attachObjects = append(attachObjects, container.NewVBox(
				thumb,
				coloredText(fn+" (点击放大)", colText2, 11, false),
			))
		} else {
			fBtn := widget.NewButton("[文件] "+fn, func() {
				platform.OpenFileWithDefault(fullPath)
			})
			attachObjects = append(attachObjects, fBtn)
		}
	}

	contentItems := []fyne.CanvasObject{
		container.NewBorder(nil, nil,
			container.NewHBox(
				coloredText(who, colText, 12, true),
				coloredText(m.CreatedAt, colText2, 11, false),
				statusTxt,
			),
			actionsBox,
		),
		bodyText,
	}
	if len(attachObjects) > 0 {
		contentItems = append(contentItems, container.NewHBox(attachObjects...))
	}
	contentItems = append(contentItems, errTxt)

	h := &chatItemHandle{
		card:       makeCard(bgCol, colBorder, container.NewVBox(contentItems...)),
		statusTxt:  statusTxt,
		errTxt:     errTxt,
		actionsBox: actionsBox,
	}
	v.updateItemDynamic(h, m)
	return h
}

func (v *chatView) updateItemDynamic(h *chatItemHandle, m *core.Message) {
	sig := m.Status + "|" + m.LastError
	if h.sig == sig {
		return
	}
	h.sig = sig

	stLabel, stCol := chatStatusMeta(m)
	h.statusTxt.Text = stLabel
	h.statusTxt.Color = stCol
	h.statusTxt.Refresh()

	if m.LastError != "" {
		h.errTxt.Text = "错误: " + m.LastError
		h.errTxt.Show()
	} else {
		h.errTxt.Hide()
	}
	h.errTxt.Refresh()

	h.actionsBox.RemoveAll()
	copyText := m.Text
	h.actionsBox.Add(widget.NewButton("复制", func() {
		v.ui.win.Clipboard().SetContent(copyText)
	}))
	if m.Direction == core.DirInbound && m.Status != core.StatusAcked {
		msgID := m.ID
		h.actionsBox.Add(widget.NewButton("标记完成", func() {
			v.ui.store.AckInbound(msgID, true, "", false)
			v.ui.hub.BroadcastState()
			v.ui.hub.BroadcastQueueUpdate()
		}))
	}
	if m.Direction == core.DirOutbound && m.Status == core.StatusDeadLetter {
		msgID := m.ID
		h.actionsBox.Add(widget.NewButton("重发", func() {
			v.ui.store.RetryMessage(core.DirOutbound, msgID)
			v.ui.hub.TriggerOutbound()
			v.ui.hub.BroadcastState()
			v.ui.hub.BroadcastQueueUpdate()
		}))
	}
	h.actionsBox.Refresh()
}

func (v *chatView) refresh() {
	in := v.ui.store.ListInbound()
	out := v.ui.store.ListOutbound()

	var all []*core.Message
	for _, m := range in {
		if m.Status != core.StatusDiscarded {
			all = append(all, m)
		}
	}
	for _, m := range out {
		if m.Status != core.StatusDiscarded {
			all = append(all, m)
		}
	}
	sort.Slice(all, func(i, j int) bool {
		return all[i].ID < all[j].ID
	})

	total := len(all)
	olderCount := 0
	if total > v.visibleLimit {
		olderCount = total - v.visibleLimit
		all = all[olderCount:]
	}

	if olderCount > 0 {
		v.loadMoreBtn.SetText(fmt.Sprintf("加载更早消息 (还有 %d 条)", olderCount))
		v.loadMoreBtn.Show()
	} else {
		v.loadMoreBtn.Hide()
	}

	if len(all) == 0 {
		v.emptyLbl.Show()
		v.timelineBox.Objects = []fyne.CanvasObject{v.loadMoreBtn, v.emptyLbl}
		v.renderedIDs = nil
		v.items = make(map[string]*chatItemHandle)
		v.timelineBox.Refresh()
		return
	}
	v.emptyLbl.Hide()

	// Fast path: check if we are only updating existing statuses or appending new messages at the tail.
	canAppend := len(v.renderedIDs) > 0 && len(all) >= len(v.renderedIDs)
	if canAppend {
		for i, id := range v.renderedIDs {
			if all[i].ID != id {
				canAppend = false
				break
			}
		}
	}

	root := v.ui.store.Root()
	addedNew := false
	if canAppend {
		for i := 0; i < len(v.renderedIDs); i++ {
			m := all[i]
			if h, ok := v.items[m.ID]; ok {
				v.updateItemDynamic(h, m)
			}
		}
		for i := len(v.renderedIDs); i < len(all); i++ {
			m := all[i]
			h := v.buildMessageItem(m, root)
			v.items[m.ID] = h
			v.renderedIDs = append(v.renderedIDs, m.ID)
			v.timelineBox.Add(h.card)
			addedNew = true
		}
		if addedNew {
			v.timelineBox.Refresh()
			v.scrollBottomDeferred()
		}
		return
	}

	// Full window rebuild (initial open or "load more" clicked)
	newIDs := make([]string, 0, len(all))
	newItems := make(map[string]*chatItemHandle, len(all))
	objs := make([]fyne.CanvasObject, 0, len(all)+1)
	objs = append(objs, v.loadMoreBtn)
	for _, m := range all {
		if existing, ok := v.items[m.ID]; ok {
			v.updateItemDynamic(existing, m)
			newItems[m.ID] = existing
			objs = append(objs, existing.card)
		} else {
			h := v.buildMessageItem(m, root)
			newItems[m.ID] = h
			objs = append(objs, h.card)
		}
		newIDs = append(newIDs, m.ID)
	}
	v.items = newItems
	v.renderedIDs = newIDs
	v.timelineBox.Objects = objs
	v.timelineBox.Refresh()
	v.scrollBottomDeferred()
}
