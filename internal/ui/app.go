package ui

import (
	"fmt"
	"image/color"
	"strings"
	"sync/atomic"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/app"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/driver/desktop"
	"fyne.io/fyne/v2/widget"
	"fyne.io/systray"

	"webAi-bridge/internal/core"
)

type DesktopUI struct {
	app     fyne.App
	win     fyne.Window
	hub     *core.Hub
	store   *core.Store
	logger  *core.Logger
	version string

	activeTab string
	navBtns   map[string]*widget.Button
	views     map[string]fyne.CanvasObject
	viewHost  *fyne.Container

	topTitleLbl     *widget.Label
	topWebLockLbl   *widget.Label
	topAgentLockLbl *widget.Label
	masterBridgeBtn *widget.Button

	sideStatusTxt *canvas.Text
	sideTargetTxt *canvas.Text

	trayToggleItem *fyne.MenuItem
	trayMenu       *fyne.Menu

	overview *overviewView
	chat     *chatView
	queues   *queuesView
	security *securityView
	setup    *setupView

	refreshPending atomic.Bool
	stopCh         chan struct{}
}

func NewDesktopUI(hub *core.Hub, store *core.Store, logger *core.Logger, iconBytes []byte, version string) *DesktopUI {
	a := app.NewWithID("webai.localagent.bridge")
	a.Settings().SetTheme(newBridgeTheme())
	iconRes := fyne.NewStaticResource("icon.ico", iconBytes)
	a.SetIcon(iconRes)

	w := a.NewWindow("AI 桥接中枢")
	w.Resize(fyne.NewSize(1080, 720))
	w.SetMaster()

	ui := &DesktopUI{
		app:       a,
		win:       w,
		hub:       hub,
		store:     store,
		logger:    logger,
		version:   strings.TrimSpace(version),
		activeTab: "overview",
		navBtns:   make(map[string]*widget.Button),
		views:     make(map[string]fyne.CanvasObject),
		stopCh:    make(chan struct{}),
	}

	ui.buildLayout()
	ui.setupTray(iconRes)

	w.SetCloseIntercept(func() {
		w.Hide()
	})

	hub.SetOnUIUpdate(func() {
		ui.triggerRefresh()
	})
	hub.SetOnStateChanged(func(core.BridgeState) {
		ui.triggerRefresh()
	})

	ui.refreshAll()
	go ui.periodicTick()
	return ui
}

func (ui *DesktopUI) buildLayout() {
	// Left sidebar
	ui.navBtns["overview"] = widget.NewButton("总控", func() { ui.switchTab("overview") })
	ui.navBtns["chat"] = widget.NewButton("对话", func() { ui.switchTab("chat") })
	ui.navBtns["queues"] = widget.NewButton("队列", func() { ui.switchTab("queues") })
	ui.navBtns["security"] = widget.NewButton("安全", func() { ui.switchTab("security") })
	ui.navBtns["setup"] = widget.NewButton("环境", func() { ui.switchTab("setup") })

	ui.sideStatusTxt = coloredText("● 正在桥接", colGreen, 12, true)
	verText := strings.TrimSpace(ui.version)
	if verText != "" && !strings.HasPrefix(verText, "v") && !strings.HasPrefix(verText, "V") {
		verText = "v" + verText
	}
	sideVerTxt := coloredText(verText, color.White, 11.5, false)
	sideStatusGap := canvas.NewRectangle(color.Transparent)
	sideStatusGap.SetMinSize(fyne.NewSize(12, 0))
	sideStatusRow := container.NewBorder(nil, nil, ui.sideStatusTxt, sideVerTxt, sideStatusGap)

	ui.sideTargetTxt = coloredText("目标: -", colBlue, 11.5, false)
	hideBtn := widget.NewButton("收起至托盘", func() {
		ui.win.Hide()
	})

	sideFoot := makeCard(colCardBg, colBorder, container.NewVBox(
		sideStatusRow,
		ui.sideTargetTxt,
		hideBtn,
	))

	sideBg := canvas.NewRectangle(colSideBg)
	sideBg.SetMinSize(fyne.NewSize(172, 0))

	topSpacer := canvas.NewRectangle(colSideBg)
	topSpacer.SetMinSize(fyne.NewSize(0, 8))

	sideInner := container.NewBorder(
		container.NewVBox(
			topSpacer,
			ui.navBtns["overview"],
			ui.navBtns["chat"],
			ui.navBtns["queues"],
			ui.navBtns["security"],
			ui.navBtns["setup"],
		),
		sideFoot,
		nil, nil, nil,
	)
	sidebar := container.NewStack(sideBg, container.NewPadded(sideInner))

	// Topbar
	ui.topTitleLbl = widget.NewLabel("总控")
	ui.topTitleLbl.TextStyle = fyne.TextStyle{Bold: true}
	ui.topWebLockLbl = widget.NewLabel("Web: 未锁定")
	ui.topAgentLockLbl = widget.NewLabel("本地: -")

	ui.masterBridgeBtn = widget.NewButton("暂停桥接", func() {
		st := ui.store.ToggleBridging()
		ui.logger.Logf("bridging toggled -> %v (desktop)", st.Bridging)
		ui.hub.BroadcastState()
		ui.hub.BroadcastQueueUpdate()
		if st.Bridging {
			ui.hub.TriggerOutbound()
			ui.hub.TriggerInbound()
		}
	})

	topbar := container.NewVBox(
		container.NewPadded(container.NewBorder(
			nil, nil,
			container.NewHBox(
				ui.topTitleLbl,
				widget.NewSeparator(),
				ui.topWebLockLbl,
				widget.NewSeparator(),
				ui.topAgentLockLbl,
			),
			ui.masterBridgeBtn,
		)),
		widget.NewSeparator(),
	)

	// Views
	ui.views["overview"] = newOverviewView(ui)
	ui.views["chat"] = newChatView(ui)
	ui.views["queues"] = newQueuesView(ui)
	ui.views["security"] = newSecurityView(ui)
	ui.views["setup"] = newSetupView(ui)

	ui.viewHost = container.NewMax(ui.views["overview"])
	ui.syncNavHighlight()

	rightPane := container.NewBorder(topbar, nil, nil, nil, container.NewPadded(ui.viewHost))
	ui.win.SetContent(container.NewBorder(nil, nil, sidebar, nil, rightPane))
}

func (ui *DesktopUI) switchTab(tab string) {
	v, ok := ui.views[tab]
	if !ok {
		return
	}
	ui.activeTab = tab
	titles := map[string]string{
		"overview": "总控",
		"chat":     "对话",
		"queues":   "队列",
		"security": "安全",
		"setup":    "环境",
	}
	ui.topTitleLbl.SetText(titles[tab])
	ui.viewHost.Objects = []fyne.CanvasObject{v}
	ui.viewHost.Refresh()
	ui.syncNavHighlight()
	if tab == "chat" && ui.chat != nil {
		ui.chat.resetWindow()
		ui.chat.refresh()
		ui.chat.scrollBottomDeferred()
	}
	if tab == "queues" && ui.queues != nil {
		_, inPend, _, outPend, _ := ui.store.Counts()
		ui.queues.refresh(inPend, outPend)
	}
	if tab == "security" && ui.security != nil {
		ui.security.syncIfClean()
	}
	if tab == "setup" && ui.setup != nil {
		ui.setup.refreshStatuses()
	}
}

func (ui *DesktopUI) syncNavHighlight() {
	for k, b := range ui.navBtns {
		if k == ui.activeTab {
			b.Importance = widget.HighImportance
		} else {
			b.Importance = widget.MediumImportance
		}
		b.Refresh()
	}
}

func (ui *DesktopUI) setupTray(icon fyne.Resource) {
	desk, ok := ui.app.(desktop.App)
	if !ok {
		return
	}
	desk.SetSystemTrayIcon(icon)
	showItem := fyne.NewMenuItem("显示主窗口", func() {
		fyne.Do(func() {
			ui.win.Show()
			ui.win.RequestFocus()
		})
	})
	title := "暂停桥接"
	if !ui.store.State().Bridging {
		title = "开启桥接"
	}
	ui.trayToggleItem = fyne.NewMenuItem(title, func() {
		st := ui.store.ToggleBridging()
		ui.logger.Logf("bridging toggled -> %v (tray)", st.Bridging)
		ui.hub.BroadcastState()
		ui.hub.BroadcastQueueUpdate()
		if st.Bridging {
			ui.hub.TriggerOutbound()
			ui.hub.TriggerInbound()
		}
	})
	quitItem := fyne.NewMenuItem("退出程序", func() {
		ui.logger.Logf("shutting down (tray)")
		close(ui.stopCh)
		ui.app.Quit()
	})
	quitItem.IsQuit = true
	ui.trayMenu = fyne.NewMenu("AI 桥接中枢", showItem, ui.trayToggleItem, fyne.NewMenuItemSeparator(), quitItem)
	desk.SetSystemTrayMenu(ui.trayMenu)
	// Left-click tray icon to show window and bring it to foreground.
	systray.SetOnTapped(func() {
		fyne.Do(func() {
			ui.win.Show()
			ui.win.RequestFocus()
		})
	})
}

func (ui *DesktopUI) periodicTick() {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ui.stopCh:
			return
		case <-ticker.C:
			ui.triggerRefresh()
		}
	}
}

func (ui *DesktopUI) triggerRefresh() {
	if !ui.refreshPending.CompareAndSwap(false, true) {
		return
	}
	fyne.Do(func() {
		ui.refreshPending.Store(false)
		ui.refreshAll()
	})
}

func (ui *DesktopUI) refreshAll() {
	st := ui.store.State()
	sessions := ui.hub.Sessions()
	adapters := ui.hub.AdaptersInfo()
	_, inPend, _, outPend, _ := ui.store.Counts()

	if st.Bridging {
		ui.sideStatusTxt.Text = "● 正在桥接"
		ui.sideStatusTxt.Color = colGreen
		ui.masterBridgeBtn.SetText("暂停桥接")
		ui.masterBridgeBtn.Importance = widget.DangerImportance
		if ui.trayToggleItem != nil && ui.trayToggleItem.Label != "暂停桥接" {
			ui.trayToggleItem.Label = "暂停桥接"
			ui.trayMenu.Refresh()
		}
	} else {
		ui.sideStatusTxt.Text = "● 暂停桥接"
		ui.sideStatusTxt.Color = colRed
		ui.masterBridgeBtn.SetText("开启桥接")
		ui.masterBridgeBtn.Importance = widget.HighImportance
		if ui.trayToggleItem != nil && ui.trayToggleItem.Label != "开启桥接" {
			ui.trayToggleItem.Label = "开启桥接"
			ui.trayMenu.Refresh()
		}
	}
	ui.sideStatusTxt.Refresh()
	ui.masterBridgeBtn.Refresh()

	ui.sideTargetTxt.Text = "目标: " + st.ActiveTarget
	ui.sideTargetTxt.Refresh()

	if st.LockedSessionID != "" {
		ui.topWebLockLbl.SetText("Web 锁定: " + st.LockedSessionID)
	} else {
		ui.topWebLockLbl.SetText("Web: 未锁定")
	}

	var curAdapterSID string
	for _, a := range adapters {
		if a.Name == st.ActiveTarget {
			curAdapterSID = a.SessionID
			break
		}
	}
	if st.LockedAgentSessionID != "" {
		ui.topAgentLockLbl.SetText(fmt.Sprintf("本地锁定: %s", st.LockedAgentSessionID))
	} else if curAdapterSID != "" {
		ui.topAgentLockLbl.SetText(fmt.Sprintf("本地会话: %s (跟随)", curAdapterSID))
	} else {
		ui.topAgentLockLbl.SetText("本地: " + st.ActiveTarget)
	}

	if ui.overview != nil {
		ui.overview.refresh(st, sessions, adapters, inPend, outPend)
	}
	if ui.chat != nil && ui.activeTab == "chat" {
		ui.chat.refresh()
	}
	if ui.queues != nil && ui.activeTab == "queues" {
		ui.queues.refresh(inPend, outPend)
	}
	if ui.security != nil && ui.activeTab == "security" {
		ui.security.refreshLive(st)
	}
	if ui.setup != nil && ui.activeTab == "setup" {
		ui.setup.refreshStatuses()
	}
}

func (ui *DesktopUI) Run() {
	ui.win.ShowAndRun()
}
